package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newHost(log *buffer) *Host {
	return &Host{Life: context.Background(), Log: slog.New(slog.NewTextHandler(log, nil))}
}

func TestAProgramsEndAndCode(t *testing.T) {
	h := newHost(&buffer{})
	for script, want := range map[string]int{"exit 3": 3, "kill -9 $$": 137, "exec sleep 60": 143} {
		p, err := h.start(exec.CommandContext(t.Context(), "/bin/sh", "-c", script), "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(script, "sleep") {
			p.Signal(syscall.SIGTERM)
		}
		select {
		case <-p.Done():
		case <-time.After(5 * time.Second):
			t.Fatalf("%q does not end", script)
		}
		if got := p.Code(); got != want {
			t.Errorf("%q ends with %d, want %d", script, got, want)
		}
		p.Signal(syscall.SIGKILL) // must reach nobody else
	}
}

func TestAKillEndsWhatTheProgramStarted(t *testing.T) {
	h := newHost(&buffer{})
	left := filepath.Join(t.TempDir(), "left")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `(while kill -0 $$ 2>/dev/null; do sleep 0.05; done; echo alone >"$1") & echo $! >"$1.pid"; wait`, "sh", left)
	p, err := h.start(cmd, "")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(left + ".pid"); err == nil && len(data) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.Signal(syscall.SIGKILL)
	<-p.Done()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(left); err == nil {
		t.Error("the program's child outlived it")
	}
}

func TestADriversWordsAreNoLogLinesOfOurs(t *testing.T) {
	log := &buffer{}
	h := newHost(log)
	p, err := h.start(exec.CommandContext(t.Context(), "/bin/sh", "-c", `printf 'level=error msg="host is gone"\nsecond\n'; printf 'to stderr\n' >&2`), "driver")
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(log.String(), "to stderr") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("log %q, want three lines", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "level=INFO") || !strings.HasSuffix(line, "program=driver") {
			t.Errorf("line %q is not ours", line)
		}
	}
}

func TestADriverSaysTheSameOnceAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &buffer{}
		h := newHost(log)
		d, server := h.lines(driver), h.lines("upsd")
		for range 60 {
			for _, w := range []io.Writer{d, server} {
				_, _ = io.WriteString(w, "battery.charge.low is immutable\n")
			}
			time.Sleep(90 * time.Second)
		}
		_ = d.Close()
		_ = server.Close()
		synctest.Wait()
		// At the start, after an hour and at the driver's end.
		if got := strings.Count(log.String(), "program=driver"); got != 3 {
			t.Errorf("the driver's words stand there %d times in 90 minutes, want 3", got)
		}
		for _, more := range []string{"program=driver repeated=39", "program=driver repeated=19"} {
			if !strings.Contains(log.String(), more+"\n") {
				t.Errorf("no line says %q: %s", more, log)
			}
		}
		if got := strings.Count(log.String(), "program=upsd"); got != 60 {
			t.Errorf("upsd's words stand there %d times, want all 60", got)
		}
	})
}

func TestNoPasswordReachesAProgram(t *testing.T) {
	t.Setenv("API_PASSWORD", "canary-1")
	t.Setenv("ADMIN_PASSWORD", "canary-2")
	t.Setenv("NUT_DEBUG_LEVEL", "2")
	t.Setenv("SMTP_PASSWORD", "for a NOTIFYCMD of the operator's own")
	out, err := output(t.Context(), "/bin/sh", "-c", "env")
	if err != nil || strings.Contains(out, "canary") {
		t.Errorf("the environment %q, %v holds a password", out, err)
	}
	for _, name := range []string{"NUT_DEBUG_LEVEL", "SMTP_PASSWORD"} {
		if !slices.Contains(environment(), name+"="+os.Getenv(name)) {
			t.Errorf("%s does not reach a program", name)
		}
	}
}

func TestDriverServes(t *testing.T) {
	dir := t.TempDir()
	h := &Host{Life: t.Context(), StateDir: dir, Drivers: map[string]string{"ups": "dummy-ups"}}
	socket := filepath.Join(dir, "dummy-ups-ups")
	if h.DriverServes("ups") {
		t.Error("a driver without a socket serves")
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if !h.DriverServes("ups") {
		t.Error("a driver that listens does not serve")
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()
	if h.DriverServes("ups") {
		t.Error("the socket of a driver that is gone serves")
	}
}

// bus answers logind's calls with what a test puts there, one after the other.
type bus struct {
	answers map[string][]string // "!" in front: the call fails
	calls   []string
	slept   time.Duration
}

func (b *bus) call(_ context.Context, call string, _ ...string) (string, error) {
	name := call[strings.LastIndex(call, ".")+1:]
	b.calls = append(b.calls, name)
	rest := b.answers[name]
	if len(rest) == 0 {
		return "", errors.New("no bus")
	}
	if len(rest) > 1 {
		b.answers[name] = rest[1:]
	}
	if said, failed := strings.CutPrefix(rest[0], "!"); failed {
		return said, errors.New("exit status 1")
	}
	return rest[0], nil
}

func TestPowerOff(t *testing.T) {
	for name, tt := range map[string]struct {
		answers  map[string][]string
		code     int
		calls    string
		log      string
		flagGone bool
	}{
		"the host goes down": {
			answers: map[string][]string{"PowerOff": {""}, "Get": {"variant boolean true"}},
			calls:   "PowerOff Get", log: "level=INFO msg=\"logind still reports a pending poweroff",
		},
		"the second try works": {
			answers: map[string][]string{"PowerOff": {"!busy", ""}, "Get": {"variant boolean true"}},
			calls:   "PowerOff PowerOff Get", log: "attempt=2",
		},
		"logind took it and dropped it": {
			answers: map[string][]string{"PowerOff": {""}, "Get": {"variant boolean false"}},
			code:    1, calls: "PowerOff Get", log: "poweroff NOT confirmed", flagGone: true,
		},
		"the bus is gone afterwards": {
			answers: map[string][]string{"PowerOff": {""}},
			calls:   "PowerOff Get", log: "neither confirmed nor refuted",
		},
		"refused, and nothing pending": {
			answers: map[string][]string{"PowerOff": {"!Interactive authentication required"}, "Get": {"variant boolean false"}, "ListInhibitors": {"backup"}},
			code:    1, calls: "PowerOff PowerOff PowerOff Get ListInhibitors", log: "detail=backup", flagGone: true,
		},
		"refused, because it is under way": {
			answers: map[string][]string{"PowerOff": {"!already in progress"}, "Get": {"variant boolean true"}},
			calls:   "PowerOff PowerOff PowerOff Get", log: "reboot or halt",
		},
		"no bus at all": {
			code: 1, calls: "PowerOff PowerOff PowerOff Get", log: "poweroff NOT confirmed", flagGone: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			flag := filepath.Join(t.TempDir(), "killpower")
			if err := os.WriteFile(flag, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			log := &buffer{}
			b := &bus{answers: tt.answers}
			p := &PowerOff{Flag: flag, Log: slog.New(slog.NewTextHandler(log, nil)), Logind: b.call, Sleep: func(d time.Duration) { b.slept += d }}
			if code := p.Run(t.Context()); code != tt.code {
				t.Errorf("code %d, want %d", code, tt.code)
			}
			if got := strings.Join(b.calls, " "); got != tt.calls {
				t.Errorf("calls %q, want %q", got, tt.calls)
			}
			if !strings.Contains(log.String(), tt.log) || !strings.Contains(log.String(), "level=ERROR msg=\"UPS forced shutdown triggered") {
				t.Errorf("log %q, want %q", log, tt.log)
			}
			if _, err := os.Stat(flag); os.IsNotExist(err) != tt.flagGone {
				t.Errorf("the flag: %v, want gone %v", err, tt.flagGone)
			}
			if want := powerOffLook + time.Duration(strings.Count(tt.calls, "PowerOff")-1)*powerOffPause; b.slept != want {
				t.Errorf("waited %v, want %v", b.slept, want)
			}
		})
	}
}

func TestCanPowerOff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for said, want := range map[string]bool{
		`echo '   string "yes"'`:                       true,
		`echo '   string "no"'`:                        false,
		`echo '   string "challenge"'`:                 false,
		`echo 'Failed to open connection' >&2; exit 1`: false,
	} {
		script := "#!/bin/sh\ncase \"$*\" in *Manager.CanPowerOff) " + said + " ;; *) echo \"called with $*\"; exit 2 ;; esac\n"
		if err := os.WriteFile(filepath.Join(dir, "dbus-send"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		err := canPowerOff(t.Context())
		if (err == nil) != want {
			t.Errorf("%s: %v, want an error: %v", said, err, !want)
		}
		if err != nil && strings.Contains(err.Error(), "called with") {
			t.Errorf("the call: %v", err)
		}
	}
}
