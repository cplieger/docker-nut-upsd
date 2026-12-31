package lead

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

// program is a stand-in for a started program.
type program struct {
	m      *machine
	name   string
	done   chan struct{}
	once   sync.Once
	code   int
	stuck  bool // it does not listen to SIGTERM
	killed bool
}

func (p *program) Done() <-chan struct{} { return p.done }
func (p *program) Code() int             { return p.code }

func (p *program) exit(code int) {
	p.once.Do(func() { p.code = code; p.m.note("end " + p.name); close(p.done) })
}

func (p *program) Signal(s os.Signal) {
	if s == syscall.SIGKILL {
		p.killed = true
		p.exit(137)
		return
	}
	p.m.note("ask " + p.name)
	if !p.stuck {
		p.exit(143)
	}
}

// machine is a stand-in for the machine NUT runs on.
type machine struct {
	mu        sync.Mutex
	steps     []string
	programs  map[string]*program
	starts    map[string]int
	prepare   func(*program) // changes a program as it starts
	serves    map[string]bool
	stale     bool
	silent    bool
	powering  bool
	powerOff  error
	usb       error
	served    []*x509.Certificate
	unseen    error // why the certificates cannot be seen
	noMonitor bool  // upsmon does not hear its stop
}

func (m *machine) note(step string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = append(m.steps, step)
}

func (m *machine) start(name string) (Process, error) {
	p := &program{m: m, name: name, done: make(chan struct{})}
	m.note("start " + name)
	m.mu.Lock()
	m.programs[name] = p
	m.starts[name]++
	m.mu.Unlock()
	if m.prepare != nil {
		m.prepare(p)
	}
	return p, nil
}

func (m *machine) StartExporter() (Process, error)       { return m.start("exporter") }
func (m *machine) StartDriver(n string) (Process, error) { return m.start("driver " + n) }
func (m *machine) StartUpsd() (Process, error)           { return m.start("upsd") }
func (m *machine) StartUpsmon() (Process, error)         { return m.start("upsmon") }
func (m *machine) ExporterServes() bool                  { return m.up("exporter") }
func (m *machine) DriverServes(n string) bool            { return m.up("driver " + n) }
func (m *machine) ShareUSB() error                       { m.note("share usb"); return m.usb }

func (m *machine) UpsdAnswers(context.Context) bool  { return m.up("upsd") && !get(m, &m.silent) }
func (m *machine) Fresh(context.Context) bool        { return m.up("upsd") && !get(m, &m.stale) }
func (m *machine) PoweringOff() bool                 { return get(m, &m.powering) }
func (m *machine) CanPowerOff(context.Context) error { return get(m, &m.powerOff) }

func (m *machine) Certificates(context.Context) ([]*x509.Certificate, error) {
	return get(m, &m.served), get(m, &m.unseen)
}

func get[T any](m *machine, v *T) T {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *v
}

func set[T any](m *machine, v *T, to T) {
	m.mu.Lock()
	defer m.mu.Unlock()
	*v = to
}

func (m *machine) StopUpsmon(context.Context) error {
	m.note("ask upsmon")
	if !m.noMonitor {
		m.program("upsmon").exit(1)
	}
	return nil
}

func (m *machine) program(name string) *program {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.programs[name]
}

func (m *machine) count(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts[name]
}

func (m *machine) up(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if serves, ok := m.serves[name]; ok && !serves {
		return false
	}
	return m.programs[name] != nil && !ended(m.programs[name])
}

type run struct {
	*machine
	lead   *Lead
	stop   context.CancelFunc
	code   chan int
	log    *bytes.Buffer
	states []State
}

// begin runs Lead over m in the current bubble.
func begin(t *testing.T, m *machine, env map[string]string) *run {
	t.Helper()
	m.programs, m.starts = map[string]*program{}, map[string]int{}
	s, err := settings.Load(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	r := &run{machine: m, stop: stop, code: make(chan int, 1), log: &bytes.Buffer{}}
	r.lead = &Lead{
		System: m, Settings: s, Drivers: []string{s.UPSName}, Tries: 1, Pause: 5 * time.Second, USB: true,
		Report: func(s State) { r.states = append(r.states, s) }, Log: slog.New(slog.NewTextHandler(r.log, nil)),
	}
	go func() { r.code <- r.lead.Run(ctx) }()
	synctest.Wait()
	return r
}

func (r *run) ends(t *testing.T, want int) {
	t.Helper()
	select {
	case got := <-r.code:
		if got != want {
			t.Errorf("exit code %d, want %d; log:\n%s", got, want, r.log)
		}
	case <-time.After(time.Minute):
		t.Fatalf("still running; log:\n%s", r.log)
	}
}

func after(d time.Duration) { time.Sleep(d); synctest.Wait() }

func TestStartAndStopInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := begin(t, &machine{}, nil)
		after(time.Minute)
		if last := r.states[len(r.states)-1]; !*last.Upsmon || last.Stopping {
			t.Errorf("state while it runs: %+v", last)
		}
		r.stop()
		r.ends(t, 0)
		if last := r.states[len(r.states)-1]; !last.Stopping {
			t.Errorf("state at the end: %+v", last)
		}
		want := []string{
			"start exporter", "share usb", "start driver ups", "start upsd", "start upsmon",
			"ask upsmon", "end upsmon", "ask upsd", "end upsd",
		}
		if got := r.steps[:len(want)]; !slices.Equal(got, want) {
			t.Errorf("steps %q, want %q", got, want)
		}
		if rest := strings.Join(r.steps[len(want):], ","); !strings.Contains(rest, "end driver ups") || !strings.Contains(rest, "end exporter") {
			t.Errorf("after upsd: %q, want the driver's and the exporter's end", rest)
		}
	})
}

func TestStopEndsWithinDockersLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{noMonitor: true, prepare: func(p *program) { p.stuck = true }}
		r := begin(t, m, nil)
		start := time.Now()
		r.stop()
		r.ends(t, 0)
		if took := time.Since(start); took > 9*time.Second {
			t.Errorf("the stop of programs that hang took %v, want 9 seconds at most", took)
		}
		for name, p := range m.programs {
			if !p.killed {
				t.Errorf("%s was left running", name)
			}
		}
	})
}

func TestStopLetsThePowerOffFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := begin(t, &machine{noMonitor: true}, map[string]string{"SHUTDOWN_ON_BATTERY_CRITICAL": "true"})
		r.stop()
		after(2 * time.Second)
		set(r.machine, &r.powering, true) // upsmon was in its last seconds before the power-off
		after(7 * time.Second)
		if p := r.program("upsmon"); ended(p) {
			t.Fatal("upsmon was ended while it powers the host off")
		}
		r.program("upsmon").exit(0)
		r.ends(t, 0)
	})
}

func TestAnotherUpsdStopsTheStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{}
		m.prepare = func(p *program) {
			if p.name == "driver ups" {
				m.start("upsd") // somebody else's
			}
		}
		r := begin(t, m, nil)
		r.ends(t, 1)
		if !strings.Contains(r.log.String(), "another upsd answers") || m.count("upsd") != 1 {
			t.Errorf("ours was started beside another upsd; log:\n%s", r.log)
		}
	})
}

func TestStopDuringTheStart(t *testing.T) {
	for _, waits := range []string{"exporter", "driver ups", "upsd"} {
		synctest.Test(t, func(t *testing.T) {
			r := begin(t, &machine{serves: map[string]bool{waits: false}}, nil)
			after(2 * time.Second)
			start := time.Now()
			r.stop()
			r.ends(t, 0)
			if took := time.Since(start); took > time.Second {
				t.Errorf("a stop while %s starts took %v", waits, took)
			}
			for name, p := range r.programs {
				if !ended(p) {
					t.Errorf("%s was left running", name)
				}
			}
		})
	}
}

func TestStartFails(t *testing.T) {
	for _, tt := range []struct {
		what  string
		dies  bool
		limit time.Duration
	}{
		{"exporter", true, time.Second},
		{"exporter", false, 11 * time.Second},
		{"driver ups", true, time.Second},
		{"driver ups", false, 95 * time.Second},
		{"upsd", true, time.Second},
		{"upsd", false, 35 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := &machine{serves: map[string]bool{tt.what: false}}
			if tt.dies {
				m.prepare = func(p *program) {
					if p.name == tt.what {
						p.exit(1)
					}
				}
			}
			start := time.Now()
			r := begin(t, m, nil)
			r.code <- r.wait(t)
			r.ends(t, 1)
			if took := time.Since(start); took > tt.limit {
				t.Errorf("%s (dies %v) was given up after %v, want within %v", tt.what, tt.dies, took, tt.limit)
			}
			if m.starts["upsmon"] > 0 {
				t.Errorf("upsmon runs although %s does not", tt.what)
			}
		})
	}
}

func (r *run) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-r.code:
		return code
	case <-time.After(5 * time.Minute):
		t.Fatalf("still running; log:\n%s", r.log)
		return 0
	}
}

func TestDriverIsTriedAsOftenAsNUTSays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{}
		m.prepare = func(p *program) {
			if p.name == "driver ups" && m.count(p.name) < 3 {
				p.exit(1)
			}
		}
		m.programs, m.starts = map[string]*program{}, map[string]int{}
		l := &Lead{System: m, Settings: &settings.Settings{UPSName: "ups"}, Tries: 3, Pause: 5 * time.Second, Log: slog.New(slog.DiscardHandler), drivers: map[string]Process{}}
		start := time.Now()
		if !l.firstStart(t.Context(), "ups") || m.starts["driver ups"] != 3 {
			t.Errorf("%d tries, want 3 and a driver", m.starts["driver ups"])
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("three tries took %v, want two pauses of 5 seconds", took)
		}
	})
}

func TestADriverGetsTheTimeItsFileSays(t *testing.T) {
	for limit, want := range map[time.Duration]time.Duration{0: driverStart, 20 * time.Second: 20 * time.Second, 4 * time.Minute: 4 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			m := &machine{serves: map[string]bool{"driver ups": false}, programs: map[string]*program{}, starts: map[string]int{}}
			l := &Lead{
				System: m, Settings: &settings.Settings{UPSName: "ups"}, Tries: 1, Log: slog.New(slog.DiscardHandler),
				Limits: map[string]time.Duration{"ups": limit}, drivers: map[string]Process{},
			}
			start := time.Now()
			if l.firstStart(t.Context(), "ups") {
				t.Fatal("a driver that never serves has started")
			}
			if took := time.Since(start); took < want || took > want+stopLimit {
				t.Errorf("given up after %v, want %v", took, want)
			}
		})
	}
}

func TestUpsmonsEndIsTheContainers(t *testing.T) {
	for code, want := range map[int]string{0: "SHUTDOWNCMD", 1: "unexpectedly"} {
		synctest.Test(t, func(t *testing.T) {
			r := begin(t, &machine{}, nil)
			r.program("upsmon").exit(code)
			r.ends(t, code)
			if !strings.Contains(r.log.String(), want) {
				t.Errorf("code %d: log %q, want %q", code, r.log, want)
			}
			if slices.Contains(r.steps, "ask upsmon") {
				t.Error("an upsmon that has ended was asked to stop")
			}
		})
	}
}

func TestSilentUpsdEndsTheContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{}
		r := begin(t, m, nil)
		set(m, &m.silent, true)
		after(50 * time.Second) // three misses
		set(m, &m.silent, false)
		after(15 * time.Second)
		set(m, &m.silent, true)
		after(54 * time.Second)
		select {
		case <-r.code:
			t.Fatal("ended before four misses in a row")
		default:
		}
		after(2 * time.Second)
		if len(r.code) == 0 {
			t.Error("still running after four misses in a row")
		}
		r.ends(t, 1)
	})
}

func TestExporterIsStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{}
		r := begin(t, m, nil)
		m.program("exporter").exit(2)
		after(time.Second)
		if m.count("exporter") != 2 {
			t.Errorf("%d starts, want 2", m.starts["exporter"])
		}
		if last := r.states[len(r.states)-1]; !*last.Upsmon {
			t.Errorf("the new exporter was told %+v, want the state of now", last)
		}
		r.stop()
		r.ends(t, 0)
	})
}

func TestNoExporterForPort0(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := begin(t, &machine{}, map[string]string{"METRICS_PORT": "0"})
		r.stop()
		r.ends(t, 0)
		if r.starts["exporter"] != 0 {
			t.Error("an exporter runs")
		}
	})
}

func TestWatchdogRestartsAStaleDriver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{}
		r := begin(t, m, nil)
		set(m, &m.stale, true)
		start := time.Now()
		// A look every 15 seconds. The first miss starts the clock, and 90 seconds
		// later the driver starts again; after three such rounds it is 450.
		for i, want := range []int{105, 210, 315, 780} {
			for m.count("driver ups") < i+2 {
				after(time.Second)
			}
			if at := int(time.Since(start).Seconds()); at < want || at > want+2 {
				t.Errorf("restart %d came after %d seconds, want %d", i+1, at, want)
			}
		}
		set(m, &m.stale, false)
		after(15 * time.Second)
		if log := r.log.String(); !strings.Contains(log, "UPS comms recovered") || !strings.Contains(log, "restarts=4") {
			t.Errorf("log:\n%s\nwant the recovery with 4 restarts", log)
		}
		if last := r.states[len(r.states)-1]; last.DriverRestarts != 4 {
			t.Errorf("state %+v, want 4 restarts", last)
		}
		r.log.Reset()
		set(m, &m.stale, true)
		after(106 * time.Second)
		if log := r.log.String(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "attempt=1") {
			t.Errorf("log:\n%s\nwant the next outage to begin with a first fast try", log)
		}
		r.stop()
		r.ends(t, 0)
	})
}

func TestWatchdogStandsDownWhileTheHostPowersOff(t *testing.T) {
	for _, on := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			env := map[string]string{"SHUTDOWN_ON_BATTERY_CRITICAL": map[bool]string{true: "true", false: "false"}[on]}
			m := &machine{powering: true}
			r := begin(t, m, env)
			set(m, &m.stale, true)
			after(10 * time.Minute)
			if restarted := m.count("driver ups") > 1; restarted == on {
				t.Errorf("poweroff on %v: %d driver starts", on, m.starts["driver ups"])
			}
			r.stop()
			r.ends(t, 0)
		})
	}
}

// A power cut can begin while a driver that hangs is being ended.
func TestWatchdogLeavesADriverEndedDuringAPowerOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{prepare: func(p *program) { p.stuck = p.name == "driver ups" }}
		r := begin(t, m, map[string]string{"SHUTDOWN_ON_BATTERY_CRITICAL": "true"})
		set(m, &m.stale, true)
		after(107 * time.Second) // the driver was asked to end and does not
		set(m, &m.powering, true)
		after(time.Minute)
		if got := m.count("driver ups"); got != 1 {
			t.Errorf("%d driver starts during a poweroff, want the first alone", got)
		}
		r.stop()
		r.ends(t, 0)
	})
}

func TestWatchdogsLastFastTryIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{usb: errors.New("no such device")}
		r := begin(t, m, nil)
		set(m, &m.stale, true)
		after(330 * time.Second)
		log := r.log.String()
		if strings.Count(log, "level=ERROR") != 1 || !strings.Contains(log, "level=ERROR msg=\"comms watchdog still restarting driver after repeated attempts\" ups=ups attempt=3") {
			t.Errorf("log:\n%s\nwant one error, for the third try", log)
		}
		if m.count("driver ups") != 4 || !strings.Contains(log, "no such device") {
			t.Errorf("%d driver starts, want 4 although the USB bus cannot be shared; log:\n%s", m.count("driver ups"), log)
		}
		r.stop()
		r.ends(t, 0)
	})
}

func TestPowerOffPathIsAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &machine{powerOff: errors.New("no bus")}
		r := begin(t, m, map[string]string{"SHUTDOWN_ON_BATTERY_CRITICAL": "true"})
		after(301 * time.Second)
		if last := r.states[len(r.states)-1]; last.PowerOffPath == nil || *last.PowerOffPath {
			t.Errorf("state %+v, want a broken path", last)
		}
		set(m, &m.powerOff, nil)
		after(300 * time.Second)
		if last := r.states[len(r.states)-1]; !*last.PowerOffPath {
			t.Errorf("state %+v, want a working path", last)
		}
		if log := r.log.String(); strings.Count(log, "level=ERROR") != 2 || !strings.Contains(log, "broken_for=300") || !strings.Contains(log, "recovered\" broken_for=600") {
			t.Errorf("log:\n%s\nwant two errors and the length of the outage", log)
		}
		r.stop()
		r.ends(t, 0)
	})
}

func TestACertificateThatEndsSoonIsToldDaily(t *testing.T) {
	const day = 24 * time.Hour
	tests := []struct {
		name  string
		life  time.Duration
		first int // the first day it is told
	}{
		{"the image's own", 825 * day, 796},
		{"of a public authority", 90 * day, 68},
		{"for a week", 7 * day, 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				m := &machine{served: []*x509.Certificate{
					{Subject: pkix.Name{CommonName: "nut-upsd"}, NotBefore: start, NotAfter: start.Add(tt.life)},
					{Subject: pkix.Name{CommonName: "authority"}, NotBefore: start, NotAfter: start.Add(3650 * day)},
				}}
				got := watchedCertificate(t, m, time.Duration(tt.first+2)*day)
				if len(got) != 3 {
					t.Fatalf("told %d times in three days, want 3:\n%s", len(got), strings.Join(got, "\n"))
				}
				if want := "time=" + start.Add(time.Duration(tt.first)*day).Format("2006-01-02"); !strings.HasPrefix(got[0], want) {
					t.Errorf("first told in %q, want %s", got[0], want)
				}
				want := `subject="CN=nut-upsd" ends=` + start.Add(tt.life).UTC().Format(time.RFC3339)
				if !strings.Contains(got[0], "level=ERROR") || !strings.Contains(got[0], "serves ends soon") || !strings.HasSuffix(got[0], want) {
					t.Errorf("told %q, want an error that ends with %s", got[0], want)
				}
			})
		})
	}
}

func TestACertificateNobodyCanSeeIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		got := watchedCertificate(t, &machine{unseen: errors.New("bad record")}, 0)
		if len(got) != 1 || !strings.HasSuffix(got[0], `level=WARN msg="cannot see which TLS certificate upsd serves" err="bad record"`) {
			t.Errorf("told %q", got)
		}
	})
}

// watchedCertificate is what the watch of m's certificate has logged after the
// time life and an hour.
func watchedCertificate(t *testing.T, m *machine, life time.Duration) []string {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), life+time.Hour)
	defer stop()
	var log bytes.Buffer
	(&Lead{System: m, Log: slog.New(slog.NewTextHandler(&log, nil))}).watchCertificate(ctx)
	return strings.Split(strings.TrimSpace(log.String()), "\n")
}
