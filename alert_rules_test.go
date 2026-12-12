package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/VictoriaMetrics/metricsql"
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
	matcherRe      = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*(?:"([^"]*)"|'([^']*)'|` + "`([^`]*)`)")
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

// ruleFilter is one label filter of a shipped PromQL rule, on the series its
// selector names.
type ruleFilter struct {
	alert, series string
	metricsql.LabelFilter
}

func ruleFilters(t *testing.T) []ruleFilter {
	t.Helper()
	var filters []ruleFilter
	for alert, expr := range ruleExprs(t, promqlRules) {
		e, err := metricsql.Parse(expr)
		if err != nil {
			t.Fatalf("%s does not parse: %v", alert, err)
		}
		metricsql.VisitAll(e, func(x metricsql.Expr) {
			m, ok := x.(*metricsql.MetricExpr)
			if !ok {
				return
			}
			for _, g := range m.LabelFilterss {
				// CheckPromQL refuses a selector that names no metric.
				if len(g) == 0 || g[0].Label != "__name__" {
					continue
				}
				for _, f := range g[1:] {
					filters = append(filters, ruleFilter{alert, g[0].Value, f})
				}
			}
		})
	}
	return filters
}

// TestPromQLRulesUseLiteralAlternations fails when a shipped PromQL rule's =~
// value is not a plain list of literal values such as RB|ALARM. CheckPromQL
// checks each value of that shape, but matches some others whole, such as
// ((RB|ALARMX)) or (?i)RB|ALARMX, so a dead alternative in them passes it.
func TestPromQLRulesUseLiteralAlternations(t *testing.T) {
	for _, f := range ruleFilters(t) {
		if !f.IsRegexp || f.IsNegative {
			continue
		}
		if slices.ContainsFunc(strings.Split(f.Value, "|"), func(a string) bool { return a == "" || regexp.QuoteMeta(a) != a }) {
			t.Errorf("%s matches %s=~%q on %s: write it as a plain list of values, such as RB|ALARM, so that CheckPromQL checks each one", f.alert, f.Label, f.Value, f.series)
		}
	}
}

// TestPromQLRulesMatchServedLabelValues fails when a shipped PromQL rule's
// != or !~ matcher names a flag the exporter never serves. CheckPromQL passes
// a negative matcher while another flag is served, so flag!="OBX" passes it.
func TestPromQLRulesMatchServedLabelValues(t *testing.T) {
	exported := exportedSeries(t)
	for _, f := range ruleFilters(t) {
		// CheckPromQL checks the label name on every filter.
		if _, ok := exported[f.series][f.Label]; !ok || !f.IsNegative {
			continue
		}
		// An empty value names no flag: flag!="" keeps every series that has one.
		value := f.Value
		if f.IsRegexp {
			value = strings.Join(slices.DeleteFunc(strings.Split(value, "|"), func(a string) bool { return a == "" }), "|")
		}
		if value == "" {
			continue
		}
		for _, problem := range matcherProblems(f.series, f.Label, value, f.IsRegexp, exported, nil) {
			t.Errorf("%s %s", f.alert, problem)
		}
	}
}

// selectorProblems runs matcherProblems over each name{...} selector in expr.
func selectorProblems(expr string, exported map[string]map[string][]string, scrapeLabels []string) []string {
	var problems []string
	for _, sel := range selectorRe.FindAllStringSubmatch(expr, -1) {
		for _, m := range matcherRe.FindAllStringSubmatch(sel[2], -1) {
			value := m[3] + m[4] + m[5]
			problems = append(problems, matcherProblems(sel[1], m[1], value, strings.HasSuffix(m[2], "~"), exported, scrapeLabels)...)
		}
	}
	return problems
}

// matcherProblems lists why a label matcher on series names a label the
// exporter does not set there, or a value it never serves. Each alternative of
// a regex must match a served value on its own, so one dead arm is reported;
// a regex that splitting on | breaks, such as (RB|ALARM), is matched whole. A
// matcher on a scrape label, or a value that is a dashboard variable, is not
// checked.
func matcherProblems(series, label, value string, regex bool, exported map[string]map[string][]string, scrapeLabels []string) []string {
	labels, ok := exported[series]
	if !ok {
		return nil
	}
	values, known := labels[label]
	if !known {
		if slices.Contains(scrapeLabels, label) {
			return nil
		}
		return []string{fmt.Sprintf("matches label %s on %s, which the exporter does not set", label, series)}
	}
	wants := []string{value}
	if regex {
		wants = strings.Split(value, "|")
		if slices.ContainsFunc(wants, func(w string) bool {
			_, err := regexp.Compile("^(?:" + w + ")$")
			return err != nil
		}) {
			wants = []string{value}
		}
	}
	var problems []string
	for _, want := range wants {
		if strings.HasPrefix(want, "$") {
			continue
		}
		var served bool
		if regex {
			re, err := regexp.Compile("^(?:" + want + ")$")
			if err != nil {
				problems = append(problems, fmt.Sprintf("matches %s=~%q on %s, which does not compile: %v", label, want, series, err))
				continue
			}
			served = slices.ContainsFunc(values, re.MatchString)
		} else {
			served = slices.Contains(values, want)
		}
		if !served {
			problems = append(problems, fmt.Sprintf("matches %s=%q on %s, which the exporter never serves", label, want, series))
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
