package main

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"strings"
)

// notify is upsmon's NOTIFYCMD: one log line for an event. upsmon gives the
// event's type and the UPS in the environment and its own sentence as the
// argument, which can hold what the device said.
func notify(w io.Writer, getenv func(string) string, args []string) int {
	event := cmp.Or(getenv("NOTIFYTYPE"), "unknown")
	level := slog.LevelWarn
	switch {
	case event == "ONLINE", event == "COMMOK", strings.HasPrefix(event, "NOT"):
		level = slog.LevelInfo
	case event == "FSD", event == "SHUTDOWN":
		level = slog.LevelError
	}
	ups, _, _ := strings.Cut(getenv("UPSNAME"), "@")
	newLogger(w).Log(context.Background(), level, "UPS event", "event", event, "ups", cmp.Or(ups, "upsmon"), "detail", strings.Join(args, " "))
	return 0
}
