package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"tailscale.com/envknob"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tsnet"
	"tailscale.com/types/logger"
)

const usage = `Usage: tsproxy [options] [MAPPING...]

Serves local services on the tailnet (-serve) and forwards tailnet
services to local listeners (-forward). Both options can be repeated, and
MAPPING arguments are the same as -serve. At least one mapping is required.

-serve, listen on the tailnet and connect to a local service:
[PORT=]DEST[,tls]
  DEST is HOST:PORT or unix:/path/to.sock. PORT is the port on the tailnet;
  it defaults to DEST's port and is required for unix sockets. With ",tls"
  the port serves TLS using the device's Tailscale certificate (HTTPS and
  MagicDNS must be enabled in the tailnet).

-forward, listen locally and connect to a tailnet service:
[LISTEN=]HOST:PORT
  HOST:PORT is an address on the tailnet. LISTEN is a PORT (bound to
  127.0.0.1), HOST:PORT or unix:/path/to.sock; it defaults to 127.0.0.1
  and the tailnet port.

With -tailcat (experimental), tailcat is used instead of a tailnet: no
Tailscale account or authkey is needed. -serve mappings listen on this
proxy's tailcat address, which is printed alone on stdout (or written to
-tailcat-addr-file), and the HOST of -forward mappings is the tailcat
address of another proxy or "tailcat serve". ",tls" isn't supported.

Examples:
  tsproxy -hostname plex 127.0.0.1:32400
  tsproxy -hostname web -serve 80=127.0.0.1:8080 -serve 443=127.0.0.1:8080,tls
  tsproxy -hostname app -serve 9000=unix:/run/app.sock -forward 5432=db:5432 -forward unix:/tmp/redis.sock=cache:6379
  tsproxy -tailcat -serve 8080=127.0.0.1:8080 -forward 5432=tcXXXX:5432

Options:
`

// serveSpecs returns the specs of the -serve mappings: the -serve options
// followed by the MAPPING arguments.
func (c *serveConfig) serveSpecs(args []string) []string {
	return slices.Concat([]string(c.serve), args)
}

// webUIPort is the tailnet port of the Tailscale web interface (-webui).
const webUIPort = 5252

// stringList is a flag.Value collecting every use of a repeatable flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ", ") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

type serveConfig struct {
	version     bool
	hostname    string
	authKey     string
	authKeyFile string
	storageDir  string
	controlURL  string
	noLogUpload bool
	upTimeout   time.Duration

	shutdownTimeout time.Duration
	healthAddr      string
	webUI           bool
	tags            string
	logLevel        slog.Level
	serve           stringList
	forward         stringList

	tailcat           bool
	tailcatAddrFile   string
	tailcatAllow      string
	tailcatDERPMapURL string

	// setFlags are the flags given on the command line.
	setFlags map[string]bool

	// tempDir is the temporary tsnet directory used by ephemeral nodes.
	tempDir string
	// cleanupFiles are other files to remove on exit. They are only added
	// during startup, before the shutdown watchdog can call cleanup.
	cleanupFiles []string
}

func (c *serveConfig) configureByFlags(fs *flag.FlagSet) {
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}
	fs.Var(&c.serve, "serve", "Serve a local service on the tailnet (or tailcat): [PORT=]DEST[,tls]. Can be repeated")
	fs.Var(&c.forward, "forward", "Forward a tailnet (or tailcat) service to a local listener: [LISTEN=]HOST:PORT. Can be repeated")
	fs.BoolVar(&c.tailcat, "tailcat", false, "Use tailcat instead of a tailnet, without a Tailscale account or authkey. Experimental")
	fs.StringVar(&c.tailcatAddrFile, "tailcat-addr-file", "", "With -tailcat, write this proxy's tailcat address to this file instead of printing it to stdout. Removed on exit unless -dir keeps the address stable")
	fs.StringVar(&c.tailcatAllow, "tailcat-allow", "", "With -tailcat, comma-separated client keys (nodekey:<hex>) allowed to connect to -serve mappings. If empty, anyone with the address can connect")
	fs.StringVar(&c.tailcatDERPMapURL, "tailcat-derpmap-url", "", "With -tailcat, URL of the DERP map listing the relays to use, instead of tailcat's public ones")
	fs.BoolVar(&c.version, "version", false, "Prints program version")
	fs.StringVar(&c.hostname, "hostname", "", "Name for the device this proxy represents")
	fs.StringVar(&c.authKey, "authkey", "", "Tailscale device authkey (defaults to the TS_AUTHKEY environment variable)")
	fs.StringVar(&c.authKeyFile, "authkey-file", "", "File containing the Tailscale device authkey. Avoids exposing the key in the process arguments or environment")
	fs.StringVar(&c.tags, "tags", "", "Comma-separated tags to advertise for the device, e.g. tag:proxy,tag:web. Required when the authkey is an OAuth client secret")
	fs.StringVar(&c.storageDir, "dir", "", "State storage directory. If set, the device is persistent and keeps its identity across restarts (with -tailcat, its tailcat address). If not, it is ephemeral and removed from the tailnet on shutdown (with -tailcat, the address changes on every run)")
	fs.StringVar(&c.controlURL, "control-url", "", "Set if the coordination server is not the default")
	fs.DurationVar(&c.upTimeout, "up-timeout", time.Minute, "How long to wait for the device to connect to the tailnet (or tailcat) before exiting. 0 waits forever")
	fs.DurationVar(&c.shutdownTimeout, "shutdown-timeout", 5*time.Second, "Total time to shut down: open connections get until 1s before it to finish (half of it if shorter), then they are closed and the device leaves the tailnet. Set it below your supervisor's kill timeout. Exits with status 1 if it's exceeded, and a second signal exits immediately")
	fs.StringVar(&c.healthAddr, "health-addr", "", "Address to serve HTTP health checks on, e.g. 127.0.0.1:9002: /healthz (process is up) and /readyz (proxy is listening and connected to the tailnet). Disabled if empty")
	fs.BoolVar(&c.webUI, "webui", false, fmt.Sprintf("Run the Tailscale web interface for this device on tailnet port %d", webUIPort))
	fs.BoolVar(&c.noLogUpload, "no-log-upload", false, "Don't upload tailscale logs to Tailscale. Tailscale can't provide support for devices that opt out")
	fs.TextVar(&c.logLevel, "log-level", slog.LevelInfo, "Log level to use (debug, info, warn, error). Tailscale's internal logs are shown at debug")
}

func (c *serveConfig) createServer(log *slog.Logger) (*tsnet.Server, error) {
	authKey, err := c.resolveAuthKey()
	if err != nil {
		return nil, err
	}
	tags, err := parseTags(c.tags)
	if err != nil {
		return nil, err
	}
	if len(tags) == 0 && strings.HasPrefix(authKey, oauthSecretPrefix) {
		return nil, errors.New("-tags is required when the authkey is an OAuth client secret")
	}

	srv := &tsnet.Server{
		Hostname:   c.hostname,
		AuthKey:    authKey,
		Dir:        c.storageDir,
		ControlURL: c.controlURL,
		Ephemeral:  c.ephemeral(),

		RunWebClient:  c.webUI,
		AdvertiseTags: tags,
		// Messages for the user, like the node's state or a login URL.
		UserLogf: slogf(log, "tailscale", slog.LevelInfo),
	}
	// Tailscale's backend logs are verbose, so only show them for debugging.
	// Formatting them is skipped entirely at other levels.
	if log.Enabled(context.Background(), slog.LevelDebug) {
		srv.Logf = slogf(log, "tailscale", slog.LevelDebug)
	}
	if c.noLogUpload {
		envknob.SetNoLogsNoSupport()
	}

	if srv.Ephemeral {
		// The node identity lives in memory. tsnet still needs a directory for
		// other files, so use a temporary one that cleanup removes.
		store, err := mem.New(nil, "")
		if err != nil {
			return nil, fmt.Errorf("error creating in-memory state store: %w", err)
		}
		srv.Store = store

		dir, err := os.MkdirTemp("", "tsproxy-")
		if err != nil {
			return nil, fmt.Errorf("error creating temporary directory: %w", err)
		}
		srv.Dir = dir
		c.tempDir = dir
	}

	return srv, nil
}

// reservedPorts returns the tailnet ports used by the device itself, which
// mappings can't listen on.
func (c *serveConfig) reservedPorts() map[int]string {
	if c.webUI {
		return map[int]string{webUIPort: "-webui"}
	}
	return nil
}

// oauthSecretPrefix starts Tailscale OAuth client secrets. tsnet exchanges
// them for a new auth key on every start, which requires tags.
const oauthSecretPrefix = "tskey-client-"

// parseTags parses a comma-separated list of tags like "tag:a, tag:b".
func parseTags(s string) ([]string, error) {
	var tags []string
	for t := range strings.SplitSeq(s, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		name, ok := strings.CutPrefix(t, "tag:")
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid tag %q: tags must look like tag:name", t)
		}
		if !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	return tags, nil
}

// resolveAuthKey returns the authkey from -authkey, -authkey-file or the
// TS_AUTHKEY environment variable, in that order. The environment variable is
// read here rather than used as the flag default so the key is never printed
// by the usage output.
func (c *serveConfig) resolveAuthKey() (string, error) {
	if c.authKey != "" && c.authKeyFile != "" {
		return "", errors.New("only one of -authkey and -authkey-file can be set")
	}
	key := c.authKey
	if c.authKeyFile != "" {
		b, err := os.ReadFile(c.authKeyFile)
		if err != nil {
			return "", fmt.Errorf("reading authkey file: %w", err)
		}
		key = strings.TrimSpace(string(b))
		if key == "" {
			return "", fmt.Errorf("authkey file %s is empty", c.authKeyFile)
		}
	}
	if key == "" {
		key = os.Getenv("TS_AUTHKEY")
	}
	if key == "" {
		return "", errors.New("an authkey must be provided with -authkey, -authkey-file or TS_AUTHKEY")
	}
	return key, nil
}

// ephemeral reports whether the proxy runs as an ephemeral node. That is the
// case unless a state directory is given.
func (c *serveConfig) ephemeral() bool {
	return c.storageDir == ""
}

// removeOnCleanup adds a file for cleanup to remove. It must only be called
// during startup.
func (c *serveConfig) removeOnCleanup(path string) {
	c.cleanupFiles = append(c.cleanupFiles, path)
}

// cleanup removes the temporary directory created for an ephemeral node and
// the files added with removeOnCleanup.
func (c *serveConfig) cleanup() error {
	var errs []error
	if c.tempDir != "" {
		errs = append(errs, os.RemoveAll(c.tempDir))
	}
	for _, f := range c.cleanupFiles {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tailnetOnlyFlags are the flags that don't apply with -tailcat.
var tailnetOnlyFlags = []string{"authkey", "authkey-file", "hostname", "tags", "control-url", "webui", "no-log-upload"}

// checkNetwork checks that the flags and mappings apply to the network in
// use: the tailnet, or tailcat with -tailcat.
func (c *serveConfig) checkNetwork(mappings []mapping) error {
	if c.tailcat {
		for _, f := range tailnetOnlyFlags {
			if c.setFlags[f] {
				return fmt.Errorf("-%s can't be used with -tailcat", f)
			}
		}
	} else {
		for f := range c.setFlags {
			if strings.HasPrefix(f, "tailcat-") {
				return fmt.Errorf("-%s requires -tailcat", f)
			}
		}
	}
	for _, m := range mappings {
		if m.dir == inbound {
			if c.tailcat && m.tls {
				return fmt.Errorf("-serve mapping %q: %s isn't supported with -tailcat", m, tlsSuffix)
			}
			continue
		}
		host, _, _ := net.SplitHostPort(m.dest.address)
		switch {
		case c.tailcat && !isTailcatAddr(host):
			return fmt.Errorf("-forward mapping %q: with -tailcat, the destination must be TAILCAT_ADDRESS:PORT", m)
		case !c.tailcat && isTailcatAddr(host):
			return fmt.Errorf("-forward mapping %q: the destination is a tailcat address, which requires -tailcat", m)
		}
	}
	return nil
}

// slogf adapts logger to the printf-style loggers used by tailscale and
// tailcat, tagging the messages with component.
func slogf(log *slog.Logger, component string, level slog.Level) logger.Logf {
	log = log.With("component", component)
	return func(format string, args ...any) {
		log.Log(context.Background(), level, strings.TrimSpace(fmt.Sprintf(format, args...)))
	}
}

func (c *serveConfig) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: c.logLevel,
	}))
}
