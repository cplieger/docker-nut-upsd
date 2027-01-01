package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every event that a log rule asks for goes from upsmon to our notify, or the
// rule would never fire. The file is what the program writes (internal/nutconf).
func TestEveryEventOfTheRulesReachesTheLog(t *testing.T) {
	rules, conf := read(t, "alerts/logql.yaml"), read(t, "internal/nutconf/testdata/defaults/upsmon.conf")
	found := 0
	for _, m := range regexp.MustCompile("event=~?\"([A-Z|]+)\"").FindAllStringSubmatch(rules, -1) {
		for event := range strings.SplitSeq(m[1], "|") {
			found++
			if !regexp.MustCompile("(?m)^NOTIFYFLAG " + event + " .*EXEC$").MatchString(conf) {
				t.Errorf("a rule asks for %s, which upsmon does not hand to NOTIFYCMD", event)
			}
		}
	}
	if found < 10 {
		t.Errorf("only %d events found in the rules", found)
	}
}

// Every message that a log rule asks for is one this program writes.
func TestEveryMessageOfTheRulesIsOurs(t *testing.T) {
	var code strings.Builder
	for _, pattern := range []string{"*.go", "internal/*/*.go"} {
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if !strings.HasSuffix(file, "_test.go") {
				code.WriteString(read(t, file))
			}
		}
	}
	found := 0
	for _, m := range regexp.MustCompile("msg=~?\"([^\"]+)\"").FindAllStringSubmatch(read(t, "alerts/logql.yaml"), -1) {
		found++
		if text := strings.TrimSuffix(m[1], ".*"); !strings.Contains(code.String(), text) {
			t.Errorf("a rule asks for %q, which nothing here writes", text)
		}
	}
	if found < 4 {
		t.Errorf("only %d messages found in the rules", found)
	}
}

func read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
