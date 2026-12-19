package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"time"
)

// serveBMC serves the minimal redfish api go-hal needs to detect the board vendor.
// The vendor "Vagrant" makes go-hal open the console with "virsh console <bmc address>",
// which is replaced by a fake serial console in the metal-bmc test image.
func serveBMC(log *slog.Logger, addr string) error {
	cert, err := selfSignedCert()
	if err != nil {
		return err
	}

	const (
		systems  = "/redfish/v1/Systems"
		chassis  = "/redfish/v1/Chassis"
		sessions = "/redfish/v1/SessionService/Sessions"
	)

	resources := map[string]any{
		"/redfish/v1/": map[string]any{
			"@odata.id":      "/redfish/v1/",
			"@odata.type":    "#ServiceRoot.v1_5_0.ServiceRoot",
			"Id":             "RootService",
			"Name":           "Fake BMC",
			"RedfishVersion": "1.6.0",
			"Systems":        map[string]any{"@odata.id": systems},
			"Chassis":        map[string]any{"@odata.id": chassis},
			"SessionService": map[string]any{"@odata.id": "/redfish/v1/SessionService"},
			"Links":          map[string]any{"Sessions": map[string]any{"@odata.id": sessions}},
		},
		systems: collection(systems + "/1"),
		systems + "/1": map[string]any{
			"@odata.id":    systems + "/1",
			"Id":           "1",
			"Manufacturer": "Vagrant",
			"Model":        "fake",
			"BiosVersion":  "1.0.0",
		},
		chassis: collection(chassis + "/1"),
		chassis + "/1": map[string]any{
			"@odata.id":    chassis + "/1",
			"Id":           "1",
			"ChassisType":  "RackMount",
			"Manufacturer": "Vagrant",
			"Power":        map[string]any{"@odata.id": chassis + "/1/Power"},
		},
		chassis + "/1/Power": map[string]any{
			"@odata.id":     chassis + "/1/Power",
			"PowerControl":  []any{},
			"PowerSupplies": []any{},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.Info("redfish request", "method", r.Method, "path", r.URL.Path)

		switch {
		case r.Method == http.MethodPost && r.URL.Path == sessions:
			w.Header().Set("X-Auth-Token", "fake-session-token")
			w.Header().Set("Location", sessions+"/1")
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"@odata.id": sessions + "/1", "Id": "1"})
			return
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method != http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		path := r.URL.Path
		if path == "/redfish/v1" {
			path = "/redfish/v1/"
		}
		resource, ok := resources[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, resource)
	})

	s := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		},
	}

	log.Info("starting fake bmc", "addr", addr)
	return s.ListenAndServeTLS("", "")
}

func collection(members ...string) map[string]any {
	var m []any
	for _, member := range members {
		m = append(m, map[string]any{"@odata.id": member})
	}
	return map[string]any{"Members": m, "Members@odata.count": len(m)}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func selfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake-bmc"},
		DNSNames:     []string{"fake-bmc"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
