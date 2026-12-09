//go:build windows

package patcher

import "errors"

func mkfifo(string) error { return errors.New("FIFOs are not supported on Windows") }

func setUmask(int) func() { return func() {} }
