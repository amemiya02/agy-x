//go:build windows

package chaos

func resume(int)      {}
func zombie(int) bool { return false }
