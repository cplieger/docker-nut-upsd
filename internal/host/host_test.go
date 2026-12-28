package host

import (
	"bytes"
	"context"
	"errors"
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

func TestNoPasswordReachesAProgram(t *testing.T) {
	t.Setenv("API_PASSWORD", "canary-1")
	t.Setenv("ADMIN_PASSWORD", "canary-2")
	t.Setenv("NUT_DEBUG_LEVEL", "2")
	out, err := output(t.Context(), "/bin/sh", "-c", "env")
	if err != nil || strings.Contains(out, "canary") {
		t.Errorf("the environment %q, %v holds a password", out, err)
	}
	if !slices.Contains(environment(), "NUT_DEBUG_LEVEL=2") {
		t.Error("a setting of NUT's own does not reach it")
	}
}

func TestStopUpsmonAsksItsWorkingHalf(t *testing.T) {
	dir := t.TempDir()
	program, asked := filepath.Join(dir, "upsmon"), filepath.Join(dir, "asked")
	// Another child of upsmon, such as the program that powers the host off,
	// comes first and must not be asked.
	script := `#!/bin/sh
/bin/sleep 60 & other=$!
(trap 'echo asked >"$1"; exit 0' TERM; echo here >"$1.ready"; while :; do /bin/sleep 0.02; done) & half=$!
wait $half
kill -0 $other && echo spared >>"$1"
kill $other
`
	syscall.ForkLock.RLock()
	err := os.WriteFile(program, []byte(script), 0o700)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	h := newHost(&buffer{})
	h.upsmon = exec.CommandContext(t.Context(), program, asked)
	p, err := h.start(h.upsmon, "")
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		_, err := os.Stat(asked + ".ready")
		if err == nil && len(children("/proc", h.upsmon.Process.Pid, "upsmon")) == 1 {
			break
		}
	}
	if err := h.StopUpsmon(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		p.Signal(syscall.SIGKILL)
		t.Fatal("upsmon did not end with its working half")
	}
	if got, _ := os.ReadFile(asked); string(got) != "asked\nspared\n" {
		t.Errorf("%q, want the working half asked and the other child spared", got)
	}
	if err := h.StopUpsmon(); err == nil {
		t.Error("the stop of an upsmon that is gone is no error")
	}
}

func TestChildren(t *testing.T) {
	proc := t.TempDir()
	for pid, stat := range map[string]string{
		"10": "10 (upsmon) S 1 10", "11": "11 (wall) S 1 11", "12": "12 (upsmon) S 7 12", "13": "13 (a) S 7 (b) S 1 13", "14": "broken",
	} {
		if err := os.Mkdir(filepath.Join(proc, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, pid, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := children(proc, 1, "upsmon"); !slices.Equal(got, []int{10}) {
		t.Errorf("children %v, want 10", got)
	}
	if got := children(proc, 1, "a) S 7 (b"); !slices.Equal(got, []int{13}) {
		t.Errorf("children %v, want 13", got)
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
