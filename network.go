package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

// network is where -serve mappings listen and -forward mappings connect to:
// the tailnet, or tailcat with -tailcat.
type network interface {
	// name names the network in logs, e.g. "tailnet".
	name() string
	// the names the network in a sentence, e.g. "the tailnet".
	the() string
	// up connects to the network. ctx bounds the startup (-up-timeout).
	up(ctx context.Context) error
	// listen listens on the network for the -serve mapping m. ctx bounds
	// any startup work still pending.
	listen(ctx context.Context, m mapping) (net.Listener, error)
	// listening is called once every mapping is listening.
	listening(mappings []mapping) error
	// dial connects through the network to address, the destination of a
	// -forward mapping.
	dial(ctx context.Context, address string) (net.Conn, error)
	// ready reports whether the network is usable, for /readyz.
	ready(ctx context.Context) error
	// close leaves the network. Logging out gives up at deadline.
	close(deadline time.Time)
}

// tailnetNetwork is a tailnet device run with tsnet.
type tailnetNetwork struct {
	logger *slog.Logger
	cfg    *serveConfig
	srv    *tsnet.Server
}

func (n *tailnetNetwork) name() string { return "tailnet" }
func (n *tailnetNetwork) the() string  { return "the tailnet" }

// up waits for the device to connect, so a bad authkey or an unreachable
// control server fails at startup instead of on the first connection. TLS
// listeners also need it to get their certificate.
func (n *tailnetNetwork) up(ctx context.Context) error {
	status, err := n.srv.Up(ctx)
	if err != nil {
		return err
	}
	var name string
	if status.Self != nil {
		name = strings.TrimSuffix(status.Self.DNSName, ".")
	}
	n.logger.Info("Connected to the tailnet", "name", name, "ips", status.TailscaleIPs)
	return nil
}

func (n *tailnetNetwork) listen(_ context.Context, m mapping) (net.Listener, error) {
	if m.tls {
		return n.srv.ListenTLS("tcp", m.listen.address)
	}
	return n.srv.Listen("tcp", m.listen.address)
}

func (n *tailnetNetwork) listening([]mapping) error { return nil }

func (n *tailnetNetwork) dial(ctx context.Context, address string) (net.Conn, error) {
	return n.srv.Dial(ctx, "tcp", address)
}

// ready reports whether the tailscale backend is running.
func (n *tailnetNetwork) ready(ctx context.Context) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return fmt.Errorf("can't get tailscale state: %w", err)
	}
	if st.BackendState != ipn.Running.String() {
		return fmt.Errorf("tailscale is %s", st.BackendState)
	}
	return nil
}

// close disconnects from the tailnet. Ephemeral nodes log out first so the
// control server removes them right away; otherwise the device lingers until
// it times out and a restarted proxy gets a suffixed name like "plex-1".
func (n *tailnetNetwork) close(deadline time.Time) {
	if n.cfg.ephemeral() {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		if lc, err := n.srv.LocalClient(); err != nil {
			n.logger.Warn("Can't get tailscale local client to log out", "error", err)
		} else if err := lc.Logout(ctx); err != nil {
			n.logger.Warn("Error logging out ephemeral node", "error", err)
		}
	}
	// Close also flushes tailscale logs.
	if err := n.srv.Close(); err != nil {
		n.logger.Warn("Error shutting down tailscale", "error", err)
	}
}
