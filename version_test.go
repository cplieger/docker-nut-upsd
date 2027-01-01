package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVersion(t *testing.T) {
	built, out := version, os.Stdout
	t.Cleanup(func() { version, os.Stdout = built, out })
	for carried, want := range map[string]string{"v0.0.1-tried": "v0.0.1-tried\n", "": "v1.2.3\n"} {
		version = "v1.2.3" // as the build writes it in
		t.Setenv("BUILD_VERSION", carried)
		path := filepath.Join(t.TempDir(), "out")
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = file
		code := run("nut-upsd", []string{"version"})
		_ = file.Close()
		if got, _ := os.ReadFile(path); code != 0 || string(got) != want {
			t.Errorf("BUILD_VERSION=%q: code %d and %q, want 0 and %q", carried, code, got, want)
		}
	}
}
