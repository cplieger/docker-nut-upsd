package main

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

// announce says which parts of the image are on and which are off, so the log
// of a start answers why something does not happen later. NUT reads the
// operator's own files in place of ours, so there our settings decide nothing.
func announce(s *settings.Settings, own map[string][]byte, log *slog.Logger) {
	_, ownUPS := own["ups.conf"]
	_, ownUpsd := own["upsd.conf"]
	_, ownMonitor := own["upsmon.conf"]
	if !ownUPS {
		announceThresholds(s.LowPercent, s.LowRuntime, log)
	}
	switch {
	case ownUpsd && s.APITLS:
		log.Info("mounted upsd.conf.user owns the TLS directives, and upsd serves the image's certificate only when it names it in CERTFILE")
	case ownUpsd:
		log.Info("API_TLS=false: no certificate provisioned; mounted upsd.conf.user owns the TLS directives")
	case !s.APITLS:
		log.Info("TLS disabled (API_TLS=false); upsd serves cleartext only")
	}
	switch {
	case ownMonitor:
		log.Info("mounted upsmon.conf.user owns SHUTDOWNCMD and POWERDOWNFLAG; the host powers off only by the command it names, and the comms watchdog stands down during a forced shutdown only when it names this path", "path", powerdownFlag)
	case s.PowerOffHost:
		log.Info("host shutdown enabled via D-Bus on battery critical")
	default:
		log.Info("host shutdown disabled; an FSD logs and then ends this container through upsmon exit, leaving the restart policy to decide")
	}
	if s.MetricsPort == 0 {
		log.Info("metrics exporter disabled", "metrics_port", 0)
	}
	if s.CommsWatchdog && s.CommsCheck > 0 {
		log.Info("starting comms watchdog", "interval", seconds(s.CommsCheck), "recovery_timeout", seconds(s.CommsTimeout))
	} else {
		log.Info("comms watchdog disabled", "watchdog", s.CommsWatchdog, "interval", seconds(s.CommsCheck))
	}
	switch {
	case !s.PowerOffHost:
	case s.DBusProbe > 0:
		log.Info("starting D-Bus poweroff-path probe", "interval", seconds(s.DBusProbe))
	default:
		log.Info("D-Bus poweroff-path probe disabled")
	}
}

func announceThresholds(percent, runtime *int, log *slog.Logger) {
	off := func(limit *int) bool { return limit != nil && *limit == 0 }
	set := func(limit *int) bool { return limit != nil && *limit != 0 }
	log = log.With("low_pct", threshold(percent), "low_rt", threshold(runtime))
	const alone = "it is the only threshold supplied, so no override is generated and low battery uses the UPS hardware default"
	switch {
	case off(percent) && set(runtime):
		log.Warn("battery percentage threshold disabled; low battery uses the runtime threshold")
	case set(percent) && off(runtime):
		log.Warn("battery runtime threshold disabled; low battery uses the percentage threshold")
	case off(percent) && runtime == nil:
		log.Warn("battery percentage threshold disabled; " + alone)
	case percent == nil && off(runtime):
		log.Warn("battery runtime threshold disabled; " + alone)
	case set(percent) || set(runtime):
		log.Info("battery thresholds overridden (ignorelb active)")
	default:
		log.Info("no battery threshold overrides; using UPS hardware defaults")
	}
}

func threshold(limit *int) string {
	switch {
	case limit == nil:
		return "unset"
	case *limit == 0:
		return "DISABLED"
	}
	return strconv.Itoa(*limit)
}

func seconds(d time.Duration) string { return strconv.Itoa(int(d.Seconds())) + "s" }
