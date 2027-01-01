package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/settings"
)

func TestAnnounce(t *testing.T) {
	on := settings.Settings{
		APITLS: true, MetricsPort: 9199, CommsWatchdog: true, CommsCheck: 30 * time.Second, CommsTimeout: 90 * time.Second,
		PowerOffHost: true, DBusProbe: 5 * time.Minute,
	}
	tests := []struct {
		name   string
		change func(*settings.Settings)
		own    string
		want   []string
		absent []string
	}{
		{
			name: "everything on",
			want: []string{
				`level=info msg="no battery threshold overrides; using UPS hardware defaults" low_pct=unset low_rt=unset`,
				`level=info msg="host shutdown enabled via D-Bus on battery critical"`,
				`level=info msg="starting comms watchdog" interval=30s recovery_timeout=90s`,
				`level=info msg="starting D-Bus poweroff-path probe" interval=300s`,
			},
			absent: []string{"disabled"},
		},
		{
			name: "everything off",
			change: func(s *settings.Settings) {
				s.APITLS, s.MetricsPort, s.CommsWatchdog, s.PowerOffHost = false, 0, false, false
			},
			want: []string{
				`level=info msg="TLS disabled (API_TLS=false); upsd serves cleartext only"`,
				`level=info msg="host shutdown disabled; an FSD logs`,
				`level=info msg="metrics exporter disabled" metrics_port=0`,
				`level=info msg="comms watchdog disabled" watchdog=false interval=30s`,
			},
			absent: []string{"D-Bus"},
		},
		{
			name: "no interval",
			change: func(s *settings.Settings) {
				s.CommsCheck, s.DBusProbe = 0, 0
			},
			want: []string{
				`level=info msg="comms watchdog disabled" watchdog=true interval=0s`,
				`level=info msg="D-Bus poweroff-path probe disabled"`,
			},
			absent: []string{"starting"},
		},
		{
			name:   "an ups.conf of the operator's own",
			change: func(s *settings.Settings) { s.LowPercent = new(0) },
			own:    "ups.conf",
			absent: []string{"battery percentage", "battery runtime", "battery threshold"},
		},
		{
			name:   "an upsd.conf of the operator's own",
			own:    "upsd.conf",
			want:   []string{`level=info msg="mounted upsd.conf.user owns the TLS directives, and upsd serves the image's certificate only`},
			absent: []string{"cleartext"},
		},
		{
			name:   "an upsd.conf of the operator's own and no TLS",
			change: func(s *settings.Settings) { s.APITLS = false },
			own:    "upsd.conf",
			want:   []string{`level=info msg="API_TLS=false: no certificate provisioned; mounted upsd.conf.user owns the TLS directives"`},
			absent: []string{"cleartext"},
		},
		{
			name:   "an upsmon.conf of the operator's own",
			own:    "upsmon.conf",
			want:   []string{`level=info msg="mounted upsmon.conf.user owns SHUTDOWNCMD and POWERDOWNFLAG`, "path=" + powerdownFlag},
			absent: []string{"host shutdown"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := on
			if tt.change != nil {
				tt.change(&s)
			}
			var out bytes.Buffer
			announce(&s, map[string][]byte{tt.own: nil}, newLogger(&out))
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("no line %q in:\n%s", want, out.String())
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(out.String(), absent) {
					t.Errorf("%q in:\n%s", absent, out.String())
				}
			}
		})
	}
}

func TestAnnounceThresholds(t *testing.T) {
	tests := []struct {
		name             string
		percent, runtime *int
		want             string
	}{
		{"none", nil, nil, `level=info msg="no battery threshold overrides; using UPS hardware defaults" low_pct=unset low_rt=unset`},
		{"both off", new(0), new(0), `level=info msg="no battery threshold overrides; using UPS hardware defaults" low_pct=DISABLED low_rt=DISABLED`},
		{"both set", new(20), new(300), `level=info msg="battery thresholds overridden (ignorelb active)" low_pct=20 low_rt=300`},
		{"percent set", new(20), nil, `level=info msg="battery thresholds overridden (ignorelb active)" low_pct=20 low_rt=unset`},
		{"percent off", new(0), new(300), `level=warn msg="battery percentage threshold disabled; low battery uses the runtime threshold" low_pct=DISABLED low_rt=300`},
		{"runtime off", new(20), new(0), `level=warn msg="battery runtime threshold disabled; low battery uses the percentage threshold" low_pct=20 low_rt=DISABLED`},
		{"percent off alone", new(0), nil, `level=warn msg="battery percentage threshold disabled; it is the only threshold supplied`},
		{"runtime off alone", nil, new(0), `level=warn msg="battery runtime threshold disabled; it is the only threshold supplied`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			announceThresholds(tt.percent, tt.runtime, newLogger(&out))
			if got := out.String(); !strings.HasPrefix(got, tt.want) || strings.Count(got, "\n") != 1 {
				t.Errorf("got  %swant %s", got, tt.want)
			}
		})
	}
}
