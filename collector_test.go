package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
)

func testExporter(t *testing.T, upsd *fakeUpsd) *exporter {
	t.Helper()
	return exporterAt(upsd.ln.Addr().String(), &leadState{}, false)
}

// The flag names are NUT's ups.status words (docs/new-drivers.txt "Status
// data"), plus ALARM and ECO, which upsmon reads (clients/upsmon.c).
var nutFlags = []string{
	"OL", "OB", "LB", "HB", "RB", "CHRG", "DISCHRG", "BYPASS", "CAL", "OFF",
	"OVER", "TRIM", "BOOST", "FSD", "ALARM", "ECO",
}

func TestEveryStatusFlagMapsToItsSeries(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	exp := testExporter(t, upsd)
	for _, flag := range nutFlags {
		t.Run(flag, func(t *testing.T) {
			upsd.set([][2]string{{"ups.status", flag}}, "")
			got := gather(t, exp)
			for _, other := range append(nutFlags, "OTHER") {
				want := 0.0
				if other == flag {
					want = 1
				}
				v, ok := got["nut_upsd_ups_status|"+other]
				if !ok || v != want {
					t.Errorf("ups.status %q: nut_upsd_ups_status{flag=%q} = %v (present %v), want %v", flag, other, v, ok, want)
				}
			}
		})
	}
	t.Run("several flags and an unknown word", func(t *testing.T) {
		upsd.set([][2]string{{"ups.status", "ALARM OB DISCHRG LB WEIRD"}}, "")
		got := gather(t, exp)
		for flag, want := range map[string]float64{"ALARM": 1, "OB": 1, "DISCHRG": 1, "LB": 1, "OTHER": 1, "OL": 0, "CHRG": 0} {
			if v := got["nut_upsd_ups_status|"+flag]; v != want {
				t.Errorf("nut_upsd_ups_status{flag=%q} = %v, want %v", flag, v, want)
			}
		}
	})
}

func TestEveryVariableMapsToItsSeries(t *testing.T) {
	// Each NUT variable (docs/nut-names.txt) with the series that serves it in
	// base units: NUT's percentages become ratios.
	cases := []struct {
		nut, value, series string
		want               float64
	}{
		{"battery.charge", "87", "nut_upsd_battery_charge_ratio", 0.87},
		{"battery.charge.low", "10", "nut_upsd_battery_charge_low_ratio", 0.10},
		{"battery.runtime", "1260", "nut_upsd_battery_runtime_seconds", 1260},
		{"battery.runtime.low", "120", "nut_upsd_battery_runtime_low_seconds", 120},
		{"battery.voltage", "27.3", "nut_upsd_battery_voltage_volts", 27.3},
		{"battery.temperature", "31.5", "nut_upsd_battery_temperature_celsius", 31.5},
		{"input.voltage", "231.0", "nut_upsd_input_voltage_volts", 231},
		{"input.frequency", "50.1", "nut_upsd_input_frequency_hertz", 50.1},
		{"output.voltage", "230.0", "nut_upsd_output_voltage_volts", 230},
		{"output.frequency", "49.9", "nut_upsd_output_frequency_hertz", 49.9},
		{"ups.load", "23", "nut_upsd_ups_load_ratio", 0.23},
		{"ups.realpower", "184", "nut_upsd_ups_realpower_watts", 184},
		{"ups.realpower.nominal", "900", "nut_upsd_ups_realpower_nominal_watts", 900},
		{"ups.power", "210", "nut_upsd_ups_power_voltamperes", 210},
		{"ups.power.nominal", "1500", "nut_upsd_ups_power_nominal_voltamperes", 1500},
		{"ups.temperature", "35", "nut_upsd_ups_temperature_celsius", 35},
	}
	vars := [][2]string{{"ups.status", "OL"}, {"ups.mfr", "Example"}}
	for _, c := range cases {
		vars = append(vars, [2]string{c.nut, c.value})
	}
	upsd := newFakeUpsd(t, "ups")
	upsd.set(vars, "")
	got := gather(t, testExporter(t, upsd))
	for _, c := range cases {
		v, ok := got[c.series]
		if !ok || math.Abs(v-c.want) > 1e-9 {
			t.Errorf("%s=%s: %s = %v (present %v), want %v", c.nut, c.value, c.series, v, ok, c.want)
		}
	}
	if len(cases) != len(upsVariables) {
		t.Errorf("the exporter serves %d variables, this test checks %d", len(upsVariables), len(cases))
	}

	t.Run("a variable the UPS does not report has no series", func(t *testing.T) {
		upsd.set([][2]string{{"ups.status", "OL"}, {"battery.charge", "not a number"}}, "")
		got := gather(t, testExporter(t, upsd))
		for _, name := range []string{"nut_upsd_battery_charge_ratio", "nut_upsd_ups_load_ratio"} {
			if _, ok := got[name]; ok {
				t.Errorf("%s is served with no numeric value from upsd", name)
			}
		}
	})
}

func TestStaleDataServesNoUPSState(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set(nil, "DATA-STALE")
	got := gather(t, testExporter(t, upsd))
	if got["nut_upsd_upsd_up"] != 1 || got["nut_upsd_ups_data_fresh"] != 0 {
		t.Errorf("stale data: upsd_up=%v ups_data_fresh=%v, want 1 and 0", got["nut_upsd_upsd_up"], got["nut_upsd_ups_data_fresh"])
	}
	if _, ok := got["nut_upsd_ups_status|OL"]; ok {
		t.Error("stale data still serves ups_status")
	}
	// The client closes after LOGOUT without waiting for the reply, so the fake
	// may read it after gather returns.
	deadline := time.Now().Add(5 * time.Second)
	reqs := upsd.requests()
	for len(reqs) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		reqs = upsd.requests()
	}
	if len(reqs) != 2 || reqs[0] != "LIST VAR ups" || reqs[1] != "LOGOUT" {
		t.Errorf("upsd saw %q, want LIST VAR ups then LOGOUT", reqs)
	}
}

func TestFailedReadAfterFreshServesNoUPSState(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	exp := testExporter(t, upsd)
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	if got := gather(t, exp); got["nut_upsd_ups_status|OL"] != 1 {
		t.Fatalf("fresh data: ups_status{flag=\"OL\"} = %v, want 1", got["nut_upsd_ups_status|OL"])
	}
	upsd.set(nil, "DATA-STALE")
	got := gather(t, exp)
	if got["nut_upsd_upsd_up"] != 1 || got["nut_upsd_ups_data_fresh"] != 0 {
		t.Errorf("stale after fresh: upsd_up=%v ups_data_fresh=%v, want 1 and 0", got["nut_upsd_upsd_up"], got["nut_upsd_ups_data_fresh"])
	}
	if _, ok := got["nut_upsd_ups_status|OL"]; ok {
		t.Error("stale after fresh still serves the fresh run's ups_status")
	}
}

func TestUnreachableUpsd(t *testing.T) {
	ln := newFakeUpsd(t, "ups").ln
	addr := ln.Addr().String()
	_ = ln.Close()
	exp := exporterAt(addr, &leadState{}, false)
	got := gather(t, exp)
	if got["nut_upsd_upsd_up"] != 0 || got["nut_upsd_ups_data_fresh"] != 0 {
		t.Errorf("closed port: upsd_up=%v ups_data_fresh=%v, want 0 and 0", got["nut_upsd_upsd_up"], got["nut_upsd_ups_data_fresh"])
	}
}

func TestFreshDataIsFresh(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	upsd.set([][2]string{{"ups.status", "OL"}}, "")
	got := gather(t, testExporter(t, upsd))
	if got["nut_upsd_upsd_up"] != 1 || got["nut_upsd_ups_data_fresh"] != 1 {
		t.Errorf("fresh data: upsd_up=%v ups_data_fresh=%v, want 1 and 1", got["nut_upsd_upsd_up"], got["nut_upsd_ups_data_fresh"])
	}
}

func writeState(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSeriesOfTheLeadingProgram(t *testing.T) {
	upsd := newFakeUpsd(t, "ups")
	state := &leadState{}
	exp := exporterAt(upsd.ln.Addr().String(), state, true)
	got := gather(t, exp)
	if v, ok := got["nut_upsd_driver_restarts_total"]; !ok || v != 0 {
		t.Errorf("driver_restarts_total before any word = %v (present %v), want 0", v, ok)
	}
	if got["nut_upsd_host_poweroff_enabled"] != 1 {
		t.Error("host_poweroff_enabled is not 1 with -host-poweroff")
	}
	for _, name := range []string{"nut_upsd_upsmon_parent_alive", "nut_upsd_poweroff_path_ok", "nut_upsd_poweroff_path_probe_timestamp_seconds"} {
		if v, ok := got[name]; ok {
			t.Errorf("%s = %v before anybody knows, want no series", name, v)
		}
	}

	yes, no := true, false
	state.last.Store(&lead.State{DriverRestarts: 3, Upsmon: &yes, PowerOffPath: &no, PowerOffAsked: time.Unix(1_800_000_000, 0)})
	got = gather(t, exp)
	for name, want := range map[string]float64{
		"nut_upsd_driver_restarts_total": 3, "nut_upsd_upsmon_parent_alive": 1,
		"nut_upsd_poweroff_path_ok": 0, "nut_upsd_poweroff_path_probe_timestamp_seconds": 1_800_000_000,
	} {
		if v, ok := got[name]; !ok || v != want {
			t.Errorf("%s = %v (present %v), want %v", name, v, ok, want)
		}
	}
	if v := gather(t, exporterAt(upsd.ln.Addr().String(), state, false))["nut_upsd_host_poweroff_enabled"]; v != 0 {
		t.Errorf("host_poweroff_enabled without -host-poweroff = %v, want 0", v)
	}
}
