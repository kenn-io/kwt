package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBenchmarkIgnoresCallerState(t *testing.T) {
	poison := t.TempDir()
	home := filepath.Join(poison, "home")
	kwtHome := filepath.Join(poison, "kwt")
	for _, dir := range []string{home, kwtHome} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(config, []byte("[invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("KWT_HOME", kwtHome)
	t.Setenv("GIT_DIR", filepath.Join(poison, "git-dir"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(poison, "worktree"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(poison, "index"))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "invalid key")
	t.Setenv("GIT_CONFIG_VALUE_0", "poison")
	c := testConfig(t)
	c.Concurrency, c.Rounds = []int{1}, 1
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { _ = os.RemoveAll(r.RetainedRoot) })
	}
	if err != nil || len(r.Groups) != len(c.Targets) {
		t.Fatalf("benchmark: %+v, %v", r, err)
	}
	entries, err := os.ReadDir(poison)
	if err != nil || len(entries) != 2 {
		t.Fatalf("caller state changed: %v, %v", entries, err)
	}
	entries, err = os.ReadDir(kwtHome)
	if err != nil || len(entries) != 0 {
		t.Fatalf("caller kwt state changed: %v, %v", entries, err)
	}
	entries, err = os.ReadDir(home)
	data, readErr := os.ReadFile(config)
	if err != nil || len(entries) != 1 || readErr != nil || string(data) != "[invalid\n" {
		t.Fatalf("caller home changed: %v, %v, %q, %v", entries, err, data, readErr)
	}
}

func TestFirstRoundRotatesAcrossConcurrency(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git", "kwt-shared-create"}, []int{1, 2}, 1
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { _ = os.RemoveAll(r.RetainedRoot) })
	}
	if err != nil {
		t.Fatalf("benchmark: %+v, %v", r, err)
	}
	var order []string
	for _, g := range r.Groups {
		order = append(order, g.Target)
	}
	want := []string{"git", "kwt-shared-create", "kwt-shared-create", "git"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("first-round target order = %v, want %v", order, want)
	}
}
