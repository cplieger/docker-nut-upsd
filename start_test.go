package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
)

func TestNotify(t *testing.T) {
	for _, tt := range []struct{ event, ups, said, want string }{
		{"ONBATT", "ups@127.0.0.1:3493", "UPS ups on battery", `level=warn msg="UPS event" event="ONBATT" ups="ups" detail="UPS ups on battery"`},
		{"ONLINE", "ups@localhost", "", `level=info msg="UPS event" event="ONLINE" ups="ups" detail=""`},
		{"NOTALARM", "ups@localhost", "ok", `level=info msg="UPS event" event="NOTALARM" ups="ups" detail="ok"`},
		{"FSD", "ups@localhost", "x", `level=error msg="UPS event" event="FSD" ups="ups" detail="x"`},
		{"SHUTDOWN", "", "x", `level=error msg="UPS event" event="SHUTDOWN" ups="upsmon" detail="x"`},
		{"", "", "x", `level=warn msg="UPS event" event="unknown" ups="upsmon" detail="x"`},
		{"ALARM", "ups@h", "a\"\nlevel=error msg=forged", `level=warn msg="UPS event" event="ALARM" ups="ups" detail="a\"\nlevel=error msg=forged"`},
	} {
		var b bytes.Buffer
		notify(&b, func(k string) string { return map[string]string{"NOTIFYTYPE": tt.event, "UPSNAME": tt.ups}[k] }, []string{tt.said})
		if got := b.String(); got != tt.want+"\n" {
			t.Errorf("%s: %q, want %q", tt.event, got, tt.want)
		}
	}
}

func TestParseUPSConf(t *testing.T) {
	c, err := parseUPSConf([]byte(`# comment
maxretry = 3
retrydelay = 10
pollinterval = 2

[rack]
  driver = "snmp-ups" # by the network
  port = 192.0.2.5
[desk]
	driver = usbhid-ups
	desc = "a [strange] = one"
`), "desk")
	if err != nil {
		t.Fatal(err)
	}
	want := []driver{{"rack", "snmp-ups", "192.0.2.5"}, {"desk", "usbhid-ups", "auto"}}
	if !slices.Equal(c.Drivers, want) || c.Tries != 3 || c.Pause != 10*time.Second {
		t.Errorf("read %+v, want %+v, 3 tries, 10 seconds", c, want)
	}
	if _, err := parseUPSConf([]byte("[rack]\ndriver = snmp-ups\n"), "ups"); err == nil || !strings.Contains(err.Error(), "UPS_NAME") {
		t.Errorf("a file without the watched UPS: %v", err)
	}
}

// The state goes over the pipe as the exporter reads it, and the exporter's
// word that it listens comes back.
func TestFeed(t *testing.T) {
	f := &feed{}
	f.send(lead.State{}) // before there is an exporter: nobody hears it
	states, ready, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	state := &leadState{}
	ended := make(chan struct{})
	go func() { state.follow(states); close(ended) }()

	yes := true
	f.send(lead.State{DriverRestarts: 2, Upsmon: &yes})
	waitFor(t, "the state", func() bool { return state.now().DriverRestarts == 2 && state.now().Upsmon != nil })
	if f.ready.Load() {
		t.Error("the exporter listens before it said so")
	}
	_, _ = ready.Write([]byte{1})
	waitFor(t, "the exporter's word", f.ready.Load)

	// A new exporter takes the place of the old one, whose pipe ends.
	if _, _, err := f.open(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end of the old pipe", func() bool { return isClosed(ended) })
	if f.ready.Load() {
		t.Error("the new exporter listens before it said so")
	}
}

func TestAnExporterThatDoesNotReadStopsNobody(t *testing.T) {
	f := &feed{}
	if _, _, err := f.open(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for range 2000 { // more than the pipe holds
		f.send(lead.State{DriverRestarts: 1})
		if time.Since(start) > 5*time.Second {
			t.Fatal("a full pipe holds the leading program up")
		}
		if time.Since(start) > 900*time.Millisecond {
			return // one full wait was seen, and it ended
		}
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not come", what)
		}
	}
}

func TestDeadChildren(t *testing.T) {
	proc := t.TempDir()
	for pid, stat := range map[string]string{
		"10": "10 (upsmon) S 1 10", "11": "11 (wall) Z 1 11", "12": "12 (a) Z 1) Z 7 12", "13": "13 (b) Z 1) Z 1 13", "14": "broken",
	} {
		if err := os.Mkdir(filepath.Join(proc, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, pid, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := deadChildren(proc, 1); !slices.Equal(got, []int{11, 13}) {
		t.Errorf("dead children %v, want 11 and 13", got)
	}
}

func TestHealthy(t *testing.T) {
	server := newFakeUpsd(t, "ups")
	server.set([][2]string{{"ups.status", "OL"}}, "")
	addr := server.ln.Addr().String()
	host, port, _ := strings.Cut(addr, ":")
	t.Setenv("API_ADDRESS", host)
	t.Setenv("API_PORT", port)
	if code := healthy(t.Context(), io.Discard); code != 0 {
		t.Errorf("fresh data: %d, want 0", code)
	}
	var said bytes.Buffer
	server.set(nil, "DATA-STALE")
	if code := healthy(t.Context(), &said); code != 1 || !strings.Contains(said.String(), "DATA-STALE") {
		t.Errorf("stale data: %d and %q, want 1 and the reason", code, said.String())
	}
}
