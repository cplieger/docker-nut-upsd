package nutconf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

// The files under testdata are what the image's former shell scripts wrote for
// the same settings, so this pins that NUT reads what it always read.
func TestFilesAreTheScripts(t *testing.T) {
	own := func(in *Input) { in.ShutdownCommand = "/usr/local/bin/nut-shutdown-noop.sh" }
	for name, tt := range map[string]struct {
		env    map[string]string
		change func(*Input)
	}{
		"defaults":            {},
		"thresholds":          {env: map[string]string{"LOWBATT_PERCENT": "20", "LOWBATT_RUNTIME": "300"}},
		"one-threshold-off":   {env: map[string]string{"LOWBATT_PERCENT": "0", "LOWBATT_RUNTIME": "300"}},
		"both-thresholds-off": {env: map[string]string{"LOWBATT_PERCENT": "0", "LOWBATT_RUNTIME": "0"}},
		"serial-ipv6-no-tls": {
			env: map[string]string{
				"UPS_NAME": "rack-1", "UPS_DESC": "Büro, 2. Stock", "UPS_DRIVER": "apcsmart", "UPS_PORT": "/dev/ttyUSB0",
				"API_ADDRESS": "::1", "API_PORT": "13493",
			},
			change: func(in *Input) { in.Certificate = "" },
		},
		"timings-poweroff": {
			env: map[string]string{
				"POLLFREQ": "10", "POLLFREQALERT": "3", "DEADTIME": "30", "FINALDELAY": "0", "HOSTSYNC": "0",
				"NOCOMMWARNTIME": "0", "RBWARNTIME": "60", "API_ADDRESS": "::",
			},
			change: func(in *Input) { in.ShutdownCommand = "/usr/local/bin/nut-shutdown.sh" },
		},
		"own-users": {
			env:    map[string]string{"API_USER": "ha", "API_PASSWORD": "a pass with spaces"},
			change: func(in *Input) { in.OwnUsers = true },
		},
		"own-monitor": {
			env:    map[string]string{"API_USER": "ha", "API_PASSWORD": "longer-password"},
			change: func(in *Input) { in.OwnMonitor = true },
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := settings.Load(func(k string) (string, bool) { v, ok := tt.env[k]; return v, ok })
			if err != nil {
				t.Fatal(err)
			}
			in := &Input{
				Settings: s, Admin: "admin-pass-1234", Local: "local-pass-1234", Certificate: "/etc/nut/upsd-selfsigned.pem",
				NotifyCommand: "/usr/local/bin/nut-notify.sh", PowerdownFlag: "/var/run/nut-secrets/killpower",
			}
			own(in)
			if tt.change != nil {
				tt.change(in)
			}
			for file, got := range map[string]string{
				"ups.conf": in.UPS(), "upsd.conf": in.Upsd(), "upsd.users": in.Users(), "upsmon.conf": in.Monitor(),
			} {
				want, err := os.ReadFile(filepath.Join("testdata", name, file))
				if err != nil {
					t.Fatal(err)
				}
				if got != string(want) {
					t.Errorf("%s:\n%s\nwant:\n%s", file, got, want)
				}
			}
		})
	}
}
