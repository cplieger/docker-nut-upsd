// Package settings reads the image's environment variables and refuses what
// NUT would misread.
package settings

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/cplieger/go/core/envx"
	"github.com/cplieger/go/core/masked"
)

// Settings are the judged settings of one start.
type Settings struct {
	UPSName, UPSDesc, UPSDriver, UPSPort string

	APIUser     string
	APIPassword Password
	// AdminPassword is empty when the image makes one itself.
	AdminPassword Password
	APIAddress    string
	APIPort       int
	APITLS        bool

	MetricsAddress string
	MetricsPort    int // 0 starts no exporter

	// LowPercent and LowRuntime are nil while the UPS itself says when its
	// battery is low, and 0 turns that threshold off.
	LowPercent, LowRuntime *int

	PollFreq, PollFreqAlert, DeadTime, FinalDelay  int
	HostSync, NoCommWarnTime, ReplaceBatteryWarnIn int

	CommsWatchdog            bool
	CommsCheck, CommsTimeout time.Duration
	FastRetries, Backoff     int

	PowerOffHost bool
	DBusProbe    time.Duration
}

// Password is a secret and the variable it came from.
type Password struct {
	Value  masked.Secret
	Source string
}

// Load reads the settings through lookup, os.LookupEnv in production. Its error
// names the setting and what it takes, never the value, which can be a password
// in the wrong variable.
func Load(lookup func(string) (string, bool)) (*Settings, error) {
	r := reader{env: envx.Source{Lookup: lookup}}
	s := &Settings{
		UPSName:   r.text("UPS_NAME", "ups", identifier...),
		UPSDesc:   r.text("UPS_DESC", "My UPS", quotable...),
		UPSDriver: r.text("UPS_DRIVER", "usbhid-ups", identifier...),
		UPSPort:   r.text("UPS_PORT", "auto", bareWord...),

		APIUser:       r.text("API_USER", "monuser", identifier...),
		APIPassword:   r.password(envx.K("API_PASSWORD"), "secret"),
		AdminPassword: r.password(envx.K("ADMIN_PASSWORD"), ""),
		APIAddress:    r.text("API_ADDRESS", "0.0.0.0", append(bareWord, noBrackets)...),
		APIPort:       r.whole("API_PORT", 3493, 1, maxPort),
		APITLS:        r.yes("API_TLS", true),

		LowPercent: r.optional("LOWBATT_PERCENT", 100),
		LowRuntime: r.optional("LOWBATT_RUNTIME", maxInt),

		// NUT's own defaults, stated so a new version of NUT cannot move them.
		PollFreq:             r.whole("POLLFREQ", 5, 1, maxInt),
		PollFreqAlert:        r.whole("POLLFREQALERT", 5, 1, maxInt),
		DeadTime:             r.whole("DEADTIME", 15, 1, maxInt),
		FinalDelay:           r.whole("FINALDELAY", 5, 0, maxInt),
		HostSync:             r.whole("HOSTSYNC", 15, 0, maxInt),
		NoCommWarnTime:       r.whole("NOCOMMWARNTIME", 300, 0, maxInt),
		ReplaceBatteryWarnIn: r.whole("RBWARNTIME", 43200, 0, maxInt),

		CommsWatchdog: r.yes("COMMS_WATCHDOG", true),
		CommsCheck:    r.seconds("COMMS_CHECK_INTERVAL", 15, 0),
		CommsTimeout:  r.seconds("COMMS_RECOVERY_TIMEOUT", 90, 1),
		FastRetries:   r.whole("COMMS_FAST_RETRIES", 3, 1, maxInt),
		Backoff:       r.whole("COMMS_BACKOFF_FACTOR", 5, 1, maxInt),

		PowerOffHost: r.yes("SHUTDOWN_ON_BATTERY_CRITICAL", false),
		DBusProbe:    r.seconds("DBUS_PROBE_INTERVAL", 300, 0),
	}
	s.MetricsAddress = r.text("METRICS_ADDRESS", s.APIAddress, noControl, noSpace, noBrackets)
	s.MetricsPort = r.whole("METRICS_PORT", 9199, 0, maxPort)
	if r.err == nil {
		r.err = s.judge()
	}
	if r.err != nil {
		return nil, r.err
	}
	return s, nil
}

// judge refuses settings that are wrong only together.
func (s *Settings) judge() error {
	switch {
	case s.DeadTime < max(s.PollFreq, s.PollFreqAlert):
		// upsmon calls an on-battery UPS critical as soon as one poll is late,
		// which powers the host off during a short mains dip.
		return errors.New("DEADTIME must be at least the larger of POLLFREQ and POLLFREQALERT")
	case transportOf(s.UPSDriver) == network && (s.UPSPort == "auto" || strings.HasPrefix(s.UPSPort, "/dev/")):
		return errors.New("UPS_PORT must be host or host:port for a network driver")
	case s.MetricsPort == s.APIPort:
		return errors.New("METRICS_PORT must differ from API_PORT")
	case s.APIUser == "admin" || s.APIUser == LocalUser:
		return fmt.Errorf("API_USER must not be %s, a name the image uses itself", s.APIUser)
	}
	return nil
}

// LocalUser is the account of the image's own upsmon.
const LocalUser = "local_upsmon"

// UpsdAddr is where the image's own programs reach upsd: at the address it
// listens on, or over loopback when it listens on every one.
func (s *Settings) UpsdAddr() string { return upsdAddr(s.APIAddress, s.APIPort) }

func upsdAddr(host string, port int) string {
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// Where reads only which UPS to ask for and at what address, for the
// healthcheck.
func Where(lookup func(string) (string, bool)) (ups, addr string, err error) {
	r := reader{env: envx.Source{Lookup: lookup}}
	ups = r.text("UPS_NAME", "ups", identifier...)
	addr = upsdAddr(r.text("API_ADDRESS", "0.0.0.0", append(bareWord, noBrackets)...), r.whole("API_PORT", 3493, 1, maxPort))
	return ups, addr, r.err
}

type transport int

const (
	other transport = iota // serial or both, and the port says which
	usb
	network
)

// transportOf is how a driver reaches its UPS, by the lists of NUT 2.8.5's
// drivers/Makefile.am.
func transportOf(driver string) transport {
	switch driver {
	case "snmp-ups", "apcupsd-ups":
		return network
	case "usbhid-ups", "blazer_usb", "tripplite_usb", "bcmxcp_usb", "richcomm_usb", "riello_usb", "powervar_cx_usb", "nutdrv_atcl_usb":
		return usb
	}
	return other
}

// NeedsUSB reports whether driver opens a device under /dev/bus/usb for port.
func NeedsUSB(driver, port string) bool {
	t := transportOf(driver)
	return t == usb || t == other && (port == "auto" || strings.HasPrefix(port, "/dev/bus/usb/"))
}

const (
	maxPort = 65535
	// maxInt is what NUT's atoi takes. Above it DEADTIME turns negative, and
	// every UPS counts as lost.
	maxInt = 1<<31 - 1
)

// reader reads settings one by one and keeps the first fault.
type reader struct {
	env envx.Source
	err error
}

func (r *reader) refuse(name, what string) {
	if r.err == nil {
		r.err = errors.New(name + " " + what)
	}
}

// value is the variable without the line ending an env file can leave.
func (r *reader) value(name string) string {
	v, _ := r.env.Lookup(name)
	return strings.TrimRight(v, "\n")
}

func (r *reader) text(name, fallback string, checks ...check) string {
	v := r.value(name)
	if v == "" {
		v = fallback
	}
	r.check(name, v, checks)
	return v
}

func (r *reader) check(name, v string, checks []check) {
	for _, c := range checks {
		if c.bad(v) {
			r.refuse(name, c.what)
			return
		}
	}
}

func (r *reader) whole(name string, fallback, least, most int) int {
	v := r.value(name)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || strings.Trim(v, "0123456789") != "" || n < least || n > most {
		r.refuse(name, fmt.Sprintf("must be a whole number from %d to %d", least, most))
		return fallback
	}
	return n
}

func (r *reader) seconds(name string, fallback, least int) time.Duration {
	return time.Duration(r.whole(name, fallback, least, maxInt)) * time.Second
}

func (r *reader) optional(name string, most int) *int {
	if r.value(name) == "" {
		return nil
	}
	n := r.whole(name, 0, 0, most)
	return &n
}

func (r *reader) yes(name string, fallback bool) bool {
	switch strings.ToLower(r.value(name)) {
	case "":
		return fallback
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	// A switch for the host's power is never guessed.
	r.refuse(name, "must be true or false")
	return fallback
}

// password reads key, or the file its _FILE form names, which then decides
// alone. A client has to send the same bytes, so nothing is trimmed.
func (r *reader) password(key envx.Key, fallback string) Password {
	name := key.String()
	if _, file := r.env.Lookup(name + "_FILE"); !file {
		if v, _ := r.env.Lookup(name); v == "" {
			return Password{Value: masked.NewSecret(fallback), Source: name}
		}
	}
	secret, source, err := r.env.SecretWithSource(key)
	if err != nil {
		if r.err == nil {
			r.err = err
		}
		return Password{}
	}
	if source == envx.SecretSourceFile {
		name += "_FILE"
	}
	r.check(name, secret.Reveal(), password)
	return Password{Value: secret, Source: name}
}

// A check refuses values that end a word, a line or a section of NUT's files.
type check struct {
	what string
	bad  func(string) bool
}

func holds(chars string) func(string) bool {
	return func(v string) bool { return strings.ContainsAny(v, chars) }
}

var (
	noControl = check{"must hold no control character", func(v string) bool {
		return strings.ContainsFunc(v, func(c rune) bool { return c < ' ' || c == 0x7f })
	}}
	noSpace    = check{"must hold no space", holds(" \t\n\v\f\r")}
	noBrackets = check{"must hold no [ or ]", holds("[]")}

	// NUT ends the quoted value at a #, a " or a \, and reads the rest as
	// directives of its own.
	quotable = []check{noControl, {`must hold no ", \ or #`, holds("\"\\#")}}
	bareWord = append(quotable[:2:2], noSpace)

	password = append(quotable[:2:2],
		check{"must hold more than characters NUT leaves out", func(v string) bool { return nutWord(v) == "" }},
		check{"must have at most 501 characters, the most a NUT client sends", func(v string) bool { return len(v) > 501 }})

	identifier = []check{
		noControl,
		{"must hold only letters, digits, _ and -", func(v string) bool {
			return strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != ""
		}},
		// upsc and upsdrvctl would read the name as an option.
		{"must not begin with a dash", func(v string) bool { return strings.HasPrefix(v, "-") }},
		// NUT cuts a word at 512 bytes, and a section's name has two brackets.
		{"must have at most 510 characters", func(v string) bool { return len(v) > 510 }},
	}
)

// nutWord is what upsd keeps of a word: printable ASCII.
func nutWord(v string) string {
	return strings.Map(func(c rune) rune {
		if c < ' ' || c > '~' {
			return -1
		}
		return c
	}, v)
}

// minPassword is the length under which a password is called weak.
const minPassword = 12

// Weak says what is wrong with a password that works, for the log.
func (p Password) Weak() (faults []string) {
	v := p.Value.Reveal()
	if len(nutWord(v)) < minPassword {
		faults = append(faults, fmt.Sprintf("has fewer than %d characters", minPassword))
	}
	if noSpace.bad(v) {
		faults = append(faults, "holds a space, and a NUT client that sends it without quotes cannot log in")
	}
	return faults
}
