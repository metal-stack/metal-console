//go:build integration

// Package integration tests the console flow user -> metal-console -> metal-bmc -> bmc
// against the local test environment in test/, see test/README.md.
package integration

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/metal-stack/metal-console/api"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

const (
	// see test/fakes/apiserver.go
	machine1 = "00000000-0000-0000-0000-000000000001" // partition-1, served by metal-bmc
	machine2 = "00000000-0000-0000-0000-000000000002" // partition-2, no metal-bmc connected
	project1 = "11111111-1111-1111-1111-111111111111"

	consoleBanner = "fake serial console of fake-bmc:623"
	timeout       = 20 * time.Second
)

var (
	testDir   = filepath.Join("..")
	sharedDir = filepath.Join(testDir, ".shared")
	sshAddr   = "127.0.0.1:" + envOr("METAL_CONSOLE_SSH_PORT", "2222")
)

func TestMain(m *testing.M) {
	if err := startEnv(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	code := m.Run()

	if os.Getenv("KEEP_ENV") != "true" {
		if err := makeTarget("down"); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	os.Exit(code)
}

func startEnv() error {
	if err := makeTarget("up"); err != nil {
		return err
	}

	// metal-bmc needs a moment to connect to metal-console
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := tryConsole()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("console of %s is not available: %w, output: %q", machine1, err, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// tryConsole opens and closes an admin console session.
func tryConsole() (string, error) {
	admin, err := readShared("tokens/admin")
	if err != nil {
		return "", err
	}
	signer, err := userKey()
	if err != nil {
		return "", err
	}
	s, err := dialConsole(machine1, sessionOpts{token: admin, key: signer})
	if err != nil {
		return "", err
	}
	defer s.close()

	if !s.waitForOutput(consoleBanner, 5*time.Second) {
		return s.output(), errors.New("console banner not received")
	}
	return s.output(), nil
}

func makeTarget(target string) error {
	cmd := exec.Command("make", target)
	cmd.Dir = testDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("make %s failed: %w", target, err)
	}
	return nil
}

func TestAdminConsole(t *testing.T) {
	s := openConsole(t, machine1, sessionOpts{token: token(t, "admin"), key: mustUserKey(t)})

	s.expect(t, consoleBanner)

	s.send(t, "hello\r")
	s.expect(t, "echo: hello")

	require.NoError(t, s.session.WindowChange(50, 120))
	s.expect(t, "window size changed width:120 height:50")

	s.send(t, "exit\r")
	s.expect(t, "bye")
	require.Equal(t, 0, s.exitStatus(t))
}

func TestUserConsole(t *testing.T) {
	s := openConsole(t, machine1, sessionOpts{token: token(t, "user"), project: project1, key: mustUserKey(t)})

	s.expect(t, consoleBanner)
	s.send(t, "hello user\r")
	s.expect(t, "echo: hello user")

	s.send(t, "exit\r")
	require.Equal(t, 0, s.exitStatus(t))
}

func TestUserWithUnknownKey(t *testing.T) {
	s := openConsole(t, machine1, sessionOpts{token: token(t, "user"), project: project1, key: randomKey(t)})

	require.Equal(t, 1, s.exitStatus(t))
	require.Contains(t, s.output(), "no matching authorized key found")
	require.NotContains(t, s.output(), consoleBanner)
}

func TestUnknownToken(t *testing.T) {
	unknown, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":  "unknown@metal-console-test",
		"type": "TOKEN_TYPE_USER",
		"exp":  time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte("some other key"))
	require.NoError(t, err)

	s := openConsole(t, machine1, sessionOpts{token: unknown, key: mustUserKey(t)})

	require.Equal(t, 1, s.exitStatus(t))
	require.Contains(t, s.output(), "unknown token")
	require.NotContains(t, s.output(), consoleBanner)
}

func TestPartitionWithoutBMC(t *testing.T) {
	s := openConsole(t, machine2, sessionOpts{token: token(t, "admin"), key: mustUserKey(t)})

	require.Equal(t, 1, s.exitStatus(t))
	require.Contains(t, s.output(), "no metal-bmc connected for partition partition-2")
}

func TestOneSessionPerMachine(t *testing.T) {
	user := openConsole(t, machine1, sessionOpts{token: token(t, "user"), project: project1, key: mustUserKey(t)})
	user.expect(t, consoleBanner)

	second := openConsole(t, machine1, sessionOpts{token: token(t, "user"), project: project1, key: mustUserKey(t)})
	require.Equal(t, 1, second.exitStatus(t))
	require.Contains(t, second.output(), "console already in use")

	admin := openConsole(t, machine1, sessionOpts{token: token(t, "admin"), key: mustUserKey(t)})
	require.Equal(t, 1, admin.exitStatus(t))
	require.Contains(t, admin.output(), "console already in use")

	// the first session is still usable
	user.send(t, "still there\r")
	user.expect(t, "echo: still there")

	forced := openConsole(t, machine1, sessionOpts{token: token(t, "admin"), key: mustUserKey(t), force: true})
	forced.expect(t, consoleBanner)

	require.Equal(t, 1, user.exitStatus(t))
	require.Contains(t, user.output(), "console session was taken over by an admin")

	forced.send(t, "taken over\r")
	forced.expect(t, "echo: taken over")
	forced.send(t, "exit\r")
	require.Equal(t, 0, forced.exitStatus(t))
}

func TestUserForceIsRejected(t *testing.T) {
	s := openConsole(t, machine1, sessionOpts{token: token(t, "user"), project: project1, key: mustUserKey(t), force: true})

	require.Equal(t, 1, s.exitStatus(t))
	require.Contains(t, s.output(), "only admins can take over a console session")
	require.NotContains(t, s.output(), consoleBanner)
}

type sessionOpts struct {
	token   string
	project string
	key     ssh.Signer
	force   bool
}

type consoleSession struct {
	client  *ssh.Client
	session *ssh.Session
	stdin   io.WriteCloser
	out     *syncBuffer
	done    chan error
}

func openConsole(t *testing.T, machine string, opts sessionOpts) *consoleSession {
	t.Helper()
	s, err := dialConsole(machine, opts)
	require.NoError(t, err)
	t.Cleanup(s.close)
	return s
}

func dialConsole(machine string, opts sessionOpts) (*consoleSession, error) {
	client, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{
		User:            machine,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(opts.key)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // nolint:gosec
		Timeout:         timeout,
	})
	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	env := map[string]string{api.OidcTokenEnv: opts.token}
	if opts.project != "" {
		env[api.ProjectEnv] = opts.project
	}
	if opts.force {
		env[api.ForceEnv] = "true"
	}
	for k, v := range env {
		if err := session.Setenv(k, v); err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("unable to set %s: %w", k, err)
		}
	}

	if err := session.RequestPty("xterm", 40, 80, ssh.TerminalModes{}); err != nil {
		_ = client.Close()
		return nil, err
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	out := &syncBuffer{}
	session.Stdout = out
	session.Stderr = out

	if err := session.Shell(); err != nil {
		_ = client.Close()
		return nil, err
	}

	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	return &consoleSession{client: client, session: session, stdin: stdin, out: out, done: done}, nil
}

func (s *consoleSession) close() {
	_ = s.session.Close()
	_ = s.client.Close()
}

func (s *consoleSession) send(t *testing.T, input string) {
	t.Helper()
	_, err := io.WriteString(s.stdin, input)
	require.NoError(t, err)
}

func (s *consoleSession) output() string {
	return s.out.String()
}

func (s *consoleSession) waitForOutput(want string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(s.output(), want) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func (s *consoleSession) expect(t *testing.T, want string) {
	t.Helper()
	require.True(t, s.waitForOutput(want, timeout), "expected %q in console output %q", want, s.output())
}

// exitStatus waits for the session to end and returns its exit status.
func (s *consoleSession) exitStatus(t *testing.T) int {
	t.Helper()
	select {
	case err := <-s.done:
		if err == nil {
			return 0
		}
		var exitErr *ssh.ExitError
		require.ErrorAs(t, err, &exitErr, "output: %q", s.output())
		return exitErr.ExitStatus()
	case <-time.After(timeout):
		t.Fatalf("session did not end, output: %q", s.output())
		return -1
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func token(t *testing.T, kind string) string {
	t.Helper()
	tok, err := readShared("tokens/" + kind)
	require.NoError(t, err)
	return tok
}

func readShared(name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(sharedDir, name))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func userKey() (ssh.Signer, error) {
	b, err := os.ReadFile(filepath.Join(sharedDir, "ssh", "user-key"))
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

func mustUserKey(t *testing.T) ssh.Signer {
	t.Helper()
	signer, err := userKey()
	require.NoError(t, err)
	return signer
}

func randomKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return signer
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
