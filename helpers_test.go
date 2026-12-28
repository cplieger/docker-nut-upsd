package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
	"github.com/cplieger/docker-nut-upsd/internal/upsd"
	"github.com/cplieger/go/measure/v3"
)

// fakeUpsd answers LIST VAR and GET VAR for one UPS the way upsd does (RFC
// 9271): the variables, or a single ERR line when errCode is set.
type fakeUpsd struct {
	ln      net.Listener
	ups     string
	mu      sync.Mutex
	vars    [][2]string
	errCode string
	got     []string
	held    chan struct{}
	release chan struct{}
}

func newFakeUpsd(t *testing.T, ups string) *fakeUpsd {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeUpsd{ln: ln, ups: ups}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.serve(conn)
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return f
}

func (f *fakeUpsd) set(vars [][2]string, errCode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vars, f.errCode = vars, errCode
}

// holdNextReply makes the next query wait for release, after it signals held.
func (f *fakeUpsd) holdNextReply() (held <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, rel := make(chan struct{}), make(chan struct{})
	f.held, f.release = h, rel
	return h, sync.OnceFunc(func() { close(rel) })
}

func (f *fakeUpsd) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

func (f *fakeUpsd) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		f.mu.Lock()
		f.got = append(f.got, line)
		vars, errCode := f.vars, f.errCode
		held, release := f.held, f.release
		f.held, f.release = nil, nil
		f.mu.Unlock()
		if held != nil && line != "LOGOUT" {
			close(held)
			<-release
		}
		varName, isGet := strings.CutPrefix(line, "GET VAR "+f.ups+" ")
		switch {
		case line == "LOGOUT":
			_, _ = fmt.Fprint(conn, "OK Goodbye\n")
			return
		case isGet && errCode != "":
			_, _ = fmt.Fprintf(conn, "ERR %s\n", errCode)
		case isGet:
			reply := "ERR VAR-NOT-SUPPORTED\n"
			for _, kv := range vars {
				if kv[0] == varName {
					v := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(kv[1])
					reply = fmt.Sprintf("VAR %s %s \"%s\"\n", f.ups, kv[0], v)
				}
			}
			_, _ = fmt.Fprint(conn, reply)
		case line != "LIST VAR "+f.ups:
			_, _ = fmt.Fprint(conn, "ERR UNKNOWN-COMMAND\n")
		case errCode != "":
			_, _ = fmt.Fprintf(conn, "ERR %s\n", errCode)
		default:
			var b strings.Builder
			fmt.Fprintf(&b, "BEGIN LIST VAR %s\n", f.ups)
			for _, kv := range vars {
				v := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(kv[1])
				fmt.Fprintf(&b, "VAR %s %s \"%s\"\n", f.ups, kv[0], v)
			}
			fmt.Fprintf(&b, "END LIST VAR %s\n", f.ups)
			_, _ = fmt.Fprint(conn, b.String())
		}
	}
}

// registries holds one registry per exporter: a desc registers only once.
var registries sync.Map

// gather runs every collector once and indexes each series by its family name
// and label values, joined by "|".
func gather(t *testing.T, e *exporter) map[string]float64 {
	t.Helper()
	cached, loaded := registries.Load(e)
	if !loaded {
		reg := measure.NewRegistry(metricPrefix)
		if err := e.register(reg); err != nil {
			t.Fatalf("register: %v", err)
		}
		cached, _ = registries.LoadOrStore(e, reg)
	}
	reg := cached.(*measure.Registry)
	families, err := reg.Gather(t.Context())
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := make(map[string]float64)
	for _, fam := range families {
		for _, s := range fam.Samples {
			key := fam.Name
			for _, l := range s.Labels {
				key += "|" + l.Value
			}
			out[key] = s.Value
		}
	}
	return out
}

func exporterAt(addr string, state *leadState, poweroff bool) *exporter {
	return newExporter(upsd.Client{Addr: addr, UPS: "ups"}, state, poweroff)
}

// said is what the exporter knows once the leading program has said s.
func said(s lead.State) *leadState {
	l := &leadState{}
	l.last.Store(&s)
	return l
}

// begin runs the exporter for the UPS "ups" until ctx ends. ready closes once
// it listens, and done gets how it ended.
func begin(ctx context.Context, state *leadState, w io.Writer, args ...string) (ready <-chan struct{}, done <-chan error) {
	up, end := make(chan struct{}), make(chan error, 1)
	go func() {
		end <- exporterRun(ctx, append([]string{"-ups", "ups"}, args...), state, func() { close(up) }, newLogger(w))
	}()
	return up, end
}

// listens waits until ready closes.
func listens(t *testing.T, ready <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the exporter ended before it listened: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the exporter does not listen after 5 seconds")
	}
}
