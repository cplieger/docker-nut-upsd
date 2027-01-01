package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
	"github.com/cplieger/docker-nut-upsd/internal/upsd"
)

func readyzStatus(t *testing.T, method, addr string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+"/readyz", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s /readyz: %v", method, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// /readyz reports whether upsd serves the NUT protocol, the image's product,
// and never the UPS link behind it, which /healthz reports.
func TestReadyzFollowsWhetherUpsdServesNotTheUPSLink(t *testing.T) {
	cases := []struct {
		name    string
		vars    [][2]string
		errCode string
	}{
		{name: "fresh status", vars: [][2]string{{"ups.status", "OL"}}},
		{name: "stale data", errCode: "DATA-STALE"},
		{name: "driver not connected", errCode: "DRIVER-NOT-CONNECTED"},
		{name: "no ups.status variable", vars: [][2]string{{"battery.charge", "100"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upsd := newFakeUpsd(t, "ups")
			upsd.set(tc.vars, tc.errCode)
			addr := startExporter(t, upsd.ln.Addr().String())

			if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusOK {
				t.Errorf("GET /readyz = %d, want 200 while upsd answers", code)
			}
			if code := readyzStatus(t, http.MethodHead, addr); code != http.StatusOK {
				t.Errorf("HEAD /readyz = %d, want 200 while upsd answers", code)
			}
		})
	}
}

func TestReadyzIsNotReadyWhileUpsdDoesNotServe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := ln.Addr().String()
	_ = ln.Close()
	addr := startExporter(t, gone)

	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz with no upsd = %d, want 503", code)
	}
}

func TestReadyzIsNotReadyWhenThePeerDoesNotSpeakNUT(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = fmt.Fprint(conn, "SSH-2.0-OpenSSH_9.9\r\n")
			_ = conn.Close()
		}
	}()
	addr := startExporter(t, ln.Addr().String())

	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz with a non-NUT peer = %d, want 503", code)
	}
}

func TestReadyzTurnsNotReadyWhenUpsdStops(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	addr := startExporter(t, upsd.ln.Addr().String())

	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200 while upsd answers", code)
	}
	_ = upsd.ln.Close()
	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz after upsd stopped = %d, want 503", code)
	}
}

// The leading program says when it begins to stop, and from then on the
// container is leaving service, whatever upsd still answers.
func TestReadyzIsNotReadyOnceTeardownStarts(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	state := &leadState{}
	addr := startExporterUntil(t, context.Background(), upsd.ln.Addr().String(), state, io.Discard)

	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200 before teardown", code)
	}
	state.last.Store(&lead.State{Stopping: true})
	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz once the container stops = %d, want 503", code)
	}
}

// A probe already waiting on upsd when shutdown starts answers 503, though
// upsd's reply, released after it, is valid.
func TestReadyzInFlightAcrossShutdownIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(state *leadState, stop context.CancelFunc)
	}{
		{name: "the leading program's word", start: func(state *leadState, _ context.CancelFunc) { state.last.Store(&lead.State{Stopping: true}) }},
		{name: "SIGTERM", start: func(_ *leadState, stop context.CancelFunc) { stop() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upsd := newFakeUpsd(t, "ups")
			upsd.set([][2]string{{"ups.status", "OL"}}, "")
			state := &leadState{}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			addr := startExporterUntil(t, ctx, upsd.ln.Addr().String(), state, io.Discard)

			held, release := upsd.holdNextReply()
			defer release()
			codes := make(chan int, 1)
			go func() {
				resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/readyz")
				if err != nil {
					codes <- 0
					return
				}
				_ = resp.Body.Close()
				codes <- resp.StatusCode
			}()
			select {
			case <-held:
			case <-time.After(5 * time.Second):
				t.Fatal("the probe never reached upsd")
			}
			tc.start(state, stop)
			release()
			if code := <-codes; code != http.StatusServiceUnavailable {
				t.Errorf("GET /readyz in flight across shutdown = %d, want 503", code)
			}
		})
	}
}

// linePeer answers every request line with reply, or holds the connection
// open in silence when reply is empty, until the test ends.
func linePeer(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go func() {
				r := bufio.NewReader(conn)
				for {
					if _, err := r.ReadString('\n'); err != nil {
						return
					}
					if reply != "" {
						_, _ = fmt.Fprint(conn, reply)
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// RFC 9271 section 4.3.2: an error reply is ERR <error-name> [<extra>], the
// name a word of A-Z and hyphen. Anything else is not upsd answering.
func TestReadyzIsNotReadyOnAMalformedErrReply(t *testing.T) {
	for _, reply := range []string{"ERR \n", "ERR\n", "ERR data-stale\n", "ERR DATA_STALE\n", "ERR  DATA-STALE\n"} {
		t.Run(reply, func(t *testing.T) {
			addr := startExporter(t, linePeer(t, reply))
			if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusServiceUnavailable {
				t.Errorf("GET /readyz with reply %q = %d, want 503", reply, code)
			}
		})
	}
}

func TestReadyzStaysReadyOnAnErrReplyWithExtra(t *testing.T) {
	addr := startExporter(t, linePeer(t, "ERR DATA-STALE since boot\n"))
	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusOK {
		t.Errorf("GET /readyz with an ERR name and extra = %d, want 200", code)
	}
}

// A peer that accepts and never answers is not upsd; the probe's deadline
// answers before the client gives up.
func TestReadyzIsNotReadyWhenThePeerIsSilent(t *testing.T) {
	addr := startExporter(t, linePeer(t, ""))
	client := &http.Client{Timeout: upsd.Timeout + 3*time.Second}
	resp, err := client.Get("http://" + addr + "/readyz")
	if err != nil {
		t.Fatalf("GET /readyz with a silent peer: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz with a silent peer = %d, want 503", resp.StatusCode)
	}
}

// An inventory past what LIST VAR is read for is still upsd serving.
func TestReadyzIsReadyWithALargeInventory(t *testing.T) {
	vars := [][2]string{{"ups.status", "OL"}}
	for i := range 5000 {
		vars = append(vars, [2]string{fmt.Sprintf("x.var%d", i), "1"})
	}
	upsd := newFakeUpsd(t, "ups")
	upsd.set(vars, "")
	addr := startExporter(t, upsd.ln.Addr().String())
	if code := readyzStatus(t, http.MethodGet, addr); code != http.StatusOK {
		t.Errorf("GET /readyz with %d variables = %d, want 200", len(vars), code)
	}
}
