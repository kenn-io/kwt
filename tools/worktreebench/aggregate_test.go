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
