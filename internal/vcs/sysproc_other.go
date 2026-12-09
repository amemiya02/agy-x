//go:build !windows

package vcs

import "os/exec"

func configureCmd(*exec.Cmd) {}
