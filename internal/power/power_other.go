//go:build (!darwin || ios || !cgo) && !windows

package power

func Watch(func(string, ...any), func(bool)) func() {
	return func() {}
}
