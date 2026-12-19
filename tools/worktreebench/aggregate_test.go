package main

import "testing"

func TestGroupWallCountedOnce(t *testing.T) {
	samples := []sample{{Target: "git", Concurrency: 4, Class: "first", Phases: map[string]int64{"checkout": 1}}, {Target: "git", Concurrency: 4, Class: "first", Phases: map[string]int64{"checkout": 2}}}
	groups := []groupMetrics{{Target: "git", Concurrency: 4, Class: "first", Wall: 10}}
	for _, row := range summarize(samples, groups) {
		if row.Metric == "wall" {
			if row.N != 1 || row.Median != 10 {
				t.Fatalf("wall: %+v", row)
			}
			return
		}
	}
	t.Fatal("missing wall")
}

func TestFailedGroupRetainsLeftoverMeasurements(t *testing.T) {
	allocated := int64(4096)
	groups := []groupMetrics{{Target: "git", Concurrency: 1, Class: "first", Failed: true, Wall: 9, LeftoverEntries: 1, Leftover: usage{Apparent: 12, Allocated: &allocated}, LeftoverMeasured: true}}
	want := map[string]int64{"leftover_entries": 1, "leftover_bytes": 12, "leftover_allocated_bytes": 4096}
	for _, row := range summarize(nil, groups) {
		if v, ok := want[row.Metric]; ok {
			if row.N != 1 || row.Failures != 1 || row.Median != v {
				t.Errorf("%s: %+v", row.Metric, row)
			}
			delete(want, row.Metric)
		} else if row.Metric == "wall" && (row.N != 0 || row.Failures != 1) {
			t.Errorf("wall: %+v", row)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing rows: %v", want)
	}
}

func TestUnmeasuredLeftoversExcludedFromSummary(t *testing.T) {
	groups := []groupMetrics{{Target: "git", Concurrency: 1, Class: "first", Failed: true, Wall: 9}}
	checked := 0
	for _, row := range summarize(nil, groups) {
		if row.Metric == "leftover_entries" || row.Metric == "leftover_bytes" {
			checked++
			if row.N != 0 || row.Failures != 1 {
				t.Errorf("%s: expected N=0 Failures=1, got %+v", row.Metric, row)
			}
		}
	}
	if checked != 2 {
		t.Fatalf("expected 2 leftover metrics, checked %d", checked)
	}
}

func TestCheckoutDiskSummarized(t *testing.T) {
	a, b := int64(4096), int64(8192)
	samples := []sample{
		{Target: "git", Concurrency: 2, Class: "reuse", Phases: map[string]int64{}, Disk: &usage{Apparent: 10, Allocated: &a}},
		{Target: "git", Concurrency: 2, Class: "reuse", Phases: map[string]int64{}, Disk: &usage{Apparent: 30, Allocated: &b}},
		{Target: "git", Concurrency: 2, Class: "reuse", Failed: true, Phases: map[string]int64{}, Disk: &usage{Apparent: 100, Allocated: &b}},
	}
	want := map[string]summary{
		"checkout_bytes":           {N: 2, Failures: 1, Min: 10, Median: 20, Max: 30},
		"checkout_allocated_bytes": {N: 2, Failures: 1, Min: 4096, Median: 6144, Max: 8192},
	}
	for _, row := range summarize(samples, nil) {
		if expected, ok := want[row.Metric]; ok {
			if row.N != expected.N || row.Failures != expected.Failures || row.Min != expected.Min || row.Median != expected.Median || row.Max != expected.Max {
				t.Errorf("%s: %+v", row.Metric, row)
			}
			delete(want, row.Metric)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing checkout disk summaries: %v", want)
	}
}
