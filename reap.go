package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// reap takes away ended programs that nobody waits for. Every orphan of the
// container becomes a child of process 1. Those we started ourselves are
// waited for at once, so one that is still there a minute later is not ours.
func reap(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	seen := map[int]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := map[int]bool{}
		for _, pid := range deadChildren("/proc", os.Getpid()) {
			if seen[pid] {
				_, _ = syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
			} else {
				now[pid] = true
			}
		}
		seen = now
	}
}

// deadChildren lists the ended children of parent that nobody has waited for.
func deadChildren(proc string, parent int) (pids []int) {
	files, _ := filepath.Glob(proc + "/[0-9]*/stat")
	for _, file := range files {
		stat, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// The name in brackets can hold anything, so the fields begin after the
		// last bracket: state, then parent (proc(5)).
		fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		if len(fields) < 2 || string(fields[0]) != "Z" || string(fields[1]) != strconv.Itoa(parent) {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file))); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}
