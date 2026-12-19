// fakes provides the fake components of the local console test environment:
//
//	init <dir>       generates tokens, ssh keys and certificates into dir
//	apiserver <dir>  serves the parts of the metal-apiserver used by metal-console and metal-bmc
//	bmc              serves a minimal redfish api which makes go-hal detect a "Vagrant" board
//
// See test/README.md for the overall setup.
package main

import (
	"fmt"
	"log/slog"
	"os"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))

	if err := run(log, os.Args[1:]); err != nil {
		log.Error("fakes failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: fakes init <dir> | apiserver <dir> | bmc")
	}

	switch args[0] {
	case "init":
		if len(args) != 2 {
			return fmt.Errorf("usage: fakes init <dir>")
		}
		return initEnv(log, args[1])
	case "apiserver":
		if len(args) != 2 {
			return fmt.Errorf("usage: fakes apiserver <dir>")
		}
		return serveAPIServer(log, args[1], envOr("FAKE_APISERVER_ADDR", ":8080"))
	case "bmc":
		return serveBMC(log, envOr("FAKE_BMC_ADDR", ":443"))
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
