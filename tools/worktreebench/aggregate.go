package main

import (
	"maps"
	"slices"
	"sort"
)

type sample struct {
	Target      string           `json:"target"`
	Concurrency int              `json:"concurrency"`
	Class       string           `json:"class"`
	Path        string           `json:"path"`
	Phases      map[string]int64 `json:"phases_ns"`
	Disk        *usage           `json:"disk,omitempty"`
	Failed      bool             `json:"failed"`
	Reason      string           `json:"reason,omitempty"`
	Error       string           `json:"error,omitempty"`
}
type groupMetrics struct {
	Target              string   `json:"target"`
	Concurrency         int      `json:"concurrency"`
	Class               string   `json:"class"`
	Round               int      `json:"round"`
	Wall                int64    `json:"wall_ns"`
	Inspection          int64    `json:"inspection_ns"`
	LeftoverEntries     int64    `json:"leftover_entries"`
	Leftover            usage    `json:"leftover"`
	LeftoverMeasured    bool     `json:"leftover_measured"`
	LeakedRegistrations []string `json:"leaked_registrations"`
	Failed              bool     `json:"failed"`
}
type summary struct {
	Target      string `json:"target"`
	Concurrency int    `json:"concurrency"`
	Class       string `json:"class"`
	Metric      string `json:"metric"`
	N           int    `json:"n"`
	Failures    int    `json:"failures"`
	Median      int64  `json:"median"`
	Min         int64  `json:"min"`
	Max         int64  `json:"max"`
}
type summaryKey struct {
	target        string
	concurrency   int
	class, metric string
}

func sampleMetrics(s sample) map[string]int64 {
	metrics := maps.Clone(s.Phases)
	if metrics == nil {
		metrics = make(map[string]int64)
	}
	if s.Disk != nil {
		metrics["checkout_bytes"] = s.Disk.Apparent
		if s.Disk.Allocated != nil {
			metrics["checkout_allocated_bytes"] = *s.Disk.Allocated
		}
	}
	return metrics
}

func summarize(samples []sample, observations []groupMetrics) []summary {
	values := map[summaryKey][]int64{}
	failures := map[summaryKey]int{}
	for _, s := range samples {
		for k := range sampleMetrics(s) {
			values[summaryKey{s.Target, s.Concurrency, s.Class, k}] = nil
		}
	}
	for k := range values {
		for _, s := range samples {
			if s.Target != k.target || s.Concurrency != k.concurrency || s.Class != k.class {
				continue
			}
			if s.Failed {
				failures[k]++
				continue
			}
			if v, ok := sampleMetrics(s)[k.metric]; ok {
				values[k] = append(values[k], v)
			}
		}
	}
	for _, g := range observations {
		metrics := map[string]int64{"wall": g.Wall, "inspection": g.Inspection, "leftover_entries": g.LeftoverEntries, "leftover_bytes": g.Leftover.Apparent}
		if g.Leftover.Allocated != nil {
			metrics["leftover_allocated_bytes"] = *g.Leftover.Allocated
		}
		for metric, v := range metrics {
			k := summaryKey{g.Target, g.Concurrency, g.Class, metric}
			if _, ok := values[k]; !ok {
				values[k] = nil
			}
			if g.Failed {
				failures[k]++
			}
			isLeftover := metric == "leftover_entries" || metric == "leftover_bytes" || metric == "leftover_allocated_bytes"
			if isLeftover {
				if g.LeftoverMeasured {
					values[k] = append(values[k], v)
				}
			} else if !g.Failed {
				values[k] = append(values[k], v)
			}
		}
	}
	rows := make([]summary, 0, len(values))
	for k, v := range values {
		slices.Sort(v)
		row := summary{Target: k.target, Concurrency: k.concurrency, Class: k.class, Metric: k.metric, N: len(v), Failures: failures[k]}
		if len(v) > 0 {
			row.Min = v[0]
			row.Max = v[len(v)-1]
			row.Median = v[len(v)/2]
			if len(v)%2 == 0 {
				a, b := v[len(v)/2-1], v[len(v)/2]
				row.Median = a + (b-a)/2
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		if a.Concurrency != b.Concurrency {
			return a.Concurrency < b.Concurrency
		}
		if a.Class != b.Class {
			return a.Class < b.Class
		}
		return a.Metric < b.Metric
	})
	return rows
}
func rotate(v []string, n int) []string {
	r := make([]string, 0, len(v))
	for i := range v {
		r = append(r, v[(i+n)%len(v)])
	}
	return r
}
