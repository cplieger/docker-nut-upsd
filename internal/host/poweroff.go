package host

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

const (
	powerOffTries = 3
	powerOffPause = 2 * time.Second
	// powerOffLook is longer than the 5 seconds logind lets others delay a
	// poweroff (InhibitDelayMaxSec).
	powerOffLook = 8 * time.Second
	// busLimit bounds one call. dbus-send's own limit is shorter, so its words
	// say what went wrong, and does not cover the connection.
	busLimit = 5 * time.Second
)

// logind calls the host's logind and answers what it said.
func logind(ctx context.Context, call string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, busLimit)
	defer cancel()
	return output(ctx, "dbus-send", append([]string{
		"--system", "--print-reply", "--reply-timeout=3000",
		"--dest=org.freedesktop.login1", "/org/freedesktop/login1", call,
	}, args...)...)
}

// canPowerOff asks logind the question it asks itself before PowerOff. "no" and
// "challenge" are answers and not errors, and mean that it would refuse.
func canPowerOff(ctx context.Context) error {
	answer, err := logind(ctx, "org.freedesktop.login1.Manager.CanPowerOff")
	if err != nil || !strings.Contains(answer, `string "yes"`) {
		return errors.New(answer)
	}
	return nil
}

// PowerOff is upsmon's SHUTDOWNCMD.
type PowerOff struct {
	// Flag is the file upsmon left. It goes when the host stays up, or the
	// watchdog would never touch the driver again.
	Flag string
	Log  *slog.Logger
	// Logind and Sleep are the host's in production.
	Logind func(ctx context.Context, call string, args ...string) (string, error)
	Sleep  func(time.Duration)
}

// NewPowerOff powers off the machine the container runs on.
func NewPowerOff(flag string, log *slog.Logger) *PowerOff {
	return &PowerOff{Flag: flag, Log: log, Logind: logind, Sleep: time.Sleep}
}

// Run asks the host to power off and looks whether it does. The answer is the
// exit code upsmon gets: 0 unless the host surely stays up.
func (p *PowerOff) Run(ctx context.Context) int {
	p.Log.Error("UPS forced shutdown triggered; powering off host")
	var said string
	for try := 1; try <= powerOffTries; try++ {
		var err error
		if said, err = p.Logind(ctx, "org.freedesktop.login1.Manager.PowerOff", "boolean:false"); err == nil {
			p.Log.Info("host poweroff dispatched via D-Bus", "attempt", try)
			return p.look(ctx, try)
		}
		if try < powerOffTries {
			p.Log.Warn("D-Bus poweroff failed, retrying", "attempt", try, "detail", said)
			p.Sleep(powerOffPause)
		}
	}
	// logind refuses a second request while a first one is under way, so the
	// host can be going down all the same.
	pending, answer := p.pending(ctx)
	if pending == yes {
		p.Log.Error("D-Bus poweroff failed after 3 attempts; logind reports a pending shutdown-class action, which may be a reboot or halt rather than this poweroff", "detail", said, "settle", answer)
		return 0
	}
	p.Log.Error("D-Bus poweroff failed after 3 attempts; host poweroff NOT confirmed", "detail", said)
	if pending == no {
		who, _ := p.Logind(ctx, "org.freedesktop.login1.Manager.ListInhibitors")
		p.Log.Error("D-Bus poweroff inhibitors at failure", "detail", who)
	}
	p.clearFlag()
	return 1
}

// look judges a request that logind took: it answers before it acts.
func (p *PowerOff) look(ctx context.Context, try int) int {
	switch pending, answer := p.pending(ctx); pending {
	case yes:
		p.Log.Info("logind still reports a pending poweroff after the settle wait", "attempt", try)
	case no:
		p.Log.Error("D-Bus poweroff failed after logind accepted the request; host poweroff NOT confirmed", "attempt", try, "detail", answer)
		p.clearFlag()
		return 1
	default:
		// The bus is also gone while the host goes down.
		p.Log.Warn("D-Bus poweroff settle state unreadable; host poweroff neither confirmed nor refuted", "attempt", try, "detail", answer)
	}
	return 0
}

type reply int

const (
	unknown reply = iota
	yes
	no
)

// pending waits and asks whether the host prepares to go down.
func (p *PowerOff) pending(ctx context.Context) (r reply, answer string) {
	p.Sleep(powerOffLook)
	answer, _ = p.Logind(ctx, "org.freedesktop.DBus.Properties.Get",
		"string:org.freedesktop.login1.Manager", "string:PreparingForShutdown")
	switch {
	case strings.Contains(answer, "boolean true"):
		return yes, answer
	case strings.Contains(answer, "boolean false"):
		return no, answer
	}
	return unknown, answer
}

func (p *PowerOff) clearFlag() {
	if err := os.Remove(p.Flag); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.Log.Error("failed to clear killpower flag after failed poweroff; USB comms recovery may stay disarmed", "err", err.Error())
		return
	}
	p.Log.Warn("cleared killpower flag after failed poweroff so USB comms recovery stays armed")
}
