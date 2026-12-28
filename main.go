// Command nut-upsd leads NUT in this image: as process 1 it writes NUT's
// configuration, starts the driver, upsd and upsmon, watches them and stops
// them. upsmon calls it under three other names, and it runs itself a second
// time to serve the metrics.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/cplieger/docker-nut-upsd/internal/host"
	"github.com/cplieger/docker-nut-upsd/internal/settings"
	"github.com/cplieger/docker-nut-upsd/internal/upsd"
)

// version is the image release and nutVersion the NUT release it compiles,
// both stamped by the Dockerfile's go build line.
var (
	version    = "dev"
	nutVersion = "unknown"
)

const (
	configDir = "/etc/nut"
	stateDir  = "/var/run/nut"
	// secretDir is root's alone, so nothing that runs as nut can plant a file
	// there.
	secretDir = "/var/run/nut-secrets"
	// powerdownFlag is what upsmon leaves when it shuts the host down.
	powerdownFlag = secretDir + "/killpower"

	// The names upsmon calls us by. An operator's own upsmon.conf names them too.
	notifyName   = "nut-notify.sh"
	powerOffName = "nut-shutdown.sh"
	logOnlyName  = "nut-shutdown-noop.sh"
	programs     = "/usr/local/bin/"
)

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:]))
}

// run does what name and the first argument say, and answers the exit code.
func run(name string, args []string) int {
	log := newLogger(os.Stderr)
	routeStdLog(log)
	switch name {
	case notifyName:
		return notify(os.Stderr, os.Getenv, args)
	case powerOffName:
		return host.NewPowerOff(powerdownFlag, log).Run(context.Background())
	case logOnlyName:
		log.Error("UPS forced shutdown (FSD) triggered; host will NOT be powered off",
			"shutdown_on_battery_critical", os.Getenv("SHUTDOWN_ON_BATTERY_CRITICAL"))
		return 0
	}
	// Docker sends SIGTERM. The others come from a terminal.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP)
	defer stop()
	if len(args) == 0 {
		return start(ctx, log)
	}
	switch args[0] {
	case "health":
		return healthy(ctx, os.Stdout)
	case "exporter":
		return exporterMain(ctx, args[1:], log)
	}
	log.Error("unknown command", "known", "health, or none to start")
	return 2
}

// healthy is the image's healthcheck: 0 when upsd has current data of the UPS.
func healthy(ctx context.Context, out io.Writer) int {
	name, addr, err := settings.Where(os.LookupEnv)
	if err == nil {
		err = upsd.Client{Addr: addr, UPS: name}.Status(ctx)
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, err)
		return 1
	}
	return 0
}

// newLogger writes logfmt records that open with level=, so a rule anchored at
// ^level=error reads them.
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

// routeStdLog makes logger the default and logs the log package's lines at
// error level. ListenOps leaves the ops server's ErrorLog nil, so net/http
// writes its own lines, a retried accept failure among them, through the log
// package (net/http Server.logf).
func routeStdLog(logger *slog.Logger) {
	slog.SetLogLoggerLevel(slog.LevelError)
	slog.SetDefault(logger)
}
