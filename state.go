package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cplieger/go/core/filesafe"
)

// The files in the wrapper state directory, one writer each: lifecycle.sh and
// entrypoint.sh write all but readyFile, which the exporter writes itself
// (writeReady). Renaming one breaks its writer silently.
const (
	driverRestartsFile = "driver-restarts"
	upsmonPIDFile      = "upsmon.pid"
	poweroffPathFile   = "poweroff-path"
	readyFile          = "exporter.ready"
	drainFile          = "draining"
)

// maxStateBytes bounds a read of one state file; each holds one short line,
// so a larger file is not one the shell writers wrote and reads as absent.
const maxStateBytes = 64

// wrapperState reads the state the image's shell processes record, which no
// exporter reading upsd can see.
type wrapperState struct {
	dir  string
	proc string
}

// read returns the trimmed content of one state file. A missing file, a
// symlink as the file itself (the directory path is the image's own),
// anything but a regular file (a FIFO there does not block the scrape), or one
// over maxStateBytes reads as absent.
func (s wrapperState) read(name string) (value string, info os.FileInfo, ok bool) {
	f, info, err := filesafe.OpenRegularNoFollow(filepath.Join(s.dir, name))
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	data, err := filesafe.ReadBoundedFile(context.Background(), f, maxStateBytes)
	if err != nil {
		return "", nil, false
	}
	return strings.TrimSpace(string(data)), info, true
}

// draining reports whether PID 1 has entered teardown.
func (s wrapperState) draining() bool {
	_, _, ok := s.read(drainFile)
	return ok
}

// driverRestarts is 0 until the comms watchdog records its first restart.
func (s wrapperState) driverRestarts() uint64 {
	v, _, ok := s.read(driverRestartsFile)
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// upsmonParent reports whether the PID the entrypoint recorded is a running
// upsmon; recorded is false until the entrypoint has started upsmon. A zombie
// counts as dead: the entrypoint has not reaped it yet.
func (s wrapperState) upsmonParent() (alive, recorded bool) {
	v, _, ok := s.read(upsmonPIDFile)
	if !ok {
		return false, false
	}
	pid, err := strconv.Atoi(v)
	if err != nil || pid < 1 {
		return false, true
	}
	stat, err := os.ReadFile(filepath.Join(s.proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false, true
	}
	comm, state, ok := parseProcStat(stat)
	return ok && comm == "upsmon" && state != 'Z' && state != 'X', true
}

// parseProcStat reads the comm and state fields of /proc/<pid>/stat. comm is
// parenthesised and may itself hold ") ", so it ends at the last ")" (proc(5)).
func parseProcStat(stat []byte) (comm string, state byte, ok bool) {
	open := bytes.IndexByte(stat, '(')
	end := bytes.LastIndexByte(stat, ')')
	if open < 0 || end < open || end+2 >= len(stat) {
		return "", 0, false
	}
	return string(stat[open+1 : end]), stat[end+2], true
}

// poweroffPath returns the last D-Bus probe's verdict and when it was
// recorded; found is false until the probe has run.
func (s wrapperState) poweroffPath() (ok bool, at time.Time, found bool) {
	v, info, present := s.read(poweroffPathFile)
	if !present || (v != "0" && v != "1") {
		return false, time.Time{}, false
	}
	return v == "1", info.ModTime(), true
}
