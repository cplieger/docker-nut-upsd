package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunRefusesAMalformedListenAddress(t *testing.T) {
	dir := t.TempDir()
	for _, addr := range []string{"300.1.1.1:9199", "127.0.0.1:99999", "no-colon"} {
		t.Run(addr, func(t *testing.T) {
			err := run(t.Context(), []string{"-listen", addr, "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", dir}, newLogger(io.Discard))
			if err == nil {
				t.Fatal("run accepted the address")
			}
			if _, statErr := os.Stat(filepath.Join(dir, readyFile)); statErr == nil {
				t.Error("the ready file exists after a failed bind")
			}
		})
	}
}

func TestParseArgsRequiresEverySetting(t *testing.T) {
	full := []string{"-listen", ":0", "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", "/x"}
	if _, err := parseArgs(full); err != nil {
		t.Fatalf("full command line refused: %v", err)
	}
	for i := 0; i < len(full); i += 2 {
		args := append(append([]string{}, full[:i]...), full[i+2:]...)
		if _, err := parseArgs(args); err == nil {
			t.Errorf("command line without %s accepted", full[i])
		}
	}
	if _, err := parseArgs(append(full, "extra")); err == nil {
		t.Error("a stray argument was accepted")
	}
	if _, err := parseArgs(append(append([]string{}, full...), "-state-dir", "nut-state")); err == nil {
		t.Error("a relative -state-dir was accepted")
	}
	// ListenOps reads a blank address as the listener turned off.
	if _, err := parseArgs(append(append([]string{}, full...), "-listen", " \u200b\t")); err == nil {
		t.Error("a -listen of only spaces and invisible runes was accepted")
	}
}

const canary = "pasted-credential-canary"

// lifecycle.sh builds the command line from fixed flag names and validated
// settings, so a refusal names the command line, never the refused argument.
func TestParseArgsRefusesABadCommandLineWithoutItsValue(t *testing.T) {
	full := []string{"-listen", ":0", "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", "/x"}
	for _, arg := range []string{
		"-host-poweroff=" + canary,
		"-" + canary,
		"--" + canary + "=x",
		"---" + canary,
		"-=" + canary,
		canary,
	} {
		t.Run(arg, func(t *testing.T) {
			_, err := parseArgs(append(append([]string{}, full...), arg))
			if err == nil {
				t.Fatal("parseArgs accepted the argument")
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q holds the rejected value", err)
			}
			if !strings.Contains(err.Error(), "command line") {
				t.Errorf("error %q does not name the command line", err)
			}
		})
	}
}

func TestRunNamesARejectedListenAddressWithoutItsValue(t *testing.T) {
	for _, addr := range []string{canary, "127.0.0.1:" + canary} {
		t.Run(addr, func(t *testing.T) {
			var logs syncBuffer
			err := run(t.Context(), []string{"-listen", addr, "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", t.TempDir()}, newLogger(&logs))
			if err == nil {
				t.Fatal("run accepted the address")
			}
			if strings.Contains(err.Error(), canary) || strings.Contains(logs.String(), canary) {
				t.Errorf("error %q or logs %q hold the rejected value", err, logs.String())
			}
			if !strings.Contains(err.Error(), "METRICS_ADDRESS") || !strings.Contains(err.Error(), "METRICS_PORT") {
				t.Errorf("error %q does not name METRICS_ADDRESS and METRICS_PORT", err)
			}
		})
	}
}

func TestRunRefusesATakenPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	err = run(t.Context(), []string{"-listen", addr, "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", t.TempDir()}, newLogger(io.Discard))
	if err == nil || strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), "port already in use") {
		t.Errorf("run error = %v, want the fixed in-use class without the address", err)
	}
}

func TestRunServesMetricsAfterTheReadyFile(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	dir := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-listen", addr, "-upsd", upsd.ln.Addr().String(), "-ups", "ups", "-state-dir", dir, "-host-poweroff"}, newLogger(io.Discard))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, readyFile)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no ready file within 5s; run returned %v", <-done)
		}
		time.Sleep(10 * time.Millisecond)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /metrics: status %d", resp.StatusCode)
	}
	for _, line := range []string{
		`nut_upsd_ups_status{flag="OL"} 1`, "nut_upsd_host_poweroff_enabled 1", "nut_upsd_upsd_up 1",
		`nut_upsd_build_info{nut_version="unknown",version="dev"} 1`,
	} {
		if !bytes.Contains(body, []byte(line+"\n")) {
			t.Errorf("/metrics lacks %q", line)
		}
	}
	if resp, err := client.Post("http://"+addr+"/metrics", "text/plain", nil); err == nil {
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST /metrics: status %d, want 405", resp.StatusCode)
		}
		_ = resp.Body.Close()
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run after cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

// The ops listener's server has no ErrorLog, so net/http writes its own lines
// through the log package; a handler panic outside Recoverer is one of them.
// exporterMain installs that bridge before it reads its command line, so a
// refused one still leaves it in place.
func TestNetHTTPLinesThroughTheLogPackageOpenWithLevelError(t *testing.T) {
	restoreStdLog(t)
	var buf syncBuffer
	if code := exporterMain(t.Context(), []string{"-not-a-flag"}, &buf); code != 1 {
		t.Fatalf("exporterMain with a refused command line = %d, want 1", code)
	}

	srv := &http.Server{
		Handler:           http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{Timeout: 5 * time.Second}
	if resp, err := client.Get("http://" + ln.Addr().String() + "/"); err == nil {
		_ = resp.Body.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "boom") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	_, panicRecord, _ := strings.Cut(buf.String(), "\n")
	if !strings.HasPrefix(panicRecord, `level=error msg="http: panic serving`) {
		t.Errorf("records after the stopped record = %q, want net/http's panic record opening with level=error", panicRecord)
	}
}

// restoreStdLog puts back the process-wide loggers routeStdLog replaces.
func restoreStdLog(t *testing.T) {
	t.Helper()
	prevDefault, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
	prevLevel := slog.SetLogLoggerLevel(slog.LevelInfo)
	t.Cleanup(func() {
		slog.SetDefault(prevDefault)
		slog.SetLogLoggerLevel(prevLevel)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
}

// syncBuffer is a buffer the server's goroutines and the test share.
type syncBuffer struct {
	b  bytes.Buffer
	mu sync.Mutex
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestLoggerOpensEachRecordWithItsLevel(t *testing.T) {
	var buf bytes.Buffer
	l := newLogger(&buf)
	l.Error("metrics exporter stopped", "err", "boom")
	l.Info("listening")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || lines[0] != `level=error msg="metrics exporter stopped" err=boom` || lines[1] != "level=info msg=listening" {
		t.Errorf("records = %q", lines)
	}
}

// The ops router matches each path exactly: a scraper joined to //metrics
// gets a 404, never a redirect to /metrics.
func TestMetricsIsServedOnlyAtItsExactPath(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	addr := startExporter(t, upsd.ln.Addr().String())
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for path, want := range map[string]int{"/metrics": http.StatusOK, "//metrics": http.StatusNotFound} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d (Location %q), want %d", path, resp.StatusCode, resp.Header.Get("Location"), want)
		}
	}
}

// TestAllowedHosts pins ALLOWED_HOSTS to the ops listener: a malformed entry
// is dropped with one warning naming the setting and its one-based position,
// never its text, the other entries still apply, and a request to the
// listener's own loopback address passes whatever the list holds.
func TestAllowedHosts(t *testing.T) {
	tests := []struct {
		name, raw       string
		wantPositions   string
		served, refused []string
	}{
		{"unset", "", "", nil, []string{"nut-upsd", "192.0.2.10"}},
		{
			"a malformed entry is dropped", "nut-upsd, https://" + canary + "/ ,192.0.2.10," + canary + "/8", "[2 4]",
			[]string{"nut-upsd", "nut-upsd:9199", "192.0.2.10:9199"},
			[]string{"attacker.example"},
		},
		{"an all-malformed list", "http://nut-upsd,10.0.0.0/8", "[1 2]", nil, []string{"nut-upsd", "10.0.0.1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ALLOWED_HOSTS", tt.raw)
			upsd := newFakeUpsd(t, "ups")
			upsd.set([][2]string{{"ups.status", "OL"}}, "")
			var logs syncBuffer
			addr := startExporterUntil(t, t.Context(), upsd.ln.Addr().String(), t.TempDir(), &logs)
			wantDropWarning(t, logs.String(), tt.wantPositions)

			if status, _ := getWithHost(t, addr, ""); status != http.StatusOK {
				t.Errorf("a request to the listener's loopback address = %d, want 200", status)
			}
			for _, host := range tt.served {
				if status, _ := getWithHost(t, addr, host); status != http.StatusOK {
					t.Errorf("Host %q = %d, want 200", host, status)
				}
			}
			for _, host := range tt.refused {
				status, body := getWithHost(t, addr, host)
				if status != http.StatusForbidden || !strings.Contains(body, "host_not_allowed") || !strings.Contains(body, "ALLOWED_HOSTS") {
					t.Errorf("Host %q = %d %q, want 403 host_not_allowed naming ALLOWED_HOSTS", host, status, body)
				}
			}
		})
	}
}

// wantDropWarning checks the start log for the one warning about dropped
// ALLOWED_HOSTS entries: absent when positions is empty, else at WARN with
// exactly the rendered positions, and never the canary from the entries' text.
func wantDropWarning(t *testing.T, logs, positions string) {
	t.Helper()
	const msg = `msg="ALLOWED_HOSTS entries dropped"`
	if strings.Contains(logs, canary) {
		t.Errorf("start log %q carries a dropped entry's text", logs)
	}
	if positions == "" {
		if strings.Contains(logs, msg) {
			t.Errorf("start log %q has a drop warning, want none", logs)
		}
		return
	}
	if n := strings.Count(logs, msg); n != 1 {
		t.Fatalf("drop warnings = %d, want 1; log: %q", n, logs)
	}
	want := `level=warn ` + msg + ` setting=ALLOWED_HOSTS positions="` + positions + `" `
	if !strings.Contains(logs, want) {
		t.Errorf("start log %q has no line holding %q", logs, want)
	}
}

// getWithHost asks GET /metrics on addr with host as the Host header, or the
// address itself when host is empty, and returns the status and body.
func getWithHost(t *testing.T, addr, host string) (status int, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/metrics", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET /metrics with Host %q: %v", host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	return resp.StatusCode, string(raw)
}
