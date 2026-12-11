package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/measure/v3"
)

const promqlRules = "alerts/promql.yaml"

func ruleExprs(t *testing.T, path string) map[string]string {
	t.Helper()
	rules := make(map[string]string)
	for _, r := range alertrules.Load(t, path) {
		rules[r.Alert] = r.Expr
	}
	return rules
}

// TestPromQLRules holds alerts/promql.yaml and its promtool cases to the
// registry run serves. The exporter serves no condition family, so Codes is nil.
func TestPromQLRules(t *testing.T) {
	alertrules.CheckPromQL(t, "alerts", alertrules.PromQL{
		Build: func(_ testing.TB, _ alertrules.ConditionRead) *measure.Registry {
			upsd := newFakeUpsd(t, "ups")
			exp := newExporter(upsdClient{addr: upsd.ln.Addr().String(), ups: "ups"}, wrapperState{dir: t.TempDir(), proc: "/proc"}, true)
			reg, err := buildRegistry(exp)
			if err != nil {
				t.Fatal(err)
			}
			return reg
		},
		Released: map[string]string{
			"NutUpsdDown":                  "",
			"NutUpsdOnBattery":             "",
			"NutUpsdLowBattery":            "",
			"NutUpsdCommsLost":             "",
			"NutUpsdHardwareFault":         "",
			"NutUpsdProtectionDegraded":    "",
			"NutUpsdProtectionUnavailable": "",
			"NutUpsdPowerOffPathBroken":    "",
		},
	})
}

var (
	labelMatcherRe = regexp.MustCompile(`\{[^}]*\}`)
	groupingRe     = regexp.MustCompile(`\b(by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)`)
	promRangeRe    = regexp.MustCompile(`\[[^\]]*\]`)
	identRe        = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
	selectorRe     = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\{([^}]*)\}`)
	matcherRe      = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
)

// promqlWords are the PromQL keywords and functions the shipped rules may use;
// every other identifier in an expression is a series name.
var promqlWords = []string{
	"and", "or", "unless", "on", "ignoring", "group_left", "group_right", "by", "without", "bool", "offset",
	"sum", "min", "max", "avg", "count", "absent", "time", "rate", "increase", "changes", "resets",
	"min_over_time", "max_over_time", "avg_over_time", "sum_over_time", "count_over_time",
	"last_over_time", "present_over_time", "absent_over_time",
}

func seriesNames(expr string) []string {
	expr = labelMatcherRe.ReplaceAllString(expr, " ")
	expr = groupingRe.ReplaceAllString(expr, " ")
	expr = promRangeRe.ReplaceAllString(expr, " ")
	var names []string
	for _, word := range identRe.FindAllString(expr, -1) {
		if !slices.Contains(promqlWords, word) && !slices.Contains(names, word) {
			names = append(names, word)
		}
	}
	return names
}

// exportedSeries builds the exporter the way run does and reads it over a
// UPS that reports every flag and variable, with every wrapper state file
// written, so every family has its samples. It returns each family's label
// values by label name.
func exportedSeries(t *testing.T) map[string]map[string][]string {
	t.Helper()
	upsd := newFakeUpsd(t, "ups")
	vars := [][2]string{{"ups.status", strings.Join(statusFlags[:len(statusFlags)-1], " ")}}
	for _, v := range upsVariables {
		vars = append(vars, [2]string{v.nut, "1"})
	}
	upsd.set(vars, "")
	dir := t.TempDir()
	for name, value := range map[string]string{driverRestartsFile: "1", poweroffPathFile: "1", upsmonPIDFile: "1"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exp := newExporter(upsdClient{addr: upsd.ln.Addr().String(), ups: "ups"}, wrapperState{dir: dir, proc: "/proc"}, true)
	families := make(map[string]map[string][]string)
	for key := range gather(t, exp) {
		name, labels, _ := strings.Cut(key, "|")
		if families[name] == nil {
			families[name] = make(map[string][]string)
		}
		if labels != "" {
			// ups_status is the one labelled family; its label is flag.
			families[name]["flag"] = append(families[name]["flag"], labels)
		}
	}
	return families
}

// TestPromQLRulesMatchServedLabelValues fails when a shipped PromQL rule reads
// none of the exporter's series, up or build_info, or matches a flag the
// exporter never serves. CheckPromQL checks neither: it reports per selector,
// so a rule with none passes, and it holds label names to the page, not their
// values.
func TestPromQLRulesMatchServedLabelValues(t *testing.T) {
	exported := exportedSeries(t)
	served := func(name string) bool {
		_, ok := exported[name]
		return ok || name == "up" || name == metricPrefix+"_build_info"
	}
	for alert, expr := range ruleExprs(t, promqlRules) {
		if !slices.ContainsFunc(seriesNames(expr), served) {
			t.Errorf("%s reads no served series: %s", alert, expr)
		}
		for _, problem := range selectorProblems(expr, exported, []string{"job", "instance"}) {
			t.Errorf("%s %s", alert, problem)
		}
	}
}

// selectorProblems lists each label matcher in expr that names a label the
// exporter does not set on that series, or a value it never serves there. A
// matcher on a scrape label, or one whose value is a dashboard variable, is
// not checked.
func selectorProblems(expr string, exported map[string]map[string][]string, scrapeLabels []string) []string {
	var problems []string
	for _, sel := range selectorRe.FindAllStringSubmatch(expr, -1) {
		labels, ok := exported[sel[1]]
		if !ok {
			continue
		}
		for _, m := range matcherRe.FindAllStringSubmatch(sel[2], -1) {
			values, known := labels[m[1]]
			if !known {
				if !slices.Contains(scrapeLabels, m[1]) {
					problems = append(problems, fmt.Sprintf("matches label %s on %s, which the exporter does not set", m[1], sel[1]))
				}
				continue
			}
			for want := range strings.SplitSeq(m[3], "|") {
				if !strings.HasPrefix(want, "$") && !slices.Contains(values, want) {
					problems = append(problems, fmt.Sprintf("matches %s=%q on %s, which the exporter never serves", m[1], want, sel[1]))
				}
			}
		}
	}
	return problems
}

// TestNutUpsdDownHasBothArms keeps both arms of the down rule: up == 0 for a
// target that fails its scrape, absent for one that is gone.
func TestNutUpsdDownHasBothArms(t *testing.T) {
	expr, ok := ruleExprs(t, promqlRules)["NutUpsdDown"]
	if !ok {
		t.Fatal("alerts/promql.yaml has no NutUpsdDown")
	}
	const want = `up{job="nut-upsd"} == 0 or absent(up{job="nut-upsd"})`
	if expr != want {
		t.Errorf("NutUpsdDown = %q, want %q", expr, want)
	}
}
