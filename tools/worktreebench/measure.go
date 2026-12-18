package main

import (
	"io/fs"
	"os"
	"path/filepath"
)

type usage struct {
	Apparent              int64  `json:"apparent_bytes"`
	Allocated             *int64 `json:"allocated_bytes"`
	AllocationUnavailable string `json:"allocation_unavailable,omitempty"`
}

func measure(root string, skipRoot bool, ignore func(string) bool) (usage, int64, error) {
	u := usage{}
	var count, allocated int64
	if !allocationAvailable {
		u.AllocationUnavailable = "allocated bytes unavailable on this platform"
	}
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if os.IsNotExist(err) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		if path == root && skipRoot {
			return nil
		}
		if ignore != nil && ignore(path) {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		count++
		u.Apparent += info.Size()
		_, blocks, ok := fileAllocation(info)
		if ok {
			allocated += blocks
		}
		return nil
	})
	if allocationAvailable {
		u.Allocated = &allocated
	}
	return u, count, err
}
func diskUsage(root string) (usage, error) { u, _, err := measure(root, false, nil); return u, err }

// plus returns u with v added (sign 1) or removed (sign -1). Allocated bytes
// are reported only when both operands have them.
func (u usage) plus(v usage, sign int64) usage {
	r := usage{Apparent: u.Apparent + sign*v.Apparent, AllocationUnavailable: u.AllocationUnavailable}
	if r.AllocationUnavailable == "" {
		r.AllocationUnavailable = v.AllocationUnavailable
	}
	if u.Allocated != nil && v.Allocated != nil {
		a := *u.Allocated + sign**v.Allocated
		r.Allocated, r.AllocationUnavailable = &a, ""
	}
	return r
}
