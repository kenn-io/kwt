//go:build unix

package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestResultWriteErrorAfterRunFailure(t *testing.T) {
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	runErr := errors.New("synthetic run failure")
	err = errors.Join(runErr, writeResultFile(file, benchResult{}))
	if !errors.Is(err, runErr) || !errors.Is(err, unix.EBADF) || !strings.Contains(err.Error(), "synthetic run failure") {
		t.Fatalf("expected both errors: %v", err)
	}
}
