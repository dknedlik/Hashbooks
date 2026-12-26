package main

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"
)

const (
	// DefaultHistogramSubBits is the number of linear sub-bucket bits per power
	// of two (2^6 = 64 linear sub-buckets per octave -> <=1.56% bucket width,
	// <=0.78% midpoint error).
	DefaultHistogramSubBits uint8 = 6

	// DefaultHistogramMaxBits defines the upper trackable bound 2^37 ns
	// (~137.44 s), safely covering 60s–120s+ tail latencies with overflow
	// tracking for anything larger. Combined with DefaultHistogramSubBits=6,
	// each Histogram occupies 2,048 uint64 counters (16 KiB).
	DefaultHistogramMaxBits uint8 = 37

	minHistogramSubBits uint8 = 4
	maxHistogramSubBits uint8 = 8
	maxHistogramMaxBits uint8 = 62
)

// Histogram is a lock-free, per-worker HDR log-linear latency histogram.
//
// Bucket counts are allocated once at construction so Record, RecordNS, and
// RecordExpected perform zero heap allocations. Negative observations are
// clamped to 0; observations at or above MaxTrackable() are counted accurately
// in the overflow counter and reflected in Count, Max, and TotalNS without
// panicking.
//
// Histogram is NOT concurrency-safe; each worker goroutine should own its own
// instance(s) and merge them via Merge once the run completes.
type Histogram struct {
	subBits      uint8
	maxBits      uint8
	half         uint64 // 1 << subBits (linear sub-buckets per octave)
	base         uint64 // 2 << subBits (Group 0 exact 1 ns range)
	maxTrackable uint64 // 1 << maxBits (exclusive upper bound of tracked buckets)

	counts   []uint64
	overflow uint64
	count    uint64
	totalNS  uint64
	minNS    uint64
	maxNS    uint64
}

// HistogramSummary is a JSON-friendly snapshot of a Histogram's statistics in
// milliseconds.
type HistogramSummary struct {
	Count    uint64  `json:"count"`
	Overflow uint64  `json:"overflow,omitempty"`
	MinMS    float64 `json:"min_ms"`
	MeanMS   float64 `json:"mean_ms"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	P99MS    float64 `json:"p99_ms"`
	P999MS   float64 `json:"p999_ms"`
	MaxMS    float64 `json:"max_ms"`
}

// NewHistogram returns a Histogram with the default geometry
// (DefaultHistogramSubBits=6, DefaultHistogramMaxBits=37: 1 ns resolution at
// the low end, ~137.44 s max trackable before overflow, 2,048 buckets / 16 KiB).
func NewHistogram() *Histogram {
	h, err := NewHistogramWithConfig(DefaultHistogramSubBits, DefaultHistogramMaxBits)
	if err != nil {
		panic(err)
	}
	return h
}

// NewHistogramWithConfig allocates a Histogram with 2^subBits linear
// sub-buckets per power of two covering [0, 2^maxBits) nanoseconds.
func NewHistogramWithConfig(subBits, maxBits uint8) (*Histogram, error) {
	if subBits < minHistogramSubBits || subBits > maxHistogramSubBits {
		return nil, fmt.Errorf("histogram: subBits %d out of range [%d, %d]", subBits, minHistogramSubBits, maxHistogramSubBits)
	}
	if maxBits <= subBits+1 || maxBits > maxHistogramMaxBits {
		return nil, fmt.Errorf("histogram: maxBits %d out of range [%d, %d]", maxBits, subBits+2, maxHistogramMaxBits)
	}
	half := uint64(1) << subBits
	base := half << 1
	shiftGroups := uint64(maxBits - (subBits + 1))
	numBuckets := int(base + shiftGroups*half)
	return &Histogram{
		subBits:      subBits,
		maxBits:      maxBits,
		half:         half,
		base:         base,
		maxTrackable: uint64(1) << maxBits,
		counts:       make([]uint64, numBuckets),
	}, nil
}

// MaxTrackable returns the exclusive upper bound tracked in log-linear buckets
// before values spill into the overflow counter.
func (h *Histogram) MaxTrackable() time.Duration {
	if h.maxTrackable > math.MaxInt64 {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(h.maxTrackable)
}

// Record records a single duration observation (zero allocations).
func (h *Histogram) Record(d time.Duration) {
	h.RecordNS(int64(d))
}

// RecordNS records a single observation in nanoseconds (zero allocations).
// Negative values are clamped to 0.
func (h *Histogram) RecordNS(ns int64) {
	if ns < 0 {
		ns = 0
	}
	v := uint64(ns)
	if h.count == 0 {
		h.minNS = v
		h.maxNS = v
	} else {
		if v < h.minNS {
			h.minNS = v
		}
		if v > h.maxNS {
			h.maxNS = v
		}
	}
	h.count++
	if v > math.MaxUint64-h.totalNS {
		h.totalNS = math.MaxUint64
	} else {
		h.totalNS += v
	}
	if v >= h.maxTrackable {
		h.overflow++
		return
	}
	h.counts[h.bucketIndex(v)]++
}

// RecordExpected records actualNS and, when intervalNS > 0 and
// actualNS > intervalNS, applies Gil Tene's coordinated-omission correction by
// also recording the omitted samples at actualNS - k*intervalNS (> 0).
//
// If intervalNS <= 0, no synthetic interval is invented and RecordExpected
// behaves identically to RecordNS(actualNS).
func (h *Histogram) RecordExpected(actualNS, intervalNS int64) {
	h.RecordNS(actualNS)
	if intervalNS <= 0 || actualNS <= intervalNS {
		return
	}
	for v := actualNS - intervalNS; v > 0; v -= intervalNS {
		h.RecordNS(v)
	}
}

// Merge folds all observations from other into h. Both histograms must have
// identical bucket geometry.
func (h *Histogram) Merge(other *Histogram) error {
	if other == nil {
		return nil
	}
	if h.subBits != other.subBits || h.maxBits != other.maxBits || len(h.counts) != len(other.counts) {
		return fmt.Errorf(
			"histogram: cannot merge incompatible geometries (subBits=%d maxBits=%d vs subBits=%d maxBits=%d)",
			h.subBits, h.maxBits, other.subBits, other.maxBits,
		)
	}
	if other.count == 0 {
		return nil
	}
	for i, c := range other.counts {
		h.counts[i] += c
	}
	h.overflow += other.overflow
	if h.count == 0 {
		h.minNS = other.minNS
		h.maxNS = other.maxNS
	} else {
		if other.minNS < h.minNS {
			h.minNS = other.minNS
		}
		if other.maxNS > h.maxNS {
			h.maxNS = other.maxNS
		}
	}
	h.count += other.count
	if other.totalNS > math.MaxUint64-h.totalNS {
		h.totalNS = math.MaxUint64
	} else {
		h.totalNS += other.totalNS
	}
	return nil
}

// Reset clears all counts and summary state while retaining the backing slice.
func (h *Histogram) Reset() {
	clear(h.counts)
	h.overflow = 0
	h.count = 0
	h.totalNS = 0
	h.minNS = 0
	h.maxNS = 0
}

// Count returns the total number of recorded observations, including overflows.
func (h *Histogram) Count() uint64 { return h.count }

// Overflow returns the number of observations at or above MaxTrackable().
func (h *Histogram) Overflow() uint64 { return h.overflow }

// TotalNS returns the saturating sum of all recorded observations in
// nanoseconds.
func (h *Histogram) TotalNS() uint64 { return h.totalNS }

// Min returns the smallest recorded observation, or 0 if empty.
func (h *Histogram) Min() time.Duration {
	if h.count == 0 {
		return 0
	}
	return clampNS(h.minNS)
}

// Max returns the largest recorded observation, or 0 if empty.
func (h *Histogram) Max() time.Duration {
	if h.count == 0 {
		return 0
	}
	return clampNS(h.maxNS)
}

// Mean returns the arithmetic mean of all recorded observations in nanoseconds,
// or 0 if the histogram is empty.
func (h *Histogram) Mean() float64 {
	if h.count == 0 {
		return 0
	}
	return float64(h.totalNS) / float64(h.count)
}

// Quantile returns the estimated observation at quantile q in [0, 1].
// Returned values are clamped to [Min(), Max()] and guaranteed monotonic in q.
func (h *Histogram) Quantile(q float64) time.Duration {
	if h.count == 0 || math.IsNaN(q) {
		return 0
	}
	if q <= 0 {
		return clampNS(h.minNS)
	}
	if q >= 1 {
		return clampNS(h.maxNS)
	}
	target := uint64(math.Ceil(q * float64(h.count)))
	if target == 0 {
		target = 1
	}
	if target > h.count {
		target = h.count
	}
	var cum uint64
	for i, c := range h.counts {
		if c == 0 {
			continue
		}
		cum += c
		if cum >= target {
			est := h.bucketMidNS(i)
			if est < h.minNS {
				est = h.minNS
			}
			if est > h.maxNS {
				est = h.maxNS
			}
			return clampNS(est)
		}
	}
	// Target rank fell in the overflow bucket.
	return clampNS(h.maxNS)
}

// P50 returns the 50th percentile latency.
func (h *Histogram) P50() time.Duration { return h.Quantile(0.50) }

// P95 returns the 95th percentile latency.
func (h *Histogram) P95() time.Duration { return h.Quantile(0.95) }

// P99 returns the 99th percentile latency.
func (h *Histogram) P99() time.Duration { return h.Quantile(0.99) }

// P999 returns the 99.9th percentile latency.
func (h *Histogram) P999() time.Duration { return h.Quantile(0.999) }

// Summary computes a JSON-friendly millisecond summary of the histogram.
func (h *Histogram) Summary() HistogramSummary {
	if h.count == 0 {
		return HistogramSummary{}
	}
	return HistogramSummary{
		Count:    h.count,
		Overflow: h.overflow,
		MinMS:    nsToMS(float64(h.minNS)),
		MeanMS:   nsToMS(h.Mean()),
		P50MS:    nsToMS(float64(h.P50())),
		P95MS:    nsToMS(float64(h.P95())),
		P99MS:    nsToMS(float64(h.P99())),
		P999MS:   nsToMS(float64(h.P999())),
		MaxMS:    nsToMS(float64(h.maxNS)),
	}
}

func (h *Histogram) bucketIndex(v uint64) int {
	if v < h.base {
		return int(v)
	}
	msb := bits.Len64(v) - 1
	shift := uint(msb) - uint(h.subBits)
	subIdx := (v >> shift) - h.half
	return int(h.base) + int(shift-1)*int(h.half) + int(subIdx)
}

func (h *Histogram) bucketMidNS(idx int) uint64 {
	if uint64(idx) < h.base {
		return uint64(idx)
	}
	rel := uint64(idx) - h.base
	shift := (rel >> h.subBits) + 1
	subIdx := rel & (h.half - 1)
	low := (h.half + subIdx) << shift
	step := uint64(1) << shift
	return low + (step >> 1)
}

func clampNS(v uint64) time.Duration {
	if v > math.MaxInt64 {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(v)
}

func nsToMS(ns float64) float64 {
	return ns / 1e6
}

// LatencySet separates the three latency dimensions required for accurate,
// coordinated-omission-free open-loop and session-based load testing:
//   - Service: actual request round-trip duration (response received - sent).
//   - Session: end-to-end / CO-corrected latency (full session or scheduled
//     origin to completion; callers may also feed RecordExpected when an exact
//     arrival interval is known).
//   - DispatchLag: open-loop scheduler jitter (actualStart - scheduledStart),
//     checked against the p99 <= 1 ms run-validity gate.
type LatencySet struct {
	Service     *Histogram
	Session     *Histogram
	DispatchLag *Histogram
}

// LatencySummary groups JSON-friendly summaries for all three dimensions of a
// LatencySet.
type LatencySummary struct {
	Service     HistogramSummary `json:"service"`
	Session     HistogramSummary `json:"session"`
	DispatchLag HistogramSummary `json:"dispatch_lag"`
}

// NewLatencySet allocates a LatencySet with default-geometry histograms.
func NewLatencySet() *LatencySet {
	return &LatencySet{
		Service:     NewHistogram(),
		Session:     NewHistogram(),
		DispatchLag: NewHistogram(),
	}
}

// Merge folds all three histograms from other into l.
func (l *LatencySet) Merge(other *LatencySet) error {
	if other == nil {
		return nil
	}
	return errors.Join(
		l.Service.Merge(other.Service),
		l.Session.Merge(other.Session),
		l.DispatchLag.Merge(other.DispatchLag),
	)
}

// Reset clears all three histograms while retaining their backing slices.
func (l *LatencySet) Reset() {
	l.Service.Reset()
	l.Session.Reset()
	l.DispatchLag.Reset()
}

// Summary computes a JSON-friendly LatencySummary across all three dimensions.
func (l *LatencySet) Summary() LatencySummary {
	return LatencySummary{
		Service:     l.Service.Summary(),
		Session:     l.Session.Summary(),
		DispatchLag: l.DispatchLag.Summary(),
	}
}
