package main

import (
	"io"
	"strings"
	"testing"
)

// Security standard rule 10.2: a refused setting is named by its flag and a
// fixed failure class, never by its value or an error text that carries it.
func TestRunNamesAnUnknownUserWithoutItsName(t *testing.T) {
	prev := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = prev })

	_, done := begin(t.Context(), &leadState{}, io.Discard, "-listen", "127.0.0.1:0", "-upsd", "127.0.0.1:3493", "-user", canary)
	err := <-done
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
