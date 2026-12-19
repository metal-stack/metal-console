package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	ssh "github.com/tailscale/gliderssh"
)

// streamSession connects the user's ssh session with a console stream of a metal-bmc connected to this server.
func (cs *consoleServer) streamSession(s ssh.Session, m *machine, metal metal, isAdmin, force bool, user string) {
	var (
		start        = time.Now()
		size, resize = sessionTerminalSize(s)
		log          = cs.log.With("machineID", m.id, "partition", m.partition, "user", user, "admin", isAdmin, "force", force, "remote", s.RemoteAddr().String())
	)

	stream, err := cs.broker.open(s.Context(), openRequest{
		machineID: m.id,
		partition: m.partition,
		size:      size,
		force:     force,
	})
	if err != nil {
		log.Info("console session audit", "audit", true, "event", "open-failed", "error", err)
		cs.exitSession(s, err)
		return
	}

	log = log.With("bmc", stream.bmc.id, "bmc-peer", stream.bmc.peer)
	log.Info("console session audit", "audit", true, "event", "opened")

	var (
		reasonOnce sync.Once
		reason     error
		stop       = func(err error) {
			reasonOnce.Do(func() { reason = err })
			stream.Close()
		}
		terminated = make(chan struct{})
	)
	defer close(terminated)

	if !isAdmin {
		// check periodically if the session is still allowed.
		go cs.terminateIfPublicKeysChanged(s, metal, func(err error) {
			stop(fmt.Errorf("re-authorization failed: %w", err))
		})
	}

	// user input -> machine
	go func() {
		_, err := io.Copy(stream, s)
		if err != nil && !errors.Is(err, io.EOF) {
			log.Debug("failed to copy user input to console stream", "error", err)
		}
		stop(errors.New("user disconnected"))
	}()

	// terminal size changes -> machine
	if resize != nil {
		go func() {
			for {
				select {
				case w, ok := <-resize:
					if !ok {
						return
					}
					if err := stream.Resize(w.Width, w.Height); err != nil {
						log.Debug("failed to forward window size change", "error", err)
						return
					}
				case <-terminated:
					return
				}
			}
		}()
	}

	go func() {
		select {
		case <-s.Context().Done():
			stop(errors.New("user disconnected"))
		case <-stream.ctx.Done():
			stop(context.Cause(stream.ctx))
		case <-terminated:
		}
	}()

	// machine output -> user
	exitCode := -1
	for {
		msg, err := stream.Receive()
		if err != nil {
			stop(fmt.Errorf("console stream closed: %w", err))
			break
		}
		if data := msg.GetData(); data != nil {
			if _, err := s.Write(data.Data); err != nil {
				stop(errors.New("user disconnected"))
				break
			}
			continue
		}
		if exit := msg.GetExit(); exit != nil {
			exitCode = int(exit.Code)
			stop(fmt.Errorf("console exited with code %d", exitCode))
			break
		}
	}
	stream.Close()

	log.Info("console session audit", "audit", true, "event", "closed", "duration", time.Since(start).String(), "reason", reason.Error())

	switch {
	case errors.Is(reason, errForceTakeover):
		cs.exitSession(s, errForceTakeover)
	case exitCode >= 0:
		_ = s.Exit(exitCode)
	}
}

// sessionTerminalSize returns the initial terminal size of the ssh session and the channel of size changes, if a pty was requested.
func sessionTerminalSize(s ssh.Session) (size *infrav2.TerminalSize, resize <-chan ssh.Window) {
	pty, resize, ok := s.Pty()
	if !ok {
		resize = nil
	}
	size, valid := terminalSize(pty.Window.Width, pty.Window.Height)
	if !ok || !valid {
		size, _ = terminalSize(80, 40)
	}
	return size, resize
}

// tokenSubject returns the subject of the token for logging purposes, the token must have been validated already.
func tokenSubject(token string) string {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return ""
	}
	sub, _ := claims.GetSubject()
	return sub
}
