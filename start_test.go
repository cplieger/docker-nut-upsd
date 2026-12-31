package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
	"github.com/cplieger/docker-nut-upsd/internal/nutconf"
	"github.com/cplieger/docker-nut-upsd/internal/secret"
	"github.com/cplieger/docker-nut-upsd/internal/settings"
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
maxstartdelay = 45
statePath = "/run/own"

[rack]
  driver = "snmp-ups" # by the network
  port = 192.0.2.5
[desk]
	driver = usbhid-ups
	maxstartdelay = 120
	desc = "a [strange] = one"
`), "desk")
	if err != nil {
		t.Fatal(err)
	}
	want := []driver{{"rack", "snmp-ups", "192.0.2.5", 45 * time.Second}, {"desk", "usbhid-ups", "auto", 2 * time.Minute}}
	if !slices.Equal(c.Drivers, want) || c.Tries != 3 || c.Pause != 10*time.Second || c.StateDir != "/run/own" {
		t.Errorf("read %+v, want %+v, 3 tries, 10 seconds, /run/own", c, want)
	}
	// NUT waits for ever with 0, and we do not.
	if c, err := parseUPSConf([]byte("maxstartdelay = 0\n[ups]\ndriver = snmp-ups\n"), "ups"); err != nil || c.Drivers[0].Limit != 0 {
		t.Errorf("maxstartdelay = 0: %+v, %v, want our own limit", c, err)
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

func TestServedCertificate(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	own := &secret.Certificate{
		Mounted: at("none.pem"), ServeMounted: at("mounted.pem"), Kept: at("kept.pem"), ServeKept: at("served.pem"),
		Install: func(_ context.Context, path string, data []byte) error { return os.WriteFile(path, data, 0o600) }, Log: slog.New(slog.DiscardHandler),
	}
	pem, err := own.Provide(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err := settings.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	spaced := at("my own.pem")
	if err := os.Link(pem, spaced); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		conf string
		want bool
	}{
		"the image's file":    {(&nutconf.Input{Settings: s, Certificate: pem}).Upsd(), true},
		"without TLS":         {(&nutconf.Input{Settings: s}).Upsd(), false},
		"an own file":         {"LISTEN 0.0.0.0\n# CERTFILE /none\n  CERTFILE\t" + pem + " # mine\n", true},
		"a name with a space": {"CERTFILE \"" + spaced + "\"\n", true},
		"a missing PEM":       {"CERTFILE " + at("gone.pem") + "\n", false},
	} {
		if err := os.WriteFile(at("upsd.conf"), []byte(tt.conf), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := served(t.Context(), at("upsd.conf")); (got != nil) != tt.want {
			t.Errorf("%s: a certificate: %v, want %v:\n%s", name, got != nil, tt.want, tt.conf)
		}
	}
}
