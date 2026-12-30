// Package secret makes and keeps what the image holds in secret by itself: the
// passwords of two NUT accounts and the certificate upsd serves.
package secret

import (
	"context"
	"crypto/rand"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/cplieger/go/core/filesafe"
)

// Password answers the password kept in file, or makes one and keeps it there,
// so a restart of the container does not change it. what names it in the log.
func Password(ctx context.Context, file, what string, log *slog.Logger) string {
	kept, err := filesafe.ReadBounded(ctx, file, 1024)
	if err == nil && made(string(kept)) {
		log.Info("reusing the kept password", "account", what, "path", file)
		return string(kept)
	}
	if err == nil {
		log.Warn("the kept password is not one this image made, so it is made anew", "account", what, "path", file)
	}
	password := rand.Text()
	if _, err := filesafe.WriteFile(ctx, file, []byte(password), filesafe.WithMode(0o600)); err != nil {
		log.Warn("cannot keep the new password, so the next start makes another", "account", what, "path", file, "err", err.Error())
		return password
	}
	log.Info("made a password, kept until the container is recreated", "account", what, "path", file)
	return password
}

// made reports whether v has the form of rand.Text.
func made(v string) bool {
	return len(v) >= 26 && strings.Trim(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

// Withdraw removes a file that this start does not use, such as the password of
// an account the operator's own list has not.
func Withdraw(file string) (was bool, err error) {
	if _, err := os.Lstat(filepath.Clean(file)); os.IsNotExist(err) {
		return false, nil
	}
	return true, os.Remove(file)
}
