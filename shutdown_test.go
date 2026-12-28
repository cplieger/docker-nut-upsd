package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// opsGrace is httpserver/v3's grace for the ops listener's in-flight
// requests once RunWithOps stops it (RunWithOps doc: "within its own 1 s
// grace"); there is no option to change it.
const opsGrace = time.Second

// scrapeResult is one GET /metrics; code is 0 when no response arrived, and
// whole is false when the body was cut off.
type scrapeResult struct {
	code  int
	body  string
	whole bool
}

// startHeldScrape runs the exporter and starts a GET /metrics whose upsd read
// is held; it returns once upsd has the scrape's query.
func startHeldScrape(t *testing.T) (addr string, stop context.CancelFunc, done <-chan error, scrape <-chan scrapeResult, release func()) {
	t.Helper()
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	dir := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = probe.Addr().String()
	_ = probe.Close()
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	result := make(chan error, 1)
	go func() {
		result <- run(ctx, []string{"-listen", addr, "-upsd", upsd.ln.Addr().String(), "-ups", "ups", "-state-dir", dir}, newLogger(io.Discard))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, readyFile)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no ready file within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	held, release := upsd.holdNextReply()
	t.Cleanup(release)
	responses := make(chan scrapeResult, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/metrics")
		if err != nil {
			responses <- scrapeResult{}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		responses <- scrapeResult{code: resp.StatusCode, body: string(body), whole: err == nil}
	}()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the scrape never reached upsd")
	}
	return addr, stop, result, responses, release
}

// waitListenerClosed returns once addr refuses a new connection, the sign the
// ops listener has begun its shutdown.
func waitListenerClosed(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the listener still accepts 5s after shutdown began")
}

func TestShutdownLetsAnInFlightScrapeFinishWithinTheOpsGrace(t *testing.T) {
	addr, stop, done, scrape, release := startHeldScrape(t)
	stopped := time.Now()
	stop()
	waitListenerClosed(t, addr)
	if took := time.Since(stopped); took > opsGrace/2 {
		t.Skipf("this machine took %v to begin the stop, so too little of the %v grace is left for the scrape", took.Round(time.Millisecond), opsGrace)
	}
	release()

	got := <-scrape
	if got.code != http.StatusOK || !got.whole || !strings.Contains(got.body, "nut_upsd_upsd_up 1\n") {
		t.Errorf("in-flight scrape = %d, whole %v, %d bytes, want a whole 200 with nut_upsd_upsd_up 1", got.code, got.whole, len(got.body))
	}
	if err := <-done; err != nil {
		t.Errorf("run after a drained scrape: %v", err)
	}
}

// A scrape still waiting when the grace ends is cut off, and the stop is a
// clean one.
func TestShutdownCutsOffAScrapePastTheOpsGrace(t *testing.T) {
	_, stop, done, scrape, _ := startHeldScrape(t)
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run after the grace expired: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("run waits for the held scrape past its grace of %v", opsGrace)
	}
	if got := <-scrape; got.code != 0 && got.whole {
		t.Errorf("the scrape past the grace answered %d in whole, want it cut off", got.code)
	}
}
