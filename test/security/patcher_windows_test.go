//go:build windows

package security

import "errors"

func mkfifo(string) error { return errors.New("FIFOs are not supported on Windows") }
