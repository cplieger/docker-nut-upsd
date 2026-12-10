package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Security standard rule 10.2: a refused setting is named by its flag and a
// fixed failure class, never by its value or an error text that carries it.
func TestRunNamesAnUnusableStateDirWithoutItsPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), canary)
	notDir := filepath.Join(t.TempDir(), canary+"-file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"missing": missing, "not a directory": notDir} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), []string{"-listen", "127.0.0.1:0", "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", dir}, newLogger(io.Discard))
			if err == nil {
				t.Fatal("run accepted the state directory")
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q holds the state directory", err)
			}
			if !strings.HasPrefix(err.Error(), "-state-dir: ") {
				t.Errorf("error %q does not name -state-dir", err)
			}
		})
	}
}

func TestRunNamesAnUnknownUserWithoutItsName(t *testing.T) {
	prev := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = prev })

	err := run(t.Context(), []string{"-listen", "127.0.0.1:0", "-upsd", "127.0.0.1:3493", "-ups", "ups", "-state-dir", t.TempDir(), "-user", canary}, newLogger(io.Discard))
	if err == nil {
		t.Fatal("run accepted an unknown user")
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error %q holds the user name", err)
	}
	if !strings.HasPrefix(err.Error(), "-user: ") {
		t.Errorf("error %q does not name -user", err)
	}
}

// The logged record is what an operator reads, so it is checked too.
func TestExporterMainLogsARefusedStateDirAndUserWithoutTheirValues(t *testing.T) {
	restoreStdLog(t)
	prev := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = prev })
	for name, args := range map[string][]string{
		"state dir": {"-state-dir", filepath.Join(t.TempDir(), canary)},
		"user":      {"-state-dir", t.TempDir(), "-user", canary},
	} {
		t.Run(name, func(t *testing.T) {
			var logs syncBuffer
			full := append([]string{"-listen", "127.0.0.1:0", "-upsd", "127.0.0.1:3493", "-ups", "ups"}, args...)
			if code := exporterMain(t.Context(), full, &logs); code != 1 {
				t.Errorf("exporterMain = %d, want 1", code)
			}
			got := logs.String()
			if strings.Contains(got, canary) {
				t.Errorf("logs %q hold the refused value", got)
			}
			if !strings.Contains(got, `level=error msg="metrics exporter stopped" err="-`) {
				t.Errorf("logs %q lack the stopped record naming the flag", got)
			}
		})
	}
}
