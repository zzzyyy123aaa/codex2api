package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func ready() evidence {
	e := evidence{Version: 7, ExpectedWriters: []int64{1, 2, 3}, OfflineVerified: true, PerformanceVerified: true, RollbackVerified: true, Writers: []writer{{1, 7}, {2, 7}, {3, 7}}, Active: []int{1}, InventoryVerified: true, BackupVerified: true, IsolationVerified: true,
		FullObservation: true, FullComparison: true, ShortReset: true, BatchHours: 24, LedgerHealthy: true, PlannerHealthy: true}
	for i := 20; i > 0; i-- {
		e.Subjects = append(e.Subjects, i, i)
	}
	for _, m := range []int64{100, 115} {
		e.Windows = append(e.Windows, comparison{StartMinute: m, Minutes: 15, Comparable: true, Control: sample{200, 200, 0, 10}, Trial: sample{200, 198, 1, 5010}})
	}
	return e
}

func TestRolloutGate(t *testing.T) {
	e := ready()
	if d := e.evaluate(); d.Action != "review" || d.NextSize != 2 || d.Reason != "basic_order" {
		t.Fatal(d)
	}
	for _, test := range []struct {
		want   string
		change func(*evidence)
	}{
		{"safety_stop", func(e *evidence) { e.Bypass = 1; e.PlannerHealthy = false }},
		{"safety_stop", func(e *evidence) { e.LedgerHealthy = false }},
		{"safety_stop", func(e *evidence) { e.UnauthorizedPaid = 1 }},
		{"keep_dual_windows", func(e *evidence) { e.PlannerHealthy = false }},
		{"readiness", func(e *evidence) { e.IsolationVerified = false }},
		{"readiness", func(e *evidence) { e.Writers = e.Writers[:2] }},
		{"observation_incomplete", func(e *evidence) { e.ObservationDropped = 1838571 }},
		{"observation_incomplete", func(e *evidence) { e.ObservationFailed = 140892 }},
		{"readiness", func(e *evidence) { e.PerformanceVerified = false }},
		{"writer_inventory", func(e *evidence) { e.Writers[1].ID = 1 }},
		{"writer_inventory", func(e *evidence) { e.ExpectedWriters[0] = 3 }},
		{"writer_version", func(e *evidence) { e.Writers[1].Version-- }},
		{"observe_long_window", func(e *evidence) { e.FullObservation = false }},
		{"cohort", func(e *evidence) { e.Active = []int{2} }},
		{"cohort", func(e *evidence) { e.Active = []int{1, 1} }},
		{"cohort", func(e *evidence) { e.Active = []int{1, 2, 3} }},
		{"batch_observation", func(e *evidence) { e.BatchHours-- }},
		{"batch_observation", func(e *evidence) { e.ShortReset = false }},
		{"comparison", func(e *evidence) { e.Windows[1].StartMinute-- }},
		{"comparison", func(e *evidence) { e.Windows[0].Trial.Arrivals-- }},
		{"comparison", func(e *evidence) { e.Windows[0].Comparable = false }},
		{"two_degraded_windows", func(e *evidence) {
			for i := range e.Windows {
				e.Windows[i].Trial.Success--
			}
		}},
		{"two_degraded_windows", func(e *evidence) {
			for i := range e.Windows {
				e.Windows[i].Trial.Upstream429++
			}
		}},
		{"two_degraded_windows", func(e *evidence) {
			for i := range e.Windows {
				e.Windows[i].Trial.WaitP95MS++
			}
		}},
		{"basic_order", func(e *evidence) { e.Windows[0].Trial.Success-- }},
		{"review_planner", func(e *evidence) { e.PlannerBenefit = true }},
		{"compare_long_window", func(e *evidence) { e.Subjects = []int{1, 2}; e.FullComparison = false }},
	} {
		e := ready()
		test.change(&e)
		if d := e.evaluate(); d.Reason != test.want {
			t.Fatalf("%v want %s", d, test.want)
		}
	}
	for _, n := range []int{0, 1, 2, 10, 20} {
		e.Active = []int{}
		for i := 1; i <= n; i++ {
			e.Active = append(e.Active, i)
		}
		if d := e.evaluate(); d.NextSize != map[int]int{0: 1, 1: 2, 2: 10, 10: 20, 20: 20}[n] {
			t.Fatal(n, d)
		}
	}
}

func TestRolloutDesktop(t *testing.T) {
	d := desktopTemplate()
	d.Version = "1.2.3"
	d.Method = "ui"
	d.Windows = "10.0.1"
	d.Gateway = "abcdabcd12341234"
	d.BaselineTrace = "abcdabcd12341235"
	d.Policy = 1
	d.Restored, d.Isolated, d.Revoked = true, true, true
	n := 0
	for id, checks := range requirements {
		n++
		c := desktopCase{Trace: fmt.Sprintf("%016x", n), Downstream: "http", Upstream: "sse", Result: "pass", Measured: map[string]int{}}
		if id == "D04" {
			c.Downstream = "sse"
		}
		if id == "D05" {
			c.Downstream = "ws"
		}
		for key, expected := range checks {
			c.Measured[key] = max(expected, -expected)
		}
		d.Cases[id] = c
	}
	if d.evaluate().Action != "review" {
		t.Fatal(d.evaluate())
	}
	for id, original := range d.Cases {
		c := original
		c.Result = "unverified"
		d.Cases[id] = c
		if d.evaluate().Action != "hold" {
			t.Fatal(id)
		}
		d.Cases[id] = original
		for name, count := range c.Measured {
			c.Measured[name] = count - 1
			if d.evaluate().Reason != id {
				t.Fatal(id, name)
			}
			c.Measured[name] = count
		}
	}
	refresh := d.Cases["D08"]
	for _, protocol := range []string{"ws", "sse+ws", "http", "sse", "http+sse"} {
		c := refresh
		c.Upstream = protocol
		d.Cases["D08"] = c
		got := d.evaluate()
		if protocol == "ws" || protocol == "sse+ws" {
			if got.Reason != "D08" || got.Action != "hold" {
				t.Fatalf("HTTP refresh accepted WS replay: %s %+v", protocol, got)
			}
		} else if got.Action != "review" {
			t.Fatalf("HTTP refresh rejected %s: %+v", protocol, got)
		}
	}
	d.Cases["D08"] = refresh
	c := d.Cases["D05"]
	c.Downstream, c.Upstream = "http", "ws"
	d.Cases["D05"] = c
	if d.evaluate().Reason != "D05" {
		t.Fatal("upstream WS cannot prove client WS")
	}
}

func TestRolloutEvidence(t *testing.T) {
	var out bytes.Buffer
	for _, cmd := range []string{"desktop", "gate"} {
		out.Reset()
		if run([]string{cmd + "-template"}, nil, &out) != 0 {
			t.Fatal(cmd)
		}
		if run([]string{cmd}, strings.NewReader(out.String()), &out) == 0 {
			t.Fatal("template passed")
		}
	}
	b, _ := json.Marshal(ready())
	good := string(b)
	out.Reset()
	if run([]string{"gate"}, strings.NewReader(good), &out) != 0 {
		t.Fatal(out.String())
	}
	for _, bad := range []string{
		good + good, good[:len(good)-2], strings.Repeat(" ", 129<<10) + good,
		strings.Replace(good, `"Leak":0,`, "", 1),
		strings.Replace(good, `"Leak":0`, `"Leak":null`, 1),
		strings.Replace(good, `"Leak":0`, `"Leak":5,"L\u0065ak":0`, 1),
		strings.Replace(good, `"Leak":0`, `"Leak":0,"Credential":"sensitive"`, 1),
	} {
		out.Reset()
		if run([]string{"gate"}, strings.NewReader(bad), &out) == 0 || strings.Contains(out.String(), "sensitive") || !strings.Contains(out.String(), "invalid_evidence") {
			t.Fatal(out.String())
		}
	}
}
