// Package lead starts NUT's driver, upsd and upsmon, watches them and stops
// them in the order a power cut needs.
package lead

import (
	"cmp"
	"context"
	"crypto/x509"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

// Process is a program that Lead started.
type Process interface {
	// Done closes when the program has ended, and Code is its exit code then.
	Done() <-chan struct{}
	Code() int
	Signal(os.Signal)
}

// System is what Lead needs of the machine. Every call ends soon after its ctx.
type System interface {
	StartExporter() (Process, error)
	StartDriver(name string) (Process, error)
	StartUpsd() (Process, error)
	StartUpsmon() (Process, error)
	// ExporterServes reports whether the exporter we started last listens, and
	// DriverServes whether the driver's socket takes a connection.
	ExporterServes() bool
	DriverServes(name string) bool
	// StopUpsmon asks upsmon to end. Its own parent process, which we started,
	// takes no signal for it.
	StopUpsmon(ctx context.Context) error
	// UpsdAnswers reports whether upsd speaks NUT's protocol, and Fresh whether
	// it has current data of the UPS as well.
	UpsdAnswers(ctx context.Context) bool
	Fresh(ctx context.Context) bool
	// ShareUSB lets the group nut open the USB devices. A UPS that drops off
	// the bus comes back as a new device of root's.
	ShareUSB() error
	// PoweringOff reports whether upsmon has begun to power the host off.
	PoweringOff() bool
	// CanPowerOff asks the host whether it would power off for us.
	CanPowerOff(ctx context.Context) error
}

// State is what the metrics tell about this program.
type State struct {
	DriverRestarts int
	// Upsmon says whether upsmon runs, nil before its start.
	Upsmon *bool
	// PowerOffPath is the host's last answer, given at PowerOffAsked, nil before
	// the first one.
	PowerOffPath  *bool
	PowerOffAsked time.Time
	// CertificateOK is false from the day upsd's certificate ends soon, nil when it
	// serves none.
	CertificateOK *bool
	Stopping      bool
}

// Lead runs NUT once.
type Lead struct {
	System   System
	Settings *settings.Settings
	// Drivers are the UPS names of ups.conf, the watched one among them.
	Drivers []string
	// Tries and Pause are how often a driver may fail at the start, and the time
	// between two tries, as ups.conf says.
	Tries int
	Pause time.Duration
	// Limits are how long one try to start a driver may take, by UPS name. 0 is
	// driverStart.
	Limits map[string]time.Duration
	// Certificate is the one upsd reads as it starts and shows its clients, nil
	// for none.
	Certificate *x509.Certificate
	// USB says that a driver opens a USB device.
	USB bool
	// Report gets every change of the state, one at a time.
	Report func(State)
	Log    *slog.Logger

	mu      sync.Mutex
	state   State
	drivers map[string]Process
}

const (
	driverStart   = 90 * time.Second
	upsdStart     = 30 * time.Second
	exporterStart = 10 * time.Second
	firstData     = 5 * time.Second
	poll          = 100 * time.Millisecond

	// Docker kills the container after 10 seconds. upsmon, upsd and the drivers
	// get 3 each.
	stopLimit = 3 * time.Second
	// driverStop is for a driver that hangs while the rest goes on.
	driverStop = 10 * time.Second

	probeEvery = 15 * time.Second
	probeFails = 4
)

// parts are the programs beside the drivers.
type parts struct{ exporter, upsd, upsmon Process }

// Run starts NUT, watches it until ctx ends or one of its parts gives up, and
// stops it. The answer is the container's exit code.
func (l *Lead) Run(ctx context.Context) int {
	l.drivers = make(map[string]Process)
	var p parts
	var watchers sync.WaitGroup
	watching, stopWatching := context.WithCancel(ctx)
	defer func() {
		l.change(func(s *State) { s.Stopping = true })
		stopWatching()
		watchers.Wait()
		l.stop(p)
	}()

	var ok bool
	if p.exporter, ok = l.exporter(ctx); !ok {
		return failed(ctx)
	}
	for _, name := range l.Drivers {
		if !l.firstStart(ctx, name) {
			return failed(ctx)
		}
	}
	if l.System.UpsdAnswers(ctx) {
		l.Log.Error("another upsd answers at the address of ours. Set API_ADDRESS or API_PORT to one that is free")
		return 1
	}
	p.upsd, ok = l.begin(ctx, "upsd", l.System.StartUpsd, upsdStart, func() bool { return l.System.UpsdAnswers(ctx) })
	if !ok {
		return failed(ctx)
	}
	// upsmon calls a UPS that upsd has not heard of yet a strange one. A UPS that
	// has nothing to say must not keep the clients waiting.
	late := time.Now().Add(firstData)
	for !l.System.Fresh(ctx) && time.Now().Before(late) {
		if !pause(ctx, poll) {
			break
		}
	}
	l.Log.Info("starting upsmon") // an alert rule waits for these words
	var err error
	if p.upsmon, err = l.System.StartUpsmon(); err != nil {
		l.Log.Error("upsmon cannot start", "err", err.Error())
		return 1
	}
	l.change(func(s *State) { s.Upsmon = new(true) })
	l.Log.Info("NUT services started; supervising upsmon", "ups", l.Settings.UPSName)

	if l.Settings.CommsWatchdog && l.Settings.CommsCheck > 0 {
		watchers.Go(func() { l.watchComms(watching) })
	}
	watchers.Go(func() { l.watchCertificate(watching) })
	if l.Settings.PowerOffHost && l.Settings.DBusProbe > 0 {
		watchers.Go(func() { l.watchPowerOffPath(watching) })
	}
	return l.watch(ctx, &p)
}

// failed is the exit code of a start that ended early: 0 when it was told to
// stop.
func failed(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	return 1
}

// watch waits for the end: upsmon's, upsd's silence or ctx's.
func (l *Lead) watch(ctx context.Context, p *parts) int {
	tick := time.NewTicker(probeEvery)
	defer tick.Stop()
	silent := 0
	for {
		select {
		case <-ctx.Done():
			l.Log.Info("told to stop")
			return 0
		case <-p.upsmon.Done():
			l.change(func(s *State) { s.Upsmon = new(false) })
			code := p.upsmon.Code()
			if code == 0 {
				// Only an executed SHUTDOWNCMD ends upsmon's parent with 0.
				l.Log.Warn("upsmon parent exited after running SHUTDOWNCMD; a forced shutdown (FSD) was executed", "rc", code)
			} else {
				l.Log.Error("upsmon exited unexpectedly", "rc", code)
			}
			return code
		case <-done(p.exporter):
			l.Log.Error("metrics exporter exited; starting a fresh one", "rc", p.exporter.Code())
			p.exporter, _ = l.exporter(ctx)
		case <-tick.C:
			silent = l.probe(ctx, silent)
			if silent == probeFails {
				return 1
			}
		}
	}
}

// probe asks upsd and answers how often it has been silent in a row.
func (l *Lead) probe(ctx context.Context, silent int) int {
	switch {
	case l.System.UpsdAnswers(ctx):
		return 0
	case ctx.Err() != nil:
		return silent
	case silent+1 < probeFails:
		l.Log.Warn("upsd not responding to protocol probe", "consecutive_failures", silent+1, "threshold", probeFails)
	default:
		// upsmon outlives a hanging upsd and the watchdog restarts only the
		// driver, so nothing else would end this.
		l.Log.Error("upsd unresponsive; stopping services and exiting so the restart policy rebuilds the stack", "consecutive_failures", silent+1)
	}
	return silent + 1
}

// done is p's end, or never for a program that was not started.
func done(p Process) <-chan struct{} {
	if p == nil {
		return nil
	}
	return p.Done()
}

func (l *Lead) exporter(ctx context.Context) (p Process, ok bool) {
	if l.Settings.MetricsPort == 0 {
		return nil, true
	}
	p, ok = l.begin(ctx, "metrics exporter", l.System.StartExporter, exporterStart, l.System.ExporterServes)
	l.change(func(*State) {}) // it knows nothing yet
	return p, ok
}

// firstStart starts a driver as often as ups.conf allows.
func (l *Lead) firstStart(ctx context.Context, name string) bool {
	for try := 1; ; try++ {
		if l.startDriver(ctx, name) {
			return true
		}
		if try >= l.Tries || !pause(ctx, l.Pause) {
			return false
		}
	}
}

func (l *Lead) startDriver(ctx context.Context, name string) bool {
	if l.USB {
		if err := l.System.ShareUSB(); err != nil {
			l.Log.Warn("cannot give the USB devices to the group nut, so the driver may not open the UPS", "err", err.Error())
		}
	}
	p, ok := l.begin(ctx, "UPS driver", func() (Process, error) { return l.System.StartDriver(name) },
		cmp.Or(l.Limits[name], driverStart), func() bool { return l.System.DriverServes(name) })
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drivers[name] = p
	return ok
}

// begin starts a program and waits until ready says that it serves. A program
// that does not get there is ended.
func (l *Lead) begin(ctx context.Context, what string, start func() (Process, error), limit time.Duration, ready func() bool) (Process, bool) {
	l.Log.Info("starting " + what)
	p, err := start()
	if err != nil {
		l.Log.Error(what+" cannot start", "err", err.Error())
		return nil, false
	}
	late := time.NewTimer(limit)
	defer late.Stop()
	for !ready() {
		select {
		case <-p.Done():
			l.Log.Error(what+" start failed or timed out", "rc", p.Code())
			return nil, false
		case <-late.C:
			l.Log.Error(what+" start failed or timed out", "limit", limit.String())
			end(ctx, p, stopLimit)
			return nil, false
		case <-ctx.Done():
			return p, false
		case <-time.After(poll):
		}
	}
	return p, true
}

// stop ends upsmon first, so it does not take the end of upsd for a power cut,
// and the drivers last.
func (l *Lead) stop(p parts) {
	l.Log.Info("stopping NUT services")
	ctx := context.Background()
	if p.upsmon != nil && !ended(p.upsmon) {
		limited, cancel := context.WithTimeout(ctx, stopLimit)
		if err := l.System.StopUpsmon(limited); err != nil {
			l.Log.Warn("upsmon stop failed", "err", err.Error())
		}
		select {
		case <-p.upsmon.Done():
		case <-limited.Done():
			// While upsmon's child asks the host to power off, only Docker ends
			// the wait.
			if !l.poweringOff() {
				p.upsmon.Signal(syscall.SIGKILL)
			}
			<-p.upsmon.Done()
		}
		cancel()
	}
	end(ctx, p.upsd, stopLimit)
	l.mu.Lock()
	defer l.mu.Unlock()
	var all sync.WaitGroup
	all.Go(func() { end(ctx, p.exporter, stopLimit) })
	for _, d := range l.drivers {
		all.Go(func() { end(ctx, d, stopLimit) })
	}
	all.Wait()
	l.Log.Info("NUT service stop sequence completed")
}

func ended(p Process) bool {
	select {
	case <-p.Done():
		return true
	default:
		return false
	}
}

// end asks p to stop and kills it after limit, and reports whether that was
// necessary. When ctx ends it leaves p to stop.
func end(ctx context.Context, p Process, limit time.Duration) (killed bool) {
	if p == nil || ended(p) {
		return false
	}
	p.Signal(syscall.SIGTERM)
	select {
	case <-p.Done():
		return false
	case <-ctx.Done():
		return false
	case <-time.After(limit):
		p.Signal(syscall.SIGKILL)
		select {
		case <-p.Done():
		case <-time.After(time.Second): // one that waits for its device cannot end
		}
		return true
	}
}

// pause waits for d and reports false when ctx ended first.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (l *Lead) change(edit func(*State)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	edit(&l.state)
	l.Report(l.state)
}
