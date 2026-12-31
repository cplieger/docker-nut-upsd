package lead

import (
	"context"
	"time"
)

// watchComms starts the driver again when upsd has had no current data for a
// while. A UPS can drop off the USB bus and come back as another device, which
// the driver does not find by itself (networkupstools/nut#1786).
//
// The first tries come fast. After them the pauses grow, so a UPS that is gone
// for good does not keep the USB bus busy.
func (l *Lead) watchComms(ctx context.Context) {
	s := l.Settings
	var stale, outage time.Time // since the last restart, and since the first miss
	restarts := 0
	for pause(ctx, s.CommsCheck) {
		if l.System.Fresh(ctx) {
			if restarts > 0 {
				l.Log.Info("comms watchdog UPS comms recovered", "ups", s.UPSName, "stale_secs", int(time.Since(outage).Seconds()), "restarts", restarts)
			}
			stale, outage, restarts = time.Time{}, time.Time{}, 0
			continue
		}
		now := time.Now()
		if stale.IsZero() {
			stale = now
		}
		if outage.IsZero() {
			outage = now
		}
		if now.Sub(stale) < l.patience(restarts) || ctx.Err() != nil {
			continue
		}
		stale = time.Time{}
		if l.restartDriver(ctx, restarts+1) {
			restarts++
			l.change(func(s *State) { s.DriverRestarts++ })
		}
	}
}

// patience is how long the data may be stale before the next restart.
func (l *Lead) patience(restarts int) time.Duration {
	if restarts < l.Settings.FastRetries {
		return l.Settings.CommsTimeout
	}
	return l.Settings.CommsTimeout * time.Duration(l.Settings.Backoff)
}

// restartDriver ends the driver and starts it again. It does nothing while the
// host powers off.
func (l *Lead) restartDriver(ctx context.Context, attempt int) bool {
	s := l.Settings
	if l.standDown() {
		return false
	}
	if attempt >= s.FastRetries {
		l.Log.Error("comms watchdog still restarting driver after repeated attempts", "ups", s.UPSName, "attempt", attempt)
	} else {
		l.Log.Warn("comms watchdog restarting UPS driver after stale comms", "ups", s.UPSName, "attempt", attempt)
	}
	l.mu.Lock()
	p := l.drivers[s.UPSName]
	l.mu.Unlock()
	if end(ctx, p, driverStop) {
		l.Log.Warn("comms watchdog force-killed the UPS driver", "ups", s.UPSName)
	}
	// The end of a driver that hangs takes time enough for a power cut.
	if ctx.Err() != nil || l.standDown() {
		return false
	}
	if l.startDriver(ctx, s.UPSName) {
		l.Log.Info("comms watchdog driver restart issued", "ups", s.UPSName)
	} else if ctx.Err() == nil {
		l.Log.Error("comms watchdog driver restart failed", "ups", s.UPSName)
	}
	return true
}

// poweringOff reports whether upsmon powers the host off. It leaves its flag
// after every forced shutdown, also after one that powers nothing off.
func (l *Lead) poweringOff() bool { return l.Settings.PowerOffHost && l.System.PoweringOff() }

func (l *Lead) standDown() bool {
	if !l.poweringOff() {
		return false
	}
	l.Log.Warn("comms watchdog standing down; forced shutdown (killpower) in progress", "ups", l.Settings.UPSName)
	return true
}

// watchPowerOffPath asks the host regularly whether it would power off, so a
// broken way is known before the battery is empty.
func (l *Lead) watchPowerOffPath(ctx context.Context) {
	var broken time.Time
	for {
		err := l.System.CanPowerOff(ctx)
		if ctx.Err() != nil {
			return
		}
		works := err == nil
		l.change(func(s *State) { s.PowerOffPath, s.PowerOffAsked = &works, time.Now() })
		switch {
		case works && !broken.IsZero():
			l.Log.Info("D-Bus poweroff path recovered", "broken_for", int(time.Since(broken).Seconds()))
			broken = time.Time{}
		case !works:
			if broken.IsZero() {
				broken = time.Now()
			}
			l.Log.Error("D-Bus poweroff path unreachable; host poweroff on battery critical would fail",
				"broken_for", int(time.Since(broken).Seconds()), "detail", err.Error())
		}
		if !pause(ctx, l.Settings.DBusProbe) {
			return
		}
	}
}

const (
	certificateEvery  = 24 * time.Hour
	certificateNotice = 30 * 24 * time.Hour
)

// watchCertificate says once a day that a certificate upsd shows its clients
// ends soon, or has ended. upsd reads it only as it starts, so it takes a
// restart. One that lives for a few weeks is renewed late in its life, so it
// counts only in its last quarter.
func (l *Lead) watchCertificate(ctx context.Context) {
	for {
		chain, err := l.System.Certificates(ctx)
		if err != nil && ctx.Err() == nil {
			l.Log.Warn("cannot see which TLS certificate upsd serves", "err", err.Error())
		}
		for _, c := range chain {
			if time.Until(c.NotAfter) < min(certificateNotice, c.NotAfter.Sub(c.NotBefore)/4) {
				l.Log.Error("the TLS certificate upsd serves ends soon or has ended, and clients that check it then lose the UPS. Renew the file if you mounted one, and restart the container",
					"subject", c.Subject.String(), "ends", c.NotAfter.UTC().Format(time.RFC3339))
				break
			}
		}
		if !pause(ctx, certificateEvery) {
			return
		}
	}
}
