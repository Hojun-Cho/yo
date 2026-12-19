//go:build !linux

package host

func detectPlatformWakeMACs() ([]string, bool) { return nil, false }
