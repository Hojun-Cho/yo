//go:build (!darwin || ios) && (!linux || android) && !windows

package power

func Watch(func(string, ...any), func(bool)) func() {
	return func() {}
}
