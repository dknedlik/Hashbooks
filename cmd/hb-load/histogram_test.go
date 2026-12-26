package main

import (
	"math"
	"testing"
	"time"
)

func TestHistogramEmpty(t *testing.T) {
	h := NewHistogram()

	if got := h.Count(); got != 0 {
		t.Fatalf("Count() = %d, want 0", got)
	}
	if got := h.Overflow(); got != 0 {
		t.Fatalf("Overflow() = %d, want 0", got)
	}
	if got := h.TotalNS(); got != 0 {
		t.Fatalf("TotalNS() = %d, want 0", got)
	}
	if got := h.Min(); got != 0 {
		t.Fatalf("Min() = %v, want 0", got)
	}
	if got := h.Max(); got != 0 {
		t.Fatalf("Max() = %v, want 0", got)
	}
	if got := h.Mean(); got != 0 {
		t.Fatalf("Mean() = %v, want 0", got)
	}
	for _, q := range []float64{-1, 0, 0.5, 0.95, 0.99, 0.999, 1, 2, math.NaN()} {
		if got := h.Quantile(q); got != 0 {
			t.Fatalf("Quantile(%v) = %v, want 0", q, got)
		}
	}
	if got := h.P50(); got != 0 {
		t.Fatalf("P50() = %v, want 0", got)
	}
	if got := h.P95(); got != 0 {
		t.Fatalf("P95() = %v, want 0", got)
	}
	if got := h.P99(); got != 0 {
		t.Fatalf("P99() = %v, want 0", got)
	}
	if got := h.P999(); got != 0 {
		t.Fatalf("P999() = %v, want 0", got)
	}
	if got, want := h.Summary(), (HistogramSummary{}); got != want {
		t.Fatalf("Summary() = %+v, want %+v", got, want)
	}
}

func TestNewHistogramWithConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		subBits uint8
		maxBits uint8
		wantErr bool
	}{
		{"default", DefaultHistogramSubBits, DefaultHistogramMaxBits, false},
		{"min valid", 4, 6, false},
		{"max valid", 8, 62, false},
		{"subBits too small", 3, 20, true},
		{"subBits too large", 9, 20, true},
		{"maxBits too small", 6, 7, true},
		{"maxBits too large", 6, 63, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := NewHistogramWithConfig(tc.subBits, tc.maxBits)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for subBits=%d maxBits=%d", tc.subBits, tc.maxBits)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if h == nil {
				t.Fatal("returned nil histogram")
			}
		})
	}
}

func TestHistogramSingleValueAccuracy(t *testing.T) {
	values := []time.Duration{
		0,
		1 * time.Nanosecond,
		42 * time.Nanosecond,
		100 * time.Nanosecond,
		1 * time.Microsecond,
		100 * time.Microsecond,
		1 * time.Millisecond,
		10 * time.Millisecond,
		100 * time.Millisecond,
		1 * time.Second,
		10 * time.Second,
		100 * time.Second,
	}

	h := NewHistogram()
	for _, v := range values {
		h.Reset()
		h.Record(v)

		if got := h.Count(); got != 1 {
			t.Fatalf("value=%v: Count()=%d, want 1", v, got)
		}
		if got := h.Min(); got != v {
			t.Fatalf("value=%v: Min()=%v, want %v", v, got, v)
		}
		if got := h.Max(); got != v {
			t.Fatalf("value=%v: Max()=%v, want %v", v, got, v)
		}
		if got := h.Mean(); got != float64(v) {
			t.Fatalf("value=%v: Mean()=%v, want %v", v, got, float64(v))
		}
		if got := h.Quantile(0.5); got != v {
			t.Fatalf("value=%v: single-value Quantile(0.5)=%v, want exact %v", v, got, v)
		}
		if got := h.Overflow(); got != 0 {
			t.Fatalf("value=%v: Overflow()=%d, want 0", v, got)
		}
	}
}

func TestHistogramMultiValueAccuracyAcrossMagnitudes(t *testing.T) {
	orders := []time.Duration{
		100 * time.Nanosecond,
		1 * time.Microsecond,
		100 * time.Microsecond,
		1 * time.Millisecond,
		10 * time.Millisecond,
		100 * time.Millisecond,
		1 * time.Second,
		10 * time.Second,
		100 * time.Second,
	}

	// Record 100 samples for each order of magnitude (900 total).
	// Also record a separate histogram with slight spread around each order.
	h := NewHistogram()
	for _, v := range orders {
		for range 100 {
			h.Record(v)
		}
	}
	if got := h.Count(); got != uint64(len(orders)*100) {
		t.Fatalf("Count() = %d, want %d", got, len(orders)*100)
	}
	if got := h.Overflow(); got != 0 {
		t.Fatalf("Overflow() = %d, want 0", got)
	}

	// Each 1/9 quantile bracket should hit the corresponding order within <= 2%.
	for i, want := range orders {
		q := (float64(i) + 0.5) / float64(len(orders))
		got := h.Quantile(q)
		relErr := math.Abs(float64(got-want)) / float64(want)
		if relErr > 0.02 {
			t.Errorf("order %v (q=%.4f): got %v, want %v (relErr=%.4f > 0.02)", want, q, got, want, relErr)
		}
	}

	// Exact 1 ns resolution across Group 0 ([0, 128)).
	h.Reset()
	for i := range 128 {
		h.RecordNS(int64(i))
	}
	for _, q := range []float64{0.1, 0.25, 0.5, 0.75, 0.9, 0.99} {
		rank := int(math.Ceil(q * 128))
		want := time.Duration(rank - 1)
		if got := h.Quantile(q); got != want {
			t.Errorf("group0 q=%.2f: got %v, want exact %v", q, got, want)
		}
	}

	// Dense linear range per order of magnitude (staying below MaxTrackable):
	// verify monotonicity and <= 2% error.
	maxTrack := h.MaxTrackable()
	for _, base := range orders {
		h.Reset()
		span := base
		if base+span >= maxTrack {
			span = maxTrack - base - 1
		}
		const n = 200
		vals := make([]time.Duration, n)
		for i := range n {
			d := base + time.Duration(int64(span)*int64(i)/int64(n))
			vals[i] = d
			h.Record(d)
		}
		if got := h.Overflow(); got != 0 {
			t.Fatalf("base=%v: unexpected Overflow()=%d", base, got)
		}
		var prev time.Duration
		for _, q := range []float64{0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.99, 0.999} {
			rank := int(math.Ceil(q * float64(n)))
			if rank < 1 {
				rank = 1
			}
			want := vals[rank-1]
			got := h.Quantile(q)
			if got < prev {
				t.Errorf("base=%v: non-monotonic Quantile(%.3f)=%v < %v", base, q, got, prev)
			}
			prev = got
			relErr := math.Abs(float64(got-want)) / float64(want)
			if relErr > 0.02 {
				t.Errorf("base=%v q=%.3f: got %v, want %v (relErr=%.4f > 0.02)", base, q, got, want, relErr)
			}
		}
	}
}

func TestHistogramNegativeClampingAndOverflow(t *testing.T) {
	h := NewHistogram()

	h.RecordNS(-1)
	h.RecordNS(-1_000_000)
	if got := h.Count(); got != 2 {
		t.Fatalf("Count() = %d, want 2", got)
	}
	if got := h.Min(); got != 0 {
		t.Fatalf("Min() = %v, want 0", got)
	}
	if got := h.Max(); got != 0 {
		t.Fatalf("Max() = %v, want 0", got)
	}
	if got := h.TotalNS(); got != 0 {
		t.Fatalf("TotalNS() = %d, want 0", got)
	}

	maxTrack := h.MaxTrackable()
	over1 := maxTrack
	over2 := maxTrack + 10*time.Second
	overMax := time.Duration(math.MaxInt64)

	h.Record(over1)
	h.Record(over2)
	h.Record(overMax)

	if got := h.Count(); got != 5 {
		t.Fatalf("Count() = %d, want 5", got)
	}
	if got := h.Overflow(); got != 3 {
		t.Fatalf("Overflow() = %d, want 3", got)
	}
	if got := h.Max(); got != overMax {
		t.Fatalf("Max() = %v, want %v", got, overMax)
	}
	if got := h.Quantile(0.99); got != overMax {
		t.Fatalf("Quantile(0.99) = %v, want Max()=%v", got, overMax)
	}

	// Verify saturating TotalNS does not wrap around.
	h.RecordNS(math.MaxInt64)
	h.RecordNS(math.MaxInt64)
	if got := h.TotalNS(); got != math.MaxUint64 {
		t.Fatalf("TotalNS() = %d, want saturating MaxUint64 (%d)", got, uint64(math.MaxUint64))
	}
}

func TestHistogramQuantileEdgeCases(t *testing.T) {
	h := NewHistogram()
	h.RecordNS(1_000)
	h.RecordNS(5_000)
	h.RecordNS(20_000)

	if got := h.Quantile(math.NaN()); got != 0 {
		t.Fatalf("Quantile(NaN) = %v, want 0", got)
	}
	if got := h.Quantile(-0.5); got != h.Min() {
		t.Fatalf("Quantile(-0.5) = %v, want Min()=%v", got, h.Min())
	}
	if got := h.Quantile(0); got != h.Min() {
		t.Fatalf("Quantile(0) = %v, want Min()=%v", got, h.Min())
	}
	if got := h.Quantile(1); got != h.Max() {
		t.Fatalf("Quantile(1) = %v, want Max()=%v", got, h.Max())
	}
	if got := h.Quantile(1.5); got != h.Max() {
		t.Fatalf("Quantile(1.5) = %v, want Max()=%v", got, h.Max())
	}
	// Very small positive q hits target rank 1 (first bucket midpoint, clamped to [Min(), Max()]).
	qTiny := h.Quantile(1e-12)
	if qTiny < h.Min() || qTiny > h.Max() {
		t.Fatalf("Quantile(1e-12) = %v outside [%v, %v]", qTiny, h.Min(), h.Max())
	}
	if relErr := math.Abs(float64(qTiny-h.Min())) / float64(h.Min()); relErr > 0.02 {
		t.Fatalf("Quantile(1e-12) = %v, want within 2%% of Min()=%v (relErr=%.4f)", qTiny, h.Min(), relErr)
	}
	if got := h.Quantile(1.0 / float64(h.Count())); qTiny != got {
		t.Fatalf("Quantile(1e-12) = %v, want same as rank-1 Quantile = %v", qTiny, got)
	}
}

func TestHistogramRecordExpected(t *testing.T) {
	h := NewHistogram()

	// intervalNS <= 0 must not invent samples.
	h.RecordExpected(500, 0)
	h.RecordExpected(500, -100)
	if got := h.Count(); got != 2 {
		t.Fatalf("Count() with non-positive interval = %d, want 2", got)
	}
	if got := h.TotalNS(); got != 1000 {
		t.Fatalf("TotalNS() = %d, want 1000", got)
	}

	// actualNS <= intervalNS must not invent samples.
	h.Reset()
	h.RecordExpected(100, 100)
	h.RecordExpected(50, 100)
	if got := h.Count(); got != 2 {
		t.Fatalf("Count() when actual<=interval = %d, want 2", got)
	}

	// Exact multiple: actual=300, interval=100 -> records 300, 200, 100 (stops before 0).
	h.Reset()
	h.RecordExpected(300, 100)
	if got := h.Count(); got != 3 {
		t.Fatalf("Count() = %d, want 3", got)
	}
	if got := h.TotalNS(); got != 600 {
		t.Fatalf("TotalNS() = %d, want 600", got)
	}
	if got := h.Min(); got != 100*time.Nanosecond {
		t.Fatalf("Min() = %v, want 100ns", got)
	}
	if got := h.Max(); got != 300*time.Nanosecond {
		t.Fatalf("Max() = %v, want 300ns", got)
	}

	// Non-multiple: actual=350, interval=100 -> records 350, 250, 150, 50.
	h.Reset()
	h.RecordExpected(350, 100)
	if got := h.Count(); got != 4 {
		t.Fatalf("Count() = %d, want 4", got)
	}
	if got := h.TotalNS(); got != 800 {
		t.Fatalf("TotalNS() = %d, want 800", got)
	}
	if got := h.Min(); got != 50*time.Nanosecond {
		t.Fatalf("Min() = %v, want 50ns", got)
	}
	if got := h.Max(); got != 350*time.Nanosecond {
		t.Fatalf("Max() = %v, want 350ns", got)
	}
}

func TestHistogramMergeAndReset(t *testing.T) {
	a := NewHistogram()
	b := NewHistogram()
	combined := NewHistogram()

	samplesA := []time.Duration{
		50 * time.Nanosecond,
		2 * time.Microsecond,
		3 * time.Millisecond,
		400 * time.Millisecond,
		150 * time.Second, // overflow
	}
	samplesB := []time.Duration{
		10 * time.Nanosecond,
		500 * time.Microsecond,
		12 * time.Millisecond,
		2 * time.Second,
		200 * time.Second, // overflow
	}

	for _, d := range samplesA {
		a.Record(d)
		combined.Record(d)
	}
	for _, d := range samplesB {
		b.Record(d)
		combined.Record(d)
	}

	if err := a.Merge(nil); err != nil {
		t.Fatalf("Merge(nil) failed: %v", err)
	}
	if err := a.Merge(NewHistogram()); err != nil {
		t.Fatalf("Merge(empty) failed: %v", err)
	}
	if err := a.Merge(b); err != nil {
		t.Fatalf("Merge(b) failed: %v", err)
	}

	if a.Count() != combined.Count() {
		t.Fatalf("Count() = %d, want %d", a.Count(), combined.Count())
	}
	if a.Overflow() != combined.Overflow() {
		t.Fatalf("Overflow() = %d, want %d", a.Overflow(), combined.Overflow())
	}
	if a.TotalNS() != combined.TotalNS() {
		t.Fatalf("TotalNS() = %d, want %d", a.TotalNS(), combined.TotalNS())
	}
	if a.Min() != combined.Min() {
		t.Fatalf("Min() = %v, want %v", a.Min(), combined.Min())
	}
	if a.Max() != combined.Max() {
		t.Fatalf("Max() = %v, want %v", a.Max(), combined.Max())
	}
	for _, q := range []float64{0, 0.1, 0.25, 0.5, 0.75, 0.95, 0.99, 0.999, 1} {
		if a.Quantile(q) != combined.Quantile(q) {
			t.Fatalf("Quantile(%v) = %v, want %v", q, a.Quantile(q), combined.Quantile(q))
		}
	}

	// Merge into empty histogram preserves min/max/counts.
	empty := NewHistogram()
	if err := empty.Merge(b); err != nil {
		t.Fatalf("empty.Merge(b) failed: %v", err)
	}
	if empty.Count() != b.Count() || empty.Min() != b.Min() || empty.Max() != b.Max() || empty.Overflow() != b.Overflow() {
		t.Fatalf("empty.Merge(b) mismatch: got %+v, want %+v", empty.Summary(), b.Summary())
	}

	// Mismatched geometry returns error.
	diffSub, err := NewHistogramWithConfig(DefaultHistogramSubBits-1, DefaultHistogramMaxBits)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Merge(diffSub); err == nil {
		t.Fatal("expected error merging histograms with different subBits")
	}
	diffMax, err := NewHistogramWithConfig(DefaultHistogramSubBits, DefaultHistogramMaxBits-1)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Merge(diffMax); err == nil {
		t.Fatal("expected error merging histograms with different maxBits")
	}

	// Reset clears everything cleanly and allows reuse.
	a.Reset()
	if a.Count() != 0 || a.Overflow() != 0 || a.TotalNS() != 0 || a.Min() != 0 || a.Max() != 0 || a.Mean() != 0 {
		t.Fatalf("Reset() did not clear state: %+v", a.Summary())
	}
	a.Record(7 * time.Millisecond)
	if a.Count() != 1 || a.Min() != 7*time.Millisecond || a.Max() != 7*time.Millisecond {
		t.Fatalf("reuse after Reset() failed: %+v", a.Summary())
	}
}

func TestLatencySetMergeResetSummary(t *testing.T) {
	ls1 := NewLatencySet()
	ls2 := NewLatencySet()

	ls1.Service.Record(10 * time.Millisecond)
	ls1.Session.Record(50 * time.Millisecond)
	ls1.DispatchLag.Record(200 * time.Microsecond)

	ls2.Service.Record(20 * time.Millisecond)
	ls2.Session.Record(100 * time.Millisecond)
	ls2.DispatchLag.Record(800 * time.Microsecond)

	if err := ls1.Merge(nil); err != nil {
		t.Fatalf("Merge(nil) failed: %v", err)
	}
	if err := ls1.Merge(ls2); err != nil {
		t.Fatalf("Merge(ls2) failed: %v", err)
	}

	sum := ls1.Summary()
	if sum.Service.Count != 2 || sum.Session.Count != 2 || sum.DispatchLag.Count != 2 {
		t.Fatalf("unexpected counts in summary: %+v", sum)
	}
	if sum.Service.MinMS != 10 || sum.Service.MaxMS != 20 {
		t.Fatalf("unexpected service summary: %+v", sum.Service)
	}
	if sum.Session.MinMS != 50 || sum.Session.MaxMS != 100 {
		t.Fatalf("unexpected session summary: %+v", sum.Session)
	}
	if sum.DispatchLag.MinMS != 0.2 || sum.DispatchLag.MaxMS != 0.8 {
		t.Fatalf("unexpected dispatch lag summary: %+v", sum.DispatchLag)
	}

	// Mismatched geometry propagates error through LatencySet.Merge.
	bad := NewLatencySet()
	var err error
	bad.Service, err = NewHistogramWithConfig(4, 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := ls1.Merge(bad); err == nil {
		t.Fatal("expected error merging LatencySet with incompatible Service histogram")
	}

	ls1.Reset()
	if got, want := ls1.Summary(), (LatencySummary{}); got != want {
		t.Fatalf("Summary() after Reset() = %+v, want %+v", got, want)
	}
}

func TestHistogramZeroAllocs(t *testing.T) {
	h := NewHistogram()
	allocs := testing.AllocsPerRun(1000, func() {
		h.RecordNS(12_345_678)
	})
	if allocs != 0 {
		t.Fatalf("RecordNS allocated %.2f times per run, want 0", allocs)
	}

	h.Reset()
	allocs = testing.AllocsPerRun(1000, func() {
		h.RecordExpected(35_000_000, 10_000_000)
	})
	if allocs != 0 {
		t.Fatalf("RecordExpected allocated %.2f times per run, want 0", allocs)
	}
}
