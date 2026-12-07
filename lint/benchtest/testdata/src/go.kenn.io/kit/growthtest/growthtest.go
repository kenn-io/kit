package growthtest

type Measure func(run, reset func()) float64

func Allocs(runs int) Measure  { return nil }
func Fastest(runs int) Measure { return nil }
