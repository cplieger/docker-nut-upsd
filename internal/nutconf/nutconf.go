// Package nutconf writes NUT's configuration.
package nutconf

import (
	"fmt"
	"strings"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

// Input is what the four files are made of.
type Input struct {
	*settings.Settings
	// Admin and Local are the passwords of the admin account and of the image's
	// own upsmon.
	Admin, Local string
	// Certificate is the PEM upsd serves, empty without TLS.
	Certificate string
	// ShutdownCommand is what upsmon runs when the battery is critical, and
	// NotifyCommand what it runs for each event.
	ShutdownCommand, NotifyCommand string
	// PowerdownFlag is the file upsmon writes when it shuts the host down.
	PowerdownFlag string
	// OwnUsers and OwnMonitor say that the operator mounted upsd.users or
	// upsmon.conf. The half the image still writes then uses the API account,
	// because the other half cannot know the image's own one.
	OwnUsers, OwnMonitor bool
}

func (in *Input) local() bool { return !in.OwnUsers && !in.OwnMonitor }

// UPS is ups.conf.
func (in *Input) UPS() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n    desc = \"%s\"\n    driver = %s\n    port = %s\n", in.UPSName, in.UPSDesc, in.UPSDriver, in.UPSPort)
	// Any other driver ends on a flag it does not know.
	if in.UPSDriver == "usbhid-ups" {
		b.WriteString("    pollonly\n")
	}
	if on(in.LowPercent) || on(in.LowRuntime) {
		b.WriteString("    ignorelb\n")
		if in.LowPercent != nil {
			fmt.Fprintf(&b, "    override.battery.charge.low = %d\n", *in.LowPercent)
		}
		if in.LowRuntime != nil {
			fmt.Fprintf(&b, "    override.battery.runtime.low = %d\n", *in.LowRuntime)
		}
	}
	return b.String()
}

func on(threshold *int) bool { return threshold != nil && *threshold > 0 }

// Upsd is upsd.conf.
func (in *Input) Upsd() string {
	conf := fmt.Sprintf("LISTEN %s %d\n", in.APIAddress, in.APIPort)
	if in.Certificate != "" {
		// Without the second line upsd takes TLS 1.0.
		conf += "CERTFILE " + in.Certificate + "\nDISABLE_WEAK_SSL true\n"
	}
	return conf
}

// Users is upsd.users.
func (in *Input) Users() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[admin]\n    password = \"%s\"\n    actions = set\n    actions = fsd\n    instcmds = all\n", in.Admin)
	role := "primary"
	if in.local() {
		fmt.Fprintf(&b, "\n[%s]\n    password = \"%s\"\n    upsmon primary\n", settings.LocalUser, in.Local)
		role = "secondary"
	}
	fmt.Fprintf(&b, "\n[%s]\n    password = \"%s\"\n    upsmon %s\n", in.APIUser, in.APIPassword.Value.Reveal(), role)
	return b.String()
}

// Monitor is upsmon.conf.
func (in *Input) Monitor() string {
	user, password := settings.LocalUser, in.Local
	if !in.local() {
		user, password = in.APIUser, in.APIPassword.Value.Reveal()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "MONITOR %s@%s 1 \"%s\" \"%s\" primary\n", in.UPSName, in.UpsdAddr(), user, password)
	fmt.Fprintf(&b, "SHUTDOWNCMD \"%s\"\nPOWERDOWNFLAG %s\nNOTIFYCMD %s\n", in.ShutdownCommand, in.PowerdownFlag, in.NotifyCommand)
	for _, line := range []struct {
		name  string
		value int
	}{
		{"POLLFREQ", in.PollFreq},
		{"POLLFREQALERT", in.PollFreqAlert},
		{"DEADTIME", in.DeadTime},
		{"FINALDELAY", in.FinalDelay},
		{"HOSTSYNC", in.HostSync},
		{"NOCOMMWARNTIME", in.NoCommWarnTime},
		{"RBWARNTIME", in.ReplaceBatteryWarnIn},
		{"OFFDURATION", 30},
		{"OBLBDURATION", 0},
		{"ALARMCRITICAL", 1},
	} {
		fmt.Fprintf(&b, "%s %d\n", line.name, line.value)
	}
	for event := range strings.FieldsSeq("ONLINE ONBATT LOWBATT FSD COMMOK COMMBAD SHUTDOWN REPLBATT NOPARENT OFF NOTOFF " +
		"BYPASS NOTBYPASS OVER NOTOVER CAL NOTCAL NOCOMM ALARM NOTALARM OTHER") {
		how := "SYSLOG+EXEC"
		// NUT writes these two with text the device sent, as it came.
		if event == "ALARM" || event == "OTHER" {
			how = "EXEC"
		}
		fmt.Fprintf(&b, "NOTIFYFLAG %s %s\n", event, how)
	}
	return b.String()
}
