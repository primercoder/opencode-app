package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ocremote/relay/internal/relay"
)

const version = "1.0.7"

func main() {
	var err error
	if len(os.Args) < 2 {
		err = runServe(nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	first := os.Args[1]
	switch first {
	case "serve":
		// Hidden compatibility alias for older service files.
		err = runServe(os.Args[2:])
	case "stop":
		err = runStop(os.Args[2:])
	case "service":
		err = runService(os.Args[2:])
	case "admin":
		err = runAdmin(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "--help", "-h":
		usage()
	default:
		if strings.HasPrefix(first, "-") {
			err = runServe(os.Args[1:])
			break
		}
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", first)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `ocremote-relay %s — encrypted relay for OC Remote

Usage:
  ocremote-relay [options]              start the relay (foreground)
  ocremote-relay --daemon               start in the background and return
  ocremote-relay stop                   stop the background relay
  ocremote-relay service status         system-level autostart service state
  ocremote-relay service install        install/update the system service from
                                        the current flags (systemd on Linux,
                                        LaunchDaemon on macOS; needs root)
  ocremote-relay service uninstall      remove the system service
  ocremote-relay admin <command>        inspect or revoke subjects
  ocremote-relay version

Start options:
  --data-dir <dir>        data directory (default ./data, env RELAY_DATA_DIR)
  --listen <addr>         listen address (default :8443, env RELAY_LISTEN)
  --public-url <url>      public ws:// or wss:// URL placed in phone invites
  --tls-cert <pem>        optional TLS certificate
  --tls-key <pem>         optional TLS private key
  --max-hosts <n>         active hosts (default 3, env RELAY_MAX_HOSTS)
  --max-clients <n>       phones per host room (default 3, env RELAY_MAX_CLIENTS)
  --admin-socket <path>   admin Unix socket (default <data-dir>/admin.sock)
  --log-level <level>     debug|info|warn|error (default info)
  --daemon                detach into the background, write logs to
                          <data-dir>/relay.log, then return

Admin commands:
  status                  relay state and limits
  hosts                   registered host identities
  clients                 registered phone identities
  rooms                   rooms and current occupancy
  revoke <subjectId>      revoke a host or phone identity

Service examples:
  # Install as a system-level autostart service (needs root; updates the unit
  # and restarts it when it is already running). The relay survives logout and
  # starts before any user logs in.
  sudo ocremote-relay service install --listen 0.0.0.0:8443 \
    --public-url ws://203.0.113.10:8443/ws
  systemctl enable --now ocremote-relay
  ocremote-relay service status
  sudo ocremote-relay service uninstall

Background examples:
  ocremote-relay --daemon          # start detached
  ocremote-relay stop              # graceful stop
  # When a relay is already running, serving flags update that process and
  # are applied by a self-reload (for example: --listen or --max-hosts).
  # Foreground stays the default: systemd, containers and "service install"
  # units run the relay in the foreground and own restart/autostart.

Examples:
  # Public IP, Noise NK authentication, no certificate needed
  ocremote-relay --listen 0.0.0.0:8443 \
    --public-url ws://203.0.113.10:8443/ws

  # Optional TLS in front of the same Noise protocol
  ocremote-relay --listen 0.0.0.0:8443 \
    --public-url wss://relay.example.com/ws \
    --tls-cert /etc/ocremote/fullchain.pem \
    --tls-key /etc/ocremote/privkey.pem

  # Allow at most 3 hosts, 3 phones per host
  ocremote-relay --max-hosts 3 --max-clients 3

  ocremote-relay admin status
  ocremote-relay admin rooms
  ocremote-relay admin revoke sub_1234

Host connection:
  Hosts connect with only the relay IP and port, for example:
    ocremote relay 203.0.113.10:8443
  Any OC Remote host that implements the relay protocol may register until
  --max-hosts is reached. Phone invites are created only when a host pairs.

Environment:
  RELAY_DATA_DIR, RELAY_LISTEN, RELAY_PUBLIC_URL, RELAY_ADMIN_SOCKET,
  RELAY_MAX_HOSTS, RELAY_MAX_CLIENTS, RELAY_LOG_LEVEL,
  RELAY_TLS_CERT, RELAY_TLS_KEY
`, version)
}

// serveConfig collects everything a relay run needs. It is shared by the
// foreground/daemon flow and by `service install`, which freezes the current
// flags into the system unit.
type serveConfig struct {
	dataDir     string
	listen      string
	publicURL   string
	certFile    string
	keyFile     string
	maxHosts    int
	maxClients  int
	adminSocket string
	logLevel    string
	daemon      bool
	daemonized  bool

	// explicit records which flags the user actually passed on the command
	// line; only those are persisted back to the config file.
	explicit map[string]bool
}

// configFileName lives inside the data directory. The data directory itself
// cannot come from the file (the file is found through it), so --data-dir and
// RELAY_DATA_DIR keep their flag/env precedence.
const configFileName = "relay-config.json"

func configFilePath(dataDir string) string {
	return filepath.Join(dataDir, configFileName)
}

type relayFileConfig struct {
	Listen      string `json:"listen,omitempty"`
	PublicURL   string `json:"publicUrl,omitempty"`
	CertFile    string `json:"tlsCert,omitempty"`
	KeyFile     string `json:"tlsKey,omitempty"`
	MaxHosts    int    `json:"maxHosts,omitempty"`
	MaxClients  int    `json:"maxClients,omitempty"`
	AdminSocket string `json:"adminSocket,omitempty"`
	LogLevel    string `json:"logLevel,omitempty"`
}

// execArgs renders the serving flags for a detached re-exec.
func (c *serveConfig) execArgs() []string {
	args := []string{
		"--data-dir", c.dataDir,
		"--listen", c.listen,
		"--max-hosts", strconv.Itoa(c.maxHosts),
		"--max-clients", strconv.Itoa(c.maxClients),
		"--log-level", c.logLevel,
	}
	if c.publicURL != "" {
		args = append(args, "--public-url", c.publicURL)
	}
	if c.certFile != "" {
		args = append(args, "--tls-cert", c.certFile)
	}
	if c.keyFile != "" {
		args = append(args, "--tls-key", c.keyFile)
	}
	if c.adminSocket != "" {
		args = append(args, "--admin-socket", c.adminSocket)
	}
	return args
}

func (c *serveConfig) validate() error {
	if c.maxHosts <= 0 {
		return errors.New("--max-hosts must be greater than zero")
	}
	if c.maxClients <= 0 {
		return errors.New("--max-clients must be greater than zero")
	}
	if (c.certFile == "") != (c.keyFile == "") {
		return errors.New("--tls-cert and --tls-key must be provided together")
	}
	return nil
}

// parseServeFlags builds the config without touching process state; used by
// runServe and by `service install`.
func parseServeFlags(args []string) (*serveConfig, error) {
	flags := flag.NewFlagSet("ocremote-relay", flag.ContinueOnError)
	cfg := &serveConfig{explicit: map[string]bool{}}
	flags.StringVar(&cfg.dataDir, "data-dir", env("RELAY_DATA_DIR", "./data"), "data directory")
	flags.StringVar(&cfg.listen, "listen", env("RELAY_LISTEN", ":8443"), "listen address")
	flags.StringVar(&cfg.publicURL, "public-url", env("RELAY_PUBLIC_URL", ""), "public ws(s) URL")
	flags.StringVar(&cfg.certFile, "tls-cert", env("RELAY_TLS_CERT", ""), "TLS certificate")
	flags.StringVar(&cfg.keyFile, "tls-key", env("RELAY_TLS_KEY", ""), "TLS private key")
	flags.IntVar(&cfg.maxHosts, "max-hosts", envInt("RELAY_MAX_HOSTS", 3), "active hosts")
	flags.IntVar(&cfg.maxClients, "max-clients", envInt("RELAY_MAX_CLIENTS", 3), "phones per room")
	flags.StringVar(&cfg.adminSocket, "admin-socket", env("RELAY_ADMIN_SOCKET", ""), "admin Unix socket")
	flags.StringVar(&cfg.logLevel, "log-level", env("RELAY_LOG_LEVEL", "info"), "log level")
	flags.BoolVar(&cfg.daemon, "daemon", false, "run in the background and return")
	// Internal marker appended by daemonize() so the detached child does not
	// fork again. Hidden from help via a blank description.
	flags.BoolVar(&cfg.daemonized, "daemonized", false, "")
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	// Remember exactly which options the user passed; only those are written
	// back to the config file so the file keeps reflecting intent.
	flags.Visit(func(f *flag.Flag) { cfg.explicit[f.Name] = true })

	// Layer the saved config under explicit flags/env: a bare `serve` (the
	// system service unit) picks up everything the user ever configured, and
	// passing a flag overrides it for this run and updates the file.
	if err := cfg.applyFileConfig(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// explicitAny reports whether any serving option (not --daemon/--daemonized)
// came from the command line.
func (c *serveConfig) explicitAny() bool {
	for _, name := range []string{"listen", "public-url", "tls-cert", "tls-key", "max-hosts", "max-clients", "admin-socket", "log-level"} {
		if c.explicit[name] {
			return true
		}
	}
	return false
}

// applyFileConfig merges <data-dir>/relay-config.json beneath the parsed
// flags: file values only fill options that were not set by flag or env.
func (c *serveConfig) applyFileConfig() error {
	data, err := os.ReadFile(configFilePath(c.dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read config: %w", err)
	}
	var saved relayFileConfig
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("parse %s: %w", configFilePath(c.dataDir), err)
	}
	if !c.explicit["listen"] && !isEnvSet("RELAY_LISTEN") && saved.Listen != "" {
		c.listen = saved.Listen
	}
	if !c.explicit["public-url"] && !isEnvSet("RELAY_PUBLIC_URL") && saved.PublicURL != "" {
		c.publicURL = saved.PublicURL
	}
	if !c.explicit["tls-cert"] && !isEnvSet("RELAY_TLS_CERT") && saved.CertFile != "" {
		c.certFile = saved.CertFile
	}
	if !c.explicit["tls-key"] && !isEnvSet("RELAY_TLS_KEY") && saved.KeyFile != "" {
		c.keyFile = saved.KeyFile
	}
	if !c.explicit["max-hosts"] && !isEnvSet("RELAY_MAX_HOSTS") && saved.MaxHosts > 0 {
		c.maxHosts = saved.MaxHosts
	}
	if !c.explicit["max-clients"] && !isEnvSet("RELAY_MAX_CLIENTS") && saved.MaxClients > 0 {
		c.maxClients = saved.MaxClients
	}
	if !c.explicit["admin-socket"] && !isEnvSet("RELAY_ADMIN_SOCKET") && saved.AdminSocket != "" {
		c.adminSocket = saved.AdminSocket
	}
	if !c.explicit["log-level"] && !isEnvSet("RELAY_LOG_LEVEL") && saved.LogLevel != "" {
		c.logLevel = saved.LogLevel
	}
	return nil
}

// saveFileConfig persists the effective serving options so future bare runs
// (and the system service unit, which passes only --data-dir) reuse them.
func (c *serveConfig) saveFileConfig() error {
	saved := relayFileConfig{
		Listen:      c.listen,
		PublicURL:   c.publicURL,
		CertFile:    c.certFile,
		KeyFile:     c.keyFile,
		MaxHosts:    c.maxHosts,
		MaxClients:  c.maxClients,
		AdminSocket: c.adminSocket,
		LogLevel:    c.logLevel,
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dataDir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(c.dataDir, ".relay-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), configFilePath(c.dataDir))
}

func isEnvSet(name string) bool {
	_, ok := os.LookupEnv(name)
	return ok
}

func runServe(args []string) error {
	cfg, err := parseServeFlags(args)
	if err != nil {
		return err
	}
	if err := cfg.validate(); err != nil {
		return err
	}
	// A second invocation with serving flags is a live reconfiguration request.
	// Persist first, then ask the existing process to re-exec itself from the
	// saved config. This keeps the singleton process and its service ownership.
	if cfg.explicitAny() && !cfg.daemonized {
		if data, readErr := os.ReadFile(pidFilePath(cfg.dataDir)); readErr == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pidAlive(pid) && pid != os.Getpid() {
				if saveErr := cfg.saveFileConfig(); saveErr != nil {
					return fmt.Errorf("save config: %w", saveErr)
				}
				if signalErr := syscall.Kill(pid, syscall.SIGHUP); signalErr != nil {
					return fmt.Errorf("reload relay (pid %d): %w", pid, signalErr)
				}
				fmt.Printf("ocremote-relay configuration updated (pid %d)\n", pid)
				return nil
			}
		}
	}
	// The daemonized child must never daemonize again.
	if cfg.daemon && !cfg.daemonized {
		return daemonize(cfg)
	}

	// Singleton: a live pid file means another relay owns this data dir.
	pidPath := pidFilePath(cfg.dataDir)
	if err := checkPidFile(pidPath); err != nil {
		return err
	}

	logger := newLogger(cfg.logLevel)
	slog.SetDefault(logger)

	publicURL := cfg.publicURL
	if publicURL == "" {
		publicURL = derivePublicURL(cfg.listen, cfg.certFile != "")
		if strings.Contains(publicURL, "://127.0.0.1") || strings.Contains(publicURL, "://localhost") {
			if !cfg.daemonized {
				fmt.Fprintf(os.Stderr, "warning: --public-url is not set; phone invites will use %s. Pass the public IP or domain for remote hosts.\n", publicURL)
			}
		}
	}
	if cfg.certFile != "" {
		if _, err := relay.ResolveTLS(relay.TLSOptions{
			DataDir:  cfg.dataDir,
			CertFile: cfg.certFile,
			KeyFile:  cfg.keyFile,
			Host:     relay.TLSHostFromURL(publicURL, cfg.listen),
		}); err != nil {
			return fmt.Errorf("relay TLS: %w", err)
		}
	}

	if err := os.MkdirAll(cfg.dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := writePidFile(pidPath); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}

	defer os.Remove(pidPath)

	store, err := relay.OpenStore(filepath.Join(cfg.dataDir, "relay.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	relayKey, err := relay.LoadOrCreateRelayKey(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("relay identity: %w", err)
	}
	server := relay.New(relay.Config{
		Store:      store,
		PublicURL:  publicURL,
		RelayKey:   relayKey,
		MaxHosts:   cfg.maxHosts,
		MaxClients: cfg.maxClients,
	})

	socket := cfg.adminSocket
	if socket == "" {
		socket = filepath.Join(cfg.dataDir, "admin.sock")
	}
	httpServer := &http.Server{
		Addr:              cfg.listen,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	adminServer, listener, err := server.ServeAdmin(socket)
	if err != nil {
		return fmt.Errorf("admin socket: %w", err)
	}
	defer func() {
		_ = adminServer.Close()
		_ = listener.Close()
		_ = os.Remove(socket)
	}()

	network, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	defer network.Close()
	if cfg.explicitAny() {
		if err := cfg.saveFileConfig(); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		<-hup
		// Replacing the process preserves the pid file, service ownership, and
		// foreground/daemon mode while reopening the requested listen address.
		exe, resolveErr := os.Executable()
		if resolveErr != nil {
			slog.Error("resolve relay executable for reload", "error", resolveErr)
			return
		}
		if execErr := syscall.Exec(exe, []string{exe, "serve", "--data-dir", cfg.dataDir}, os.Environ()); execErr != nil {
			slog.Error("reload relay", "error", execErr)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdown)
		server.Close()
	}()

	hosts, _ := store.ActiveHostCount()
	fmt.Printf("ocremote-relay %s\n", version)
	fmt.Printf("relay id   %s\n", store.RelayID())
	fmt.Printf("listen     %s\n", cfg.listen)
	fmt.Printf("ws url     %s\n", publicURL)
	if cfg.certFile == "" {
		fmt.Printf("tls        off (Noise NK still encrypts auth and control frames)\n")
	} else {
		fmt.Printf("tls        on (%s)\n", cfg.certFile)
	}
	fmt.Printf("hosts      %d/%d active\n", hosts, cfg.maxHosts)
	fmt.Printf("phones     %d per host\n", cfg.maxClients)
	fmt.Printf("data       %s\n", cfg.dataDir)
	fmt.Printf("admin      %s\n", socket)
	fmt.Println()

	slog.Info("ocremote relay listening", "addr", cfg.listen, "publicUrl", publicURL, "relayId", store.RelayID(), "tls", cfg.certFile != "", "maxHosts", cfg.maxHosts, "maxClients", cfg.maxClients)
	slog.Info("relay admin socket ready", "path", socket)

	var serveErr error
	if cfg.certFile != "" {
		serveErr = httpServer.ServeTLS(network, cfg.certFile, cfg.keyFile)
	} else {
		serveErr = httpServer.Serve(network)
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func runAdmin(args []string) error {
	// The Go flag package stops parsing at the first positional argument, so
	// "admin status --data-dir X" would drop --data-dir and fall back to
	// ./data. Lift the subcommand out first; flags may then appear anywhere.
	command := ""
	if len(args) > 0 {
		switch args[0] {
		case "status", "hosts", "clients", "rooms", "revoke":
			command = args[0]
			args = args[1:]
		}
	}
	flags := flag.NewFlagSet("admin", flag.ContinueOnError)
	dataDir := flags.String("data-dir", env("RELAY_DATA_DIR", "./data"), "data directory")
	flags.String("admin-socket", "", "admin Unix socket")
	flags.String("public-url", "", "public ws(s) URL")
	jsonOut := flags.Bool("json", false, "print JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	rest := flags.Args()
	if command == "" {
		if len(rest) == 0 {
			return errors.New("missing admin command (status|hosts|clients|rooms|revoke)")
		}
		command = rest[0]
		rest = rest[1:]
	}
	configArgs := []string{"--data-dir", *dataDir}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "admin-socket" || f.Name == "public-url" {
			configArgs = append(configArgs, "--"+f.Name, f.Value.String())
		}
	})
	cfg, err := parseServeFlags(configArgs)
	if err != nil {
		return err
	}
	if cfg.adminSocket == "" {
		cfg.adminSocket = filepath.Join(*dataDir, "admin.sock")
	}

	client, running, err := newAdminClient(cfg.adminSocket)
	if err != nil {
		return err
	}
	if !running {
		store, err := relay.OpenStore(filepath.Join(*dataDir, "relay.db"))
		if err != nil {
			return fmt.Errorf("relay is not running and data store could not be opened: %w", err)
		}
		defer store.Close()
		if cfg.publicURL == "" {
			cfg.publicURL = derivePublicURL(cfg.listen, cfg.certFile != "")
		}
		client = &directAdmin{store: store, config: cfg}
	}

	switch command {
	case "status":
		status, err := client.status()
		if err != nil {
			return err
		}
		if *jsonOut {
			return printValue(status, true)
		}
		return printStatus(status)
	case "hosts":
		data, err := client.subjects()
		if err != nil {
			return err
		}
		return printSubjects(data, relay.KindHost, *jsonOut)
	case "clients":
		data, err := client.subjects()
		if err != nil {
			return err
		}
		return printSubjects(data, relay.KindClient, *jsonOut)
	case "rooms":
		data, err := client.rooms()
		if err != nil {
			return err
		}
		return printValue(data, true)
	case "revoke":
		if len(rest) != 1 {
			return errors.New("revoke needs a subject id")
		}
		subject, err := client.revoke(rest[0])
		if err != nil {
			return err
		}
		return printValue(subject, *jsonOut)
	default:
		return fmt.Errorf("unknown admin command %q", command)
	}
}

func printSubjects(data []relay.Subject, kind string, asJSON bool) error {
	filtered := make([]relay.Subject, 0, len(data))
	for _, subject := range data {
		if subject.Kind == kind {
			filtered = append(filtered, subject)
		}
	}
	if asJSON {
		return printValue(filtered, true)
	}
	if len(filtered) == 0 {
		fmt.Printf("no %s subjects\n", kind)
		return nil
	}
	if kind == relay.KindHost {
		fmt.Printf("%-24s %-20s %-24s %-18s %-10s %s\n", "ID", "NAME", "HOST ID", "ROOM", "SEEN", "STATE")
		for _, subject := range filtered {
			fmt.Printf("%-24s %-20s %-24s %-18s %-10s %s\n", subject.ID, subject.Name, subject.HostID, subject.Room, formatTime(subject.LastSeenAt), subjectState(subject))
		}
		return nil
	}
	fmt.Printf("%-24s %-20s %-18s %-10s %s\n", "ID", "NAME", "ROOM", "SEEN", "STATE")
	for _, subject := range filtered {
		fmt.Printf("%-24s %-20s %-18s %-10s %s\n", subject.ID, subject.Name, subject.Room, formatTime(subject.LastSeenAt), subjectState(subject))
	}
	return nil
}

func subjectState(subject relay.Subject) string {
	if subject.RevokedAt > 0 {
		return "revoked"
	}
	return "active"
}

func printStatus(value map[string]any) error {
	fmt.Printf("relay id   %v\n", value["relayId"])
	fmt.Printf("version    %v\n", value["v"])
	fmt.Printf("ws url     %v\n", value["wsUrl"])
	fmt.Printf("hosts      %v/%v active\n", value["hosts"], value["maxHosts"])
	fmt.Printf("phones     %v per host\n", value["maxClients"])
	if rooms, ok := value["rooms"].([]any); ok {
		fmt.Printf("rooms      %d\n", len(rooms))
	}
	return nil
}

type adminAPI interface {
	status() (map[string]any, error)
	subjects() ([]relay.Subject, error)
	rooms() (any, error)
	revoke(subjectID string) (any, error)
}

type httpAdmin struct {
	client *http.Client
	base   string
}

func newAdminClient(socketPath string) (adminAPI, bool, error) {
	if _, err := os.Stat(socketPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &httpAdmin{client: &http.Client{Transport: transport, Timeout: 10 * time.Second}, base: "http://unix"}, true, nil
}

func (a *httpAdmin) call(method, path string, body any, target any) error {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = strings.NewReader(string(raw))
	}
	request, err := http.NewRequest(method, a.base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	if response.StatusCode >= 400 {
		var failure struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &failure)
		if failure.Message != "" {
			return fmt.Errorf("%s: %s", failure.Error, failure.Message)
		}
		return fmt.Errorf("admin request failed with HTTP %d", response.StatusCode)
	}
	if target == nil {
		return nil
	}
	return json.Unmarshal(raw, target)
}

func (a *httpAdmin) status() (map[string]any, error) {
	var value map[string]any
	return value, a.call(http.MethodGet, "/v1/admin/status", nil, &value)
}

func (a *httpAdmin) subjects() ([]relay.Subject, error) {
	var response struct {
		Data []relay.Subject `json:"data"`
	}
	return response.Data, a.call(http.MethodGet, "/v1/admin/subjects", nil, &response)
}

func (a *httpAdmin) rooms() (any, error) {
	var value any
	return value, a.call(http.MethodGet, "/v1/admin/rooms", nil, &value)
}

func (a *httpAdmin) revoke(subjectID string) (any, error) {
	var value any
	return value, a.call(http.MethodPost, "/v1/admin/revoke", map[string]any{"subjectId": subjectID}, &value)
}

type directAdmin struct {
	store  *relay.Store
	config *serveConfig
}

func (a *directAdmin) status() (map[string]any, error) {
	subjects, err := a.store.ListSubjects()
	if err != nil {
		return nil, err
	}
	rooms, err := a.store.ListRooms()
	if err != nil {
		return nil, err
	}
	hosts, clients := 0, 0
	for _, subject := range subjects {
		if subject.RevokedAt > 0 {
			continue
		}
		if subject.Kind == relay.KindHost {
			hosts++
		} else {
			clients++
		}
	}
	return map[string]any{
		"relayId":      a.store.RelayID(),
		"v":            3,
		"wsUrl":        a.config.publicURL,
		"hosts":        hosts,
		"maxHosts":     a.config.maxHosts,
		"clients":      clients,
		"maxClients":   a.config.maxClients,
		"rooms":        rooms,
		"offline":      true,
		"protocolNote": "relay is not running; limits are shown from the saved configuration",
	}, nil
}

func (a *directAdmin) subjects() ([]relay.Subject, error) { return a.store.ListSubjects() }
func (a *directAdmin) rooms() (any, error)                { return a.store.ListRooms() }

func (a *directAdmin) revoke(subjectID string) (any, error) {
	subject, err := a.store.RevokeSubject(subjectID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": subject.ID, "kind": subject.Kind, "revokedAt": subject.RevokedAt, "note": "relay is not running; live connections are already gone"}, nil
}

func derivePublicURL(listen string, tls bool) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = "127.0.0.1", "8443"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "ws"
	if tls {
		scheme = "wss"
	}
	if port == "" {
		return fmt.Sprintf("%s://%s/ws", scheme, host)
	}
	return fmt.Sprintf("%s://%s:%s/ws", scheme, host, port)
}

func printValue(value any, _ bool) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

func formatTime(unix int64) string {
	if unix <= 0 {
		return "-"
	}
	return time.Unix(unix, 0).Format("2006-01-02 15:04")
}

func newLogger(level string) *slog.Logger {
	parsed := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		parsed = slog.LevelDebug
	case "warn":
		parsed = slog.LevelWarn
	case "error":
		parsed = slog.LevelError
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: parsed}))
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envInt(key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}
