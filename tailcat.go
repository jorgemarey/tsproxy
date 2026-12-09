package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// Key files kept in -dir for a stable tailcat identity. They use the format
// of "tailcat genkey", so keys can be moved between tsproxy and tailcat.
const (
	tailcatServerKeyFile = "tailcat-server.private.json"
	tailcatClientKeyFile = "tailcat-client.private.json"
)

// tailcatNetwork serves -serve mappings on a tailcat address and connects
// -forward mappings to other tailcat addresses, without a tailnet.
type tailcatNetwork struct {
	logger *slog.Logger
	cfg    *serveConfig

	// server serves the -serve mappings. It is nil if there are none.
	server *tailcat.Server
	// forward is set if there are -forward mappings.
	forward bool
	// clientKey is the identity used to connect to other tailcat addresses,
	// which their servers can allow.
	clientKey key.NodePrivate

	mu      sync.Mutex
	clients map[tailcat.Addr]*tailcat.Client
}

func newTailcatNetwork(logger *slog.Logger, cfg *serveConfig, mappings []mapping) (*tailcatNetwork, error) {
	allowed, err := parseNodeKeys(cfg.tailcatAllow)
	if err != nil {
		return nil, err
	}
	n := &tailcatNetwork{logger: logger, cfg: cfg, clients: map[tailcat.Addr]*tailcat.Client{}}
	for _, m := range mappings {
		switch m.dir {
		case inbound:
			if n.server == nil {
				n.server = &tailcat.Server{
					Logf:           slogf(logger, "tailcat", slog.LevelDebug),
					AllowedClients: allowed,
					DERPMapURL:     cfg.tailcatDERPMapURL,
				}
			}
		case outbound:
			n.forward = true
		}
	}
	if n.server == nil && len(allowed) > 0 {
		return nil, errors.New("-tailcat-allow only applies to -serve mappings")
	}
	return n, nil
}

func (n *tailcatNetwork) name() string { return "tailcat" }
func (n *tailcatNetwork) the() string  { return "tailcat" }

// up sets up the tailcat identities: saved in -dir, so the address stays the
// same across restarts, or new for every run without it.
func (n *tailcatNetwork) up(ctx context.Context) error {
	if n.server != nil && !n.cfg.ephemeral() {
		k, err := n.serverKey(ctx)
		if err != nil {
			return err
		}
		n.server.Key = k.Private
		n.server.PresharedKey = k.Public.PresharedKey
		// A key created without a pre-shared key (tailcat genkey --psk=false)
		// must keep it disabled, or a new one would change the address.
		n.server.DisablePresharedKey = k.Public.PresharedKey.IsZero()
		if len(k.Public.Region) > 0 {
			n.server.Region = k.Public.Region[0]
		} else {
			n.server.RegionID = k.Public.RegionID
		}
	}
	if n.forward {
		if n.cfg.ephemeral() {
			n.clientKey = key.NewNode()
		} else {
			k, err := loadOrCreateKey(filepath.Join(n.cfg.storageDir, tailcatClientKeyFile), nil)
			if err != nil {
				return err
			}
			n.clientKey = k.Private
			// Not a secret: servers allow it with -tailcat-allow.
			n.logger.Info("Tailcat client key", "key", k.Private.Public().String())
		}
	}
	return nil
}

// serverKey loads the server key from -dir, creating it on first use. A new
// key is pinned to the nearest relay region, since the address includes the
// region and would otherwise change if another one is picked later.
func (n *tailcatNetwork) serverKey(ctx context.Context) (*tailcat.PrivateKey, error) {
	return loadOrCreateKey(filepath.Join(n.cfg.storageDir, tailcatServerKeyFile), func(k *tailcat.PrivateKey) error {
		if len(k.Public.Region) > 0 || k.Public.RegionID > 0 {
			return nil
		}
		opts := []any{tailcat.ExpandForServer}
		if n.cfg.tailcatDERPMapURL != "" {
			opts = append(opts, tailcat.DERPMapURL(n.cfg.tailcatDERPMapURL))
		}
		dm, err := tailcat.FetchDERPMap(ctx, opts...)
		if err != nil {
			return fmt.Errorf("fetching the tailcat DERP map: %w", err)
		}
		id, err := tailcat.PickBestRegion(ctx, dm)
		if err != nil {
			return fmt.Errorf("picking a tailcat relay region: %w", err)
		}
		k.Public.RegionID = id
		return nil
	})
}

func (n *tailcatNetwork) listen(ctx context.Context, m mapping) (net.Listener, error) {
	// The first listener starts the server, bounded by ctx.
	return n.server.Listen(ctx, "tcp", m.listen.address)
}

// listening announces the tailcat address that clients connect to: written
// to -tailcat-addr-file, or printed alone on stdout, apart from the logs.
func (n *tailcatNetwork) listening(mappings []mapping) error {
	if n.server == nil {
		return nil
	}
	addr := string(n.server.TailcatAddr())
	var ports []string
	for _, m := range mappings {
		if m.dir == inbound {
			ports = append(ports, strconv.Itoa(endpointPort(m.listen)))
		}
	}

	if file := n.cfg.tailcatAddrFile; file != "" {
		if err := writeFileAtomic(file, []byte(addr+"\n"), 0o600); err != nil {
			return fmt.Errorf("writing the tailcat address: %w", err)
		}
		if n.cfg.ephemeral() {
			// The address dies with the process: don't leave it behind.
			n.cfg.removeOnCleanup(file)
		}
		n.logger.Info("Tailcat address written", "file", file)
	} else {
		fmt.Println(addr)
		if !n.cfg.ephemeral() && len(n.server.AllowedClients) == 0 {
			n.logger.Warn("The tailcat address is stable and printed to stdout: anyone who can read it can connect until the key in -dir is replaced. Consider -tailcat-addr-file or -tailcat-allow")
		}
	}
	n.logger.Info("Serving on tailcat", "ports", strings.Join(ports, ","),
		"connect", "tailcat forward <address> "+strings.Join(ports, " "))
	return nil
}

// dial connects to address, TAILCAT_ADDRESS:PORT.
func (n *tailcatNetwork) dial(ctx context.Context, address string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := parsePort(portStr)
	if err != nil {
		return nil, err
	}
	return n.client(tailcat.Addr(host)).DialTCPPort(ctx, uint16(port))
}

// client returns the client for the server at addr. The tunnel is set up on
// the first dial and shared by later ones.
func (n *tailcatNetwork) client(addr tailcat.Addr) *tailcat.Client {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.clients[addr]
	if !ok {
		c = &tailcat.Client{
			Server:     addr,
			Key:        n.clientKey,
			Logf:       slogf(n.logger, "tailcat", slog.LevelDebug),
			DERPMapURL: n.cfg.tailcatDERPMapURL,
		}
		n.clients[addr] = c
	}
	return c
}

// ready always succeeds: tailcat has no connection state to wait for once
// the listeners are open, and clients connect on demand.
func (n *tailcatNetwork) ready(context.Context) error { return nil }

func (n *tailcatNetwork) close(time.Time) {
	if n.server != nil {
		if err := n.server.Close(); err != nil {
			n.logger.Warn("Error shutting down the tailcat server", "error", err)
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.clients {
		c.Close()
	}
}

// loadOrCreateKey reads the tailcat key at path or, if it doesn't exist,
// creates a new one. complete, if non-nil, fills in a loaded or new key; the
// file is (re)written if it changed it.
func loadOrCreateKey(path string, complete func(*tailcat.PrivateKey) error) (*tailcat.PrivateKey, error) {
	var k *tailcat.PrivateKey
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		k = new(tailcat.PrivateKey)
		if err := json.Unmarshal(b, k); err != nil {
			return nil, fmt.Errorf("reading tailcat key %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		k = tailcat.NewPrivateKey()
	default:
		return nil, fmt.Errorf("reading tailcat key: %w", err)
	}
	if complete != nil {
		if err := complete(k); err != nil {
			return nil, err
		}
	}
	nb, err := json.MarshalIndent(k, "", "\t")
	if err != nil {
		return nil, err
	}
	if string(nb) == string(b) {
		return k, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, nb, 0o600); err != nil {
		return nil, fmt.Errorf("saving tailcat key: %w", err)
	}
	return k, nil
}

// parseNodeKeys parses a comma-separated list of node keys, nodekey:<hex>.
func parseNodeKeys(s string) ([]key.NodePublic, error) {
	var keys []key.NodePublic
	for ks := range strings.SplitSeq(s, ",") {
		ks = strings.TrimSpace(ks)
		if ks == "" {
			continue
		}
		var k key.NodePublic
		if err := k.UnmarshalText([]byte(ks)); err != nil {
			return nil, fmt.Errorf("invalid key %q in -tailcat-allow, expected nodekey:<hex>: %w", ks, err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// isTailcatAddr reports whether s is a valid tailcat address.
func isTailcatAddr(s string) bool {
	if !strings.HasPrefix(s, "tc") {
		return false
	}
	_, err := tailcat.ParseAddr(tailcat.Addr(s))
	return err == nil
}

// writeFileAtomic writes data to path through a temporary file, so readers
// never see it partially written.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
