//go:build !linux

package main

type osSampler struct{}

func newOSSampler(_ int, _ string) *osSampler {
	return &osSampler{}
}

func notifyFlightSignal() (<-chan struct{}, func()) {
	return nil, func() {}
}

func (s *osSampler) sample(_ float64) (ProcMetrics, DiskMetrics, float64, error) {
	return ProcMetrics{}, DiskMetrics{}, -1, nil
}
