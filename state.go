package main

import (
	"encoding/json"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
)

// leadState is what the leading program said last. The exporter listens on the
// network, so it is a process of its own without root's rights, and hears this
// over a pipe.
type leadState struct{ last atomic.Pointer[lead.State] }

// follow reads states from r until it ends, with the leading program.
func (s *leadState) follow(r io.Reader) {
	for in := json.NewDecoder(r); ; {
		var state lead.State
		if in.Decode(&state) != nil {
			return
		}
		s.last.Store(&state)
	}
}

func (s *leadState) now() lead.State {
	if state := s.last.Load(); state != nil {
		return *state
	}
	return lead.State{}
}

// feed is the leading program's end of the pipe to the exporter it started
// last.
type feed struct {
	to    atomic.Pointer[os.File]
	ready atomic.Bool
}

// open makes the two pipes of a new exporter: it reads states from the first
// file and writes to the second once it listens.
func (f *feed) open() (states, ready *os.File, err error) {
	states, to, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	listens, ready, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	f.ready.Store(false)
	if old := f.to.Swap(to); old != nil {
		_ = old.Close()
	}
	go func() {
		defer listens.Close()
		if n, _ := listens.Read(make([]byte, 1)); n == 1 {
			f.ready.Store(true)
		}
	}()
	return states, ready, nil
}

// send tells the exporter. One that hangs or is gone loses the news, and hears
// the state of then when it starts again.
func (f *feed) send(s lead.State) {
	to := f.to.Load()
	if to == nil {
		return
	}
	line, err := json.Marshal(s)
	if err != nil {
		return
	}
	_ = to.SetWriteDeadline(time.Now().Add(time.Second))
	_, _ = to.Write(append(line, '\n'))
}
