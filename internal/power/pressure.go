package power

type PressureLevel uint8

const (
	PressureWarn PressureLevel = iota + 1
	PressureCritical
)
