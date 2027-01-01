package secret

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func logger(b *bytes.Buffer) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

func TestPasswordIsKept(t *testing.T) {
	file := filepath.Join(t.TempDir(), "admin")
	var log bytes.Buffer
	first := Password(t.Context(), file, "admin", logger(&log))
	if len(first) < 26 {
		t.Fatalf("a password of %d characters", len(first))
	}
	if again := Password(t.Context(), file, "admin", logger(&log)); again != first {
		t.Error("the second start has another password")
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the kept file: %v, %v; want 0600", info, err)
	}
	for _, damaged := range []string{"", first[:20], first + "\n", `a"b` + first} {
		if err := os.WriteFile(file, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Password(t.Context(), file, "admin", logger(&log)); got == damaged || !made(got) {
			t.Errorf("kept %q was used", damaged)
		}
	}
	if got := Password(t.Context(), filepath.Join(file, "no", "folder"), "admin", logger(&log)); !made(got) {
		t.Error("no password where none can be kept")
	}
	if strings.Contains(log.String(), first) {
		t.Error("the log shows the password")
	}
}

func certificate(t *testing.T, log *bytes.Buffer) *Certificate {
	t.Helper()
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	return &Certificate{
		Mounted: at("upsd.pem"), ServeMounted: at("upsd-mounted.pem"), Kept: at("kept.pem"), ServeKept: at("upsd-selfsigned.pem"),
		Install: func(_ context.Context, path string, data []byte) error { return os.WriteFile(path, data, 0o640) },
		Log:     logger(log),
	}
}

func TestOwnCertificateIsKeptAndRenewed(t *testing.T) {
	var log bytes.Buffer
	c := certificate(t, &log)
	path, err := c.Provide(t.Context())
	if err != nil || path != c.ServeKept {
		t.Fatalf("Provide = %q, %v", path, err)
	}
	first, _ := os.ReadFile(path)
	if _, err := c.Provide(t.Context()); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(first, again) {
		t.Error("the second start has another certificate")
	}
	for age, keeps := range map[time.Duration]bool{ownValidity * 13 / 20: true, ownValidity * 7 / 10: false, ownValidity * 2: false} {
		old, err := selfSigned(time.Now().Add(-age))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.Kept, old, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Provide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if now, _ := os.ReadFile(path); bytes.Equal(now, old) != keeps {
			t.Errorf("after %v the certificate is kept: %v, want %v", age, !keeps, keeps)
		}
		if told := strings.Contains(log.String(), "so there is a new one"); told == keeps {
			t.Errorf("after %v a new one is told: %v, want %v", age, told, !keeps)
		}
		log.Reset()
	}
}

func TestPublicHasNoKey(t *testing.T) {
	data, err := selfSigned(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	certs, key := blocks(Public(data))
	if len(certs) != 1 || key != nil || bytes.Contains(Public(data), []byte("PRIVATE")) {
		t.Errorf("%d certificates and key %v, want one and none", len(certs), key != nil)
	}
}

func TestMountedCertificateWins(t *testing.T) {
	var log bytes.Buffer
	c := certificate(t, &log)
	if _, err := c.Provide(t.Context()); err != nil {
		t.Fatal(err)
	}
	mine, err := selfSigned(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Mounted, mine, 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := c.Provide(t.Context())
	if err != nil || path != c.ServeMounted {
		t.Fatalf("Provide = %q, %v", path, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, mine) {
		t.Error("upsd gets other bytes than the mounted ones")
	}
	if _, err := os.Stat(c.ServeKept); !os.IsNotExist(err) {
		t.Errorf("the image's own copy is still there: %v", err)
	}
	if err := c.WithdrawAll(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.ServeMounted); !os.IsNotExist(err) {
		t.Errorf("a start without TLS leaves the copy: %v", err)
	}
}

func TestMountedCertificateIsRefused(t *testing.T) {
	good, err := selfSigned(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, err := selfSigned(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	split := func(b []byte) (cert, key string) {
		i := bytes.Index(b, []byte("-----BEGIN PRIVATE KEY"))
		return string(b[:i]), string(b[i:])
	}
	cert, key := split(good)
	_, strange := split(other)
	for name, tt := range map[string]struct{ data, want string }{
		"empty":            {"", "no certificate"},
		"without key":      {cert, "no private key"},
		"without cert":     {key, "no certificate"},
		"a stranger's key": {cert + strange, "another certificate"},
		"a passphrase":     {cert + strings.ReplaceAll(key, "PRIVATE KEY", "ENCRYPTED PRIVATE KEY"), "passphrase"},
	} {
		var log bytes.Buffer
		c := certificate(t, &log)
		if err := os.WriteFile(c.Mounted, []byte(tt.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if path, err := c.Provide(t.Context()); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %q, %v; want a refusal with %q", name, path, err, tt.want)
		}
	}
	var log bytes.Buffer
	c := certificate(t, &log)
	if err := os.Mkdir(c.Mounted, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Provide(t.Context()); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Errorf("a folder: %v", err)
	}
}

func TestMountedLinkToNowhereIsTold(t *testing.T) {
	var log bytes.Buffer
	c := certificate(t, &log)
	if err := os.Symlink(c.Mounted+".gone", c.Mounted); err != nil {
		t.Fatal(err)
	}
	if path, err := c.Provide(t.Context()); err != nil || path != c.ServeKept {
		t.Errorf("Provide = %q, %v; want the image's own", path, err)
	}
	if !strings.Contains(log.String(), "leads nowhere") {
		t.Errorf("the log says nothing of the link: %s", log.String())
	}
}
