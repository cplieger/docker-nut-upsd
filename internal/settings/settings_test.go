package settings

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func load(t *testing.T, env map[string]string) (*Settings, error) {
	t.Helper()
	return Load(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
}

func TestLoadRefuses(t *testing.T) {
	long := strings.Repeat("a", 511)
	for _, tt := range []struct{ name, value, want string }{
		{"UPS_NAME", "my ups", "letters"},
		{"UPS_NAME", "-ups", "dash"},
		{"UPS_NAME", "ups]", "letters"},
		{"UPS_NAME", long, "510"},
		{"UPS_DESC", `evil #pollonly = 1 x`, "#"},
		{"UPS_DESC", `a "quoted" one`, "#"},
		{"UPS_DESC", "two\nlines", "control"},
		{"UPS_DRIVER", "../sbin/init", "letters"},
		{"UPS_PORT", "auto x", "space"},
		{"API_USER", "admin", "uses itself"},
		{"API_USER", "local_upsmon", "uses itself"},
		{"API_PASSWORD", `with"quote`, "#"},
		{"API_PASSWORD", "with\x01control", "control"},
		{"API_PASSWORD", "ends in a line\n", "control"},
		{"API_PASSWORD", "ääää", "leaves out"},
		{"API_PASSWORD", long, "501"},
		{"ADMIN_PASSWORD", `with\backslash`, "#"},
		{"API_ADDRESS", "[::1]", "[ or ]"},
		{"API_PORT", "0", "from 1 to 65535"},
		{"API_PORT", "65536", "from 1 to 65535"},
		{"API_PORT", "+1", "whole number"},
		{"METRICS_PORT", "3493", "differ"},
		{"METRICS_PORT", "65536", "from 0 to 65535"},
		{"METRICS_ADDRESS", "a b", "space"},
		{"LOWBATT_PERCENT", "101", "from 0 to 100"},
		{"LOWBATT_RUNTIME", "-1", "whole number"},
		{"DEADTIME", "2147483648", "from 1 to 2147483647"},
		{"DEADTIME", "99999999999999999999", "whole number"},
		{"DEADTIME", "4", "POLLFREQ"},
		{"POLLFREQ", "0", "from 1"},
		{"COMMS_RECOVERY_TIMEOUT", "0", "from 1"},
		{"COMMS_WATCHDOG", "maybe", "true or false"},
		{"SHUTDOWN_ON_BATTERY_CRITICAL", "ture", "true or false"},
	} {
		s, err := load(t, map[string]string{tt.name: tt.value})
		if err == nil {
			t.Errorf("%s=%q was taken: %+v", tt.name, tt.value, s)
			continue
		}
		if !strings.HasPrefix(err.Error(), tt.name+" ") || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s=%q: %q, want the setting's name and %q", tt.name, tt.value, err, tt.want)
		}
		if len(tt.value) > 5 && strings.Contains(err.Error(), tt.value) && tt.name != "API_USER" {
			t.Errorf("%s: the error %q shows the value", tt.name, err)
		}
	}
}

func TestLoadTakes(t *testing.T) {
	s, err := load(t, map[string]string{
		"UPS_NAME": "ups\n", // an env file can leave a line ending
		"UPS_DESC": "Büro, 2. Stock (oben)", "UPS_DRIVER": "snmp-ups", "UPS_PORT": "192.0.2.5:161",
		"API_ADDRESS": "::", "API_PORT": "03493", "DEADTIME": "000000000000000015", "COMMS_CHECK_INTERVAL": "0",
		"METRICS_PORT": "0", "API_TLS": "Off", "SHUTDOWN_ON_BATTERY_CRITICAL": "YES", "LOWBATT_RUNTIME": "0", "API_PASSWORD": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.UPSName != "ups" || s.APIPort != 3493 || s.DeadTime != 15 || s.APITLS || !s.PowerOffHost || s.CommsCheck != 0 {
		t.Errorf("read %+v", s)
	}
	if s.LowPercent != nil || s.LowRuntime == nil || *s.LowRuntime != 0 {
		t.Errorf("thresholds %v and %v, want none and 0", s.LowPercent, s.LowRuntime)
	}
	if got := s.UpsdAddr(); got != "[::1]:3493" {
		t.Errorf("upsd is asked at %s, want loopback", got)
	}
	if s.MetricsAddress != "::" || NeedsUSB(s.UPSDriver, s.UPSPort) {
		t.Errorf("metrics at %q, want API_ADDRESS; a network driver needs no USB", s.MetricsAddress)
	}
	if s.APIPassword.Value.Reveal() != "secret" || s.AdminPassword.Value.Reveal() != "" {
		t.Error("an empty password is not the one that was left out")
	}
}

func TestNetworkDriverNeedsAnAddress(t *testing.T) {
	for _, port := range []string{"auto", "/dev/ttyUSB0"} {
		if _, err := load(t, map[string]string{"UPS_DRIVER": "snmp-ups", "UPS_PORT": port}); err == nil || !strings.HasPrefix(err.Error(), "UPS_PORT ") {
			t.Errorf("snmp-ups with %s: %v", port, err)
		}
	}
}

func TestNeedsUSB(t *testing.T) {
	for _, tt := range []struct {
		driver, port string
		want         bool
	}{
		{"usbhid-ups", "/dev/ttyUSB0", true}, // it ignores the port
		{"nutdrv_qx", "auto", true},
		{"nutdrv_qx", "/dev/bus/usb/001/002", true},
		{"nutdrv_qx", "/dev/ttyS0", false},
		{"apcupsd-ups", "192.0.2.5", false},
	} {
		if got := NeedsUSB(tt.driver, tt.port); got != tt.want {
			t.Errorf("%s at %s: %v, want %v", tt.driver, tt.port, got, tt.want)
		}
	}
}

func TestPasswordFromAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("from a file\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := load(t, map[string]string{"API_PASSWORD": "ignored-password", "API_PASSWORD_FILE": file})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.APIPassword; got.Value.Reveal() != "from a file" || got.Source != "API_PASSWORD_FILE" {
		t.Errorf("read %q from %s", got.Value.Reveal(), got.Source)
	}
	if err := os.WriteFile(file, []byte("two\nlines\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"two lines":  {"ADMIN_PASSWORD_FILE": file},
		"no file":    {"ADMIN_PASSWORD_FILE": file + ".absent", "ADMIN_PASSWORD": "never-this-one"},
		"blank name": {"ADMIN_PASSWORD_FILE": " "},
	} {
		if _, err := load(t, env); err == nil || !strings.Contains(err.Error(), "ADMIN_PASSWORD_FILE") {
			t.Errorf("%s: %v, want a refusal that names ADMIN_PASSWORD_FILE", name, err)
		}
	}
}

func TestWeak(t *testing.T) {
	for value, want := range map[string]int{"secret": 1, "twelve-chars": 0, "a phrase of words": 1, "a b": 2} {
		s, err := load(t, map[string]string{"API_PASSWORD": value})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.APIPassword.Weak(); len(got) != want {
			t.Errorf("%q is weak for %q, want %d reasons", value, got, want)
		}
	}
}

func TestWhere(t *testing.T) {
	env := map[string]string{"UPS_NAME": "rack", "API_ADDRESS": "192.0.2.7", "API_PASSWORD_FILE": "/no/such/file"}
	ups, addr, err := Where(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if ups != "rack" || addr != "192.0.2.7:3493" || err != nil {
		t.Errorf("Where = %s at %s, %v", ups, addr, err)
	}
}

// Every setting and every default stands in the table of docs/configuration.md,
// and the table has no other.
func TestSettingsAreDocumented(t *testing.T) {
	page, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]string{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([A-Z_]+)` \\| .* \\| (.*) \\|$").FindAllStringSubmatch(string(page), -1) {
		documented[m[1]] = strings.Trim(m[2], "`")
	}
	delete(documented, "ALLOWED_HOSTS") // the exporter's
	read := map[string]bool{}
	plain, err := Load(func(k string) (string, bool) { read[k] = true; return "", false })
	if err != nil {
		t.Fatal(err)
	}
	for name := range read {
		if _, ok := documented[name]; !ok {
			t.Errorf("%s is read and stands on no page", name)
		}
	}
	for name, value := range documented {
		if !read[name] {
			t.Errorf("%s is documented, and nothing reads it", name)
		}
		if value == "Unset" || value == "Random" || value == "Hardware default" || value == "$API_ADDRESS" {
			continue
		}
		set, err := load(t, map[string]string{name: value})
		if err != nil {
			t.Errorf("%s=%s, its documented default: %v", name, value, err)
		} else if !reflect.DeepEqual(set, plain) {
			t.Errorf("%s=%s is not the default", name, value)
		}
	}
}
