// Command nut-exporter serves the UPS state upsd reports, and the state the
// image's own shell processes record, as Prometheus metrics on GET /metrics,
// the image's health verdict on GET /healthz and whether upsd serves on GET
// /readyz, to requests the container makes to localhost or its own address
// and to the Host names ALLOWED_HOSTS lists. entrypoint.sh starts it,
// validates the settings its command line carries and supervises it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/measure/v3"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := exporterMain(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}

// exporterMain installs the logger, serves until ctx ends and returns the
// process exit code.
func exporterMain(ctx context.Context, args []string, stderr io.Writer) int {
	logger := newLogger(stderr)
	routeStdLog(logger)
	if err := run(ctx, args, logger); err != nil {
		logger.Error("metrics exporter stopped", "err", err.Error())
		return 1
	}
	return 0
}

// config is the exporter's command line, which entrypoint.sh builds from the
// image's validated settings.
type config struct {
	listen, upsd, ups, stateDir, user string
	hostPoweroff                      bool
}

func parseArgs(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("nut-exporter", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.listen, "listen", "", "host:port to serve /metrics, /healthz and /readyz on")
	fs.StringVar(&c.upsd, "upsd", "", "host:port of upsd")
	fs.StringVar(&c.ups, "ups", "", "UPS name upsd serves")
	fs.StringVar(&c.stateDir, "state-dir", "", "directory the image's shell processes record their state in")
	fs.StringVar(&c.user, "user", "", "user to switch to after binding, when started as root")
	fs.BoolVar(&c.hostPoweroff, "host-poweroff", false, "SHUTDOWN_ON_BATTERY_CRITICAL")
	// The flag package's error quotes the refused argument.
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return config{}, errors.New("invalid command line; nut-exporter takes the flags lifecycle.sh builds")
	}
	// ListenOps opens nothing for an address ListenAddr reads as blank.
	c.listen = httpserver.ListenAddr(c.listen, "")
	for name, v := range map[string]string{"-listen": c.listen, "-upsd": c.upsd, "-ups": c.ups, "-state-dir": c.stateDir} {
		if v == "" {
			return config{}, fmt.Errorf("%s is required", name)
		}
	}
	// The state reads open absolute paths only, so a relative directory
	// would read every record as absent.
	if !filepath.IsAbs(c.stateDir) {
		return config{}, errors.New("-state-dir must be an absolute path")
	}
	return c, nil
}

// run binds the listener before it writes the ready file, so a malformed
// address or a taken port fails before that file exists, and entrypoint.sh,
// which waits for it, stops the boot.
func run(ctx context.Context, args []string, logger *slog.Logger) error {
	cfg, err := parseArgs(args)
	if err != nil {
		return err
	}
	// Ending ctx closes the ops listener on every return before RunWithOps
	// takes it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	upsd := upsdClient{addr: cfg.upsd, ups: cfg.ups}
	state := wrapperState{dir: cfg.stateDir, proc: "/proc"}
	reg, err := buildRegistry(newExporter(upsd, state, cfg.hostPoweroff))
	if err != nil {
		return err
	}
	hosts := allowedHosts(os.Getenv("ALLOWED_HOSTS"), logger)
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Setting:    "METRICS_ADDRESS:METRICS_PORT",
		Addr:       cfg.listen,
		HostPolicy: func() *httpserver.HostPolicy { return hosts },
		Metrics:    reg.Handler(),
		Healthz:    healthzHandler(upsd),
		Readyz:     readyzHandler(upsd, state, ctx.Done()),
		Logger:     logger,
	})
	if err != nil {
		return err
	}
	if err := writeReady(cfg.stateDir); err != nil {
		return err
	}
	if err := dropPrivileges(cfg.user); err != nil {
		return err
	}
	logger.Info("metrics exporter listening", "address", ops.Addr().String())
	return httpserver.RunWithOps(ctx, ops)
}

const allowedHostsSetting = "ALLOWED_HOSTS"

// allowedHosts parses ALLOWED_HOSTS into the ops listener's Host allowlist. An
// entry no Host can match is dropped and logged by its one-based position,
// never its text, which can hold a credential; the other entries still apply.
func allowedHosts(raw string, logger *slog.Logger) *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting(allowedHostsSetting, httpserver.SplitHostSetting(raw),
		httpserver.WithHostAllowlistLogger(logger))
	if len(refused.Setting) > 0 {
		positions := make([]int, len(refused.Setting))
		for i, index := range refused.Setting {
			positions[i] = index + 1
		}
		logger.Warn("ALLOWED_HOSTS entries dropped", "setting", allowedHostsSetting, "positions", positions,
			"want", "a bare host name or IP address, with no scheme, path, CIDR prefix or wildcard")
	}
	return policy
}

// buildRegistry returns the registry run serves on /metrics.
func buildRegistry(exp *exporter) (*measure.Registry, error) {
	reg := measure.NewRegistry(metricPrefix)
	if err := exp.register(reg); err != nil {
		return nil, fmt.Errorf("register metrics: %w", err)
	}
	if err := registerBuildInfo(reg); err != nil {
		return nil, fmt.Errorf("register build info: %w", err)
	}
	return reg, nil
}

// routeStdLog makes logger the default and logs the log package's lines at
// error level. ListenOps leaves the ops server's ErrorLog nil, so net/http
// writes its own lines, a retried accept failure among them, through the log
// package (net/http Server.logf).
func routeStdLog(logger *slog.Logger) {
	slog.SetLogLoggerLevel(slog.LevelError)
	slog.SetDefault(logger)
}

// writeReady's error names -state-dir and a fixed class: the PathError's text
// holds the directory, which the operator may have set by hand.
func writeReady(dir string) error {
	err := os.WriteFile(filepath.Join(dir, readyFile), nil, 0o600)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrNotExist):
		return errors.New("-state-dir: could not write the ready file: no such directory")
	case errors.Is(err, os.ErrPermission):
		return errors.New("-state-dir: could not write the ready file: permission denied")
	case errors.Is(err, syscall.ENOTDIR):
		return errors.New("-state-dir: could not write the ready file: not a directory")
	}
	return errors.New("-state-dir: could not write the ready file")
}

// geteuid is os.Geteuid; a test that runs unprivileged reaches the root path
// through it.
var geteuid = os.Geteuid

// dropPrivileges switches a root process to name's user and group. The
// exporter needs root only to bind a port below 1024.
func dropPrivileges(name string) error {
	if name == "" || geteuid() != 0 {
		return nil
	}
	// Each error is the flag and a fixed class: user.Lookup's text holds the
	// name.
	u, err := user.Lookup(name)
	if errors.As(err, new(user.UnknownUserError)) {
		return errors.New("-user: no such user")
	}
	if err != nil {
		return errors.New("-user: user lookup failed")
	}
	uid, uidErr := strconv.Atoi(u.Uid)
	gid, gidErr := strconv.Atoi(u.Gid)
	if uidErr != nil || gidErr != nil {
		return errors.New("-user: the user's uid or gid is not numeric")
	}
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return fmt.Errorf("set groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("set gid: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("set uid: %w", err)
	}
	return nil
}

// newLogger writes logfmt records that open with level=, as the image's shell
// does, so a rule anchored at ^level=error reads this program's errors too.
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.TimeKey:
				return slog.Attr{}
			case slog.LevelKey:
				if lvl, ok := a.Value.Any().(slog.Level); ok {
					return slog.String(slog.LevelKey, levelName(lvl))
				}
			}
			return a
		},
	}))
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}
