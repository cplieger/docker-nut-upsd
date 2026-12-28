package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"strconv"
	"syscall"

	"github.com/cplieger/docker-nut-upsd/internal/upsd"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/measure/v3"
)

// exporterMain serves the UPS's state and the leading program's as Prometheus
// metrics on GET /metrics, the image's health verdict on GET /healthz and
// whether upsd serves on GET /readyz, to an IP address, localhost and the names
// ALLOWED_HOSTS lists. The leading program starts it, with a pipe it hears
// states from and one it writes to when it listens.
func exporterMain(ctx context.Context, args []string, logger *slog.Logger) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := &leadState{}
	go func() {
		state.follow(os.NewFile(3, "states"))
		cancel() // the leading program is gone
	}()
	ready := os.NewFile(4, "ready")
	err := exporterRun(ctx, args, state, func() {
		_, _ = ready.Write([]byte{1})
		_ = ready.Close()
	}, logger)
	if err != nil {
		logger.Error("metrics exporter stopped", "err", err.Error())
		return 1
	}
	return 0
}

// config is the exporter's command line, which exporterCommand builds from the
// judged settings.
type config struct {
	listen, upsd, ups, user string
	hostPoweroff            bool
}

func parseArgs(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("exporter", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.listen, "listen", "", "host:port to serve /metrics, /healthz and /readyz on")
	fs.StringVar(&c.upsd, "upsd", "", "host:port of upsd")
	fs.StringVar(&c.ups, "ups", "", "UPS name")
	fs.StringVar(&c.user, "user", "", "user to switch to after binding, when started as root")
	fs.BoolVar(&c.hostPoweroff, "host-poweroff", false, "SHUTDOWN_ON_BATTERY_CRITICAL")
	// The flag package's error quotes the refused argument.
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return config{}, errors.New("invalid command line; the exporter takes the flags exporterCommand builds")
	}
	// ListenOps opens nothing for an address ListenAddr reads as blank.
	c.listen = httpserver.ListenAddr(c.listen, "")
	for name, v := range map[string]string{"-listen": c.listen, "-upsd": c.upsd, "-ups": c.ups} {
		if v == "" {
			return config{}, fmt.Errorf("%s is required", name)
		}
	}
	return c, nil
}

// exporterRun calls ready once it listens, so a malformed address or a taken
// port ends it before, and stops the container's start.
func exporterRun(ctx context.Context, args []string, state *leadState, ready func(), logger *slog.Logger) error {
	cfg, err := parseArgs(args)
	if err != nil {
		return err
	}
	// Ending ctx closes the ops listener on every return before RunWithOps
	// takes it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	server := upsd.Client{Addr: cfg.upsd, UPS: cfg.ups}
	reg, err := buildRegistry(newExporter(server, state, cfg.hostPoweroff))
	if err != nil {
		return err
	}
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Setting:      "METRICS_ADDRESS:METRICS_PORT",
		Addr:         cfg.listen,
		HostsSetting: "ALLOWED_HOSTS",
		Hosts:        httpserver.SplitHostSetting(os.Getenv("ALLOWED_HOSTS")),
		Metrics:      reg.Handler(),
		Healthz:      healthzHandler(server),
		Readyz:       readyzHandler(server, state, ctx.Done()),
		Logger:       logger,
	})
	if err != nil {
		return err
	}
	if err := dropPrivileges(cfg.user); err != nil {
		return err
	}
	ready()
	logger.Info("metrics exporter listening", "address", ops.Addr().String())
	return httpserver.RunWithOps(ctx, ops)
}

// buildRegistry returns the registry served on /metrics.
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
