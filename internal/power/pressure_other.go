//go:build !darwin || ios

package power

func WatchMemoryPressure(_ func(string, ...any), _ func(PressureLevel)) func() {
	return func() {}
}
