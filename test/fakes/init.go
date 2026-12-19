package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/golang-jwt/jwt/v5"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	gossh "golang.org/x/crypto/ssh"
)

const (
	// the token kinds, each is written to <dir>/tokens/<kind>
	tokenAdmin   = "admin"   // admin editor, may access every machine and force a session takeover
	tokenUser    = "user"    // project member of project-1, needs a matching ssh key
	tokenBMC     = "bmc"     // metal-bmc, infra method permissions like created by metal-roles
	tokenConsole = "console" // metal-console's own token

	// signs the tokens, the fake apiserver only accepts tokens it finds in <dir>/tokens anyway
	tokenSigningKey = "metal-console-test-env"
)

var tokenKinds = []string{tokenAdmin, tokenUser, tokenBMC, tokenConsole}

// initEnv writes everything the components of the test environment need into dir.
// Existing files are kept, so the environment can be restarted with the same tokens and keys.
func initEnv(log *slog.Logger, dir string) error {
	for _, d := range []string{"tokens", "ssh", "console", "pki"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}

	for _, kind := range tokenKinds {
		if err := writeIfMissing(filepath.Join(dir, "tokens", kind), 0o644, func() ([]byte, error) { return newToken(kind) }); err != nil {
			return err
		}
	}

	// the key of the user which connects to the machine console, must only be readable by the ssh client user
	if err := writeSSHKeyPair(filepath.Join(dir, "ssh", "user-key"), 0o600); err != nil {
		return err
	}
	// metal-console's ssh host key, read by the nonroot metal-console container
	if err := writeSSHKeyPair(filepath.Join(dir, "console", "server-key"), 0o644); err != nil {
		return err
	}

	if err := writePKI(filepath.Join(dir, "pki")); err != nil {
		return err
	}

	if err := writeIfMissing(filepath.Join(dir, "dhcpd.leases"), 0o644, func() ([]byte, error) { return nil, nil }); err != nil {
		return err
	}

	log.Info("test environment initialized", "dir", dir)
	return nil
}

func newToken(kind string) ([]byte, error) {
	tokenType := apiv2.TokenType_TOKEN_TYPE_USER
	if kind == tokenBMC || kind == tokenConsole {
		tokenType = apiv2.TokenType_TOKEN_TYPE_API
	}

	now := time.Now()
	claims := jwt.MapClaims{
		"sub":  kind + "@metal-console-test",
		"type": tokenType.String(),
		"iat":  now.Unix(),
		"exp":  now.AddDate(1, 0, 0).Unix(),
	}

	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(tokenSigningKey))
	if err != nil {
		return nil, err
	}
	return []byte(signed), nil
}

func writeSSHKeyPair(path string, mode os.FileMode) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}

	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		return err
	}

	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		return err
	}

	if err := os.WriteFile(path, pem.EncodeToMemory(block), mode); err != nil {
		return err
	}
	return os.WriteFile(path+".pub", gossh.MarshalAuthorizedKey(sshPub), 0o644)
}

// writePKI creates a ca and certificates for the mTLS connection between metal-bmc and nsqd,
// and for the legacy console listener of metal-bmc. Both are not used by console streams but
// metal-bmc does not start without them.
func writePKI(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "ca.pem")); err == nil {
		return nil
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "metal-console-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		return err
	}

	for i, name := range []string{"nsqd", "metal-bmc"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 2)),
			Subject:      pkix.Name{CommonName: name},
			DNSNames:     []string{name, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().AddDate(1, 0, 0),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
		if err != nil {
			return err
		}
		// EC PRIVATE KEY can be read as tls key and as ssh host key, the legacy console of metal-bmc needs both
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name+".pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name+"-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o644); err != nil {
			return err
		}
	}

	return nil
}

func writeIfMissing(path string, mode os.FileMode, content func() ([]byte, error)) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	b, err := content()
	if err != nil {
		return fmt.Errorf("unable to create %s: %w", path, err)
	}
	return os.WriteFile(path, b, mode)
}
