package testharness

import "os/exec"

// kwt's tests start no tmux servers on Windows, so canceling go test alone is
// enough there.
func startProcessGroup(*exec.Cmd) {}

func endProcessGroup(*exec.Cmd) {}
