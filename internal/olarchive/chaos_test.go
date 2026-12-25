package olarchive

import (
	"compress/flate"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOLArchiveConcurrencyChaos(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/chaos.bin"

	const n = 40
	works := make([]WorkRecord, n)
	bigDesc := strings.Repeat("oversized-chaos-block-bypass ", 900) // > 20 KiB -> bypasses slab cache
	for i := range n {
		p12 := uint64(978400000000) + uint64(i*7+1)
		desc := fmt.Sprintf("Tiny desc %d", i)
		if i%4 == 0 {
			desc = bigDesc + fmt.Sprintf("%d", i)
		}
		works[i] = WorkRecord{
			OLWorkNum:        uint32((i + 1) * 10),
			Title:            fmt.Sprintf("ChaosBook %02d Dune", i),
			Authors:          []string{"Chaos Author"},
			FirstPublishYear: 2000,
			SeedPopularity:   uint16(100 + i),
			Description:      desc,
			Editions: []EditionRecord{
				{
					OLEditionNum: uint32(7000 + i),
					ISBN13:       makeValidISBN13(p12),
					Format:       FormatPrint,
					Pages:        300,
				},
			},
		}
	}
	missISBN := makeValidISBN13(978999999990)

	if _, err := Build(path, works, WriterOptions{BlockTargetBytes: 1024, BuildUnix: 1700000000}); err != nil {
		t.Fatalf("Build(chaos): %v", err)
	}

	const (
		rounds     = 6
		goroutines = 64
		opsPerG    = 40
	)

	for round := range rounds {
		disableMmap := round%2 == 1
		r, err := openInternal(path, disableMmap)
		if err != nil {
			t.Fatalf("round %d openInternal(disableMmap=%v): %v", round, disableMmap, err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, goroutines+4)
		start := make(chan struct{})
		closeNow := make(chan struct{})
		var completed atomic.Int64

		for g := range goroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := range opsPerG {
					w := works[(id+i)%len(works)]
					switch (id + i) % 6 {
					case 0:
						got, ok, err := r.LookupWork(w.OLWorkNum)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil || !ok || got.Title != w.Title {
							errs <- fmt.Errorf("LookupWork(%d): ok=%v err=%v", w.OLWorkNum, ok, err)
							return
						}
					case 1:
						// Oversized block bypass hammer.
						big := works[(id%10)*4]
						got, ok, err := r.LookupWork(big.OLWorkNum)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil || !ok || len(got.Description) < cacheSlotBytes {
							errs <- fmt.Errorf("LookupWork(big %d): ok=%v len=%d err=%v", big.OLWorkNum, ok, len(got.Description), err)
							return
						}
					case 2:
						isbn := w.Editions[0].ISBN13
						if i%2 == 1 {
							isbn = missISBN
						}
						gw, _, ok, err := r.ResolveISBN13(isbn)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil {
							errs <- fmt.Errorf("ResolveISBN13: %v", err)
							return
						}
						if i%2 == 0 && (!ok || gw != w.OLWorkNum) {
							errs <- fmt.Errorf("ResolveISBN13 hit mismatch: ok=%v gw=%d want=%d", ok, gw, w.OLWorkNum)
							return
						}
						if i%2 == 1 && ok {
							errs <- fmt.Errorf("ResolveISBN13 unexpected hit for miss ISBN")
							return
						}
					case 3:
						rec, _, ok, err := r.LookupISBN13(w.Editions[0].ISBN13)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil || !ok || rec.OLWorkNum != w.OLWorkNum {
							errs <- fmt.Errorf("LookupISBN13: ok=%v err=%v", ok, err)
							return
						}
					case 4:
						ew, ok, err := r.ResolveEdition(w.Editions[0].OLEditionNum)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil || !ok || ew != w.OLWorkNum {
							errs <- fmt.Errorf("ResolveEdition: ok=%v ew=%d err=%v", ok, ew, err)
							return
						}
					case 5:
						res, err := r.SearchCold("chaosbook dune", 5)
						if errors.Is(err, ErrClosed) {
							return
						}
						if err != nil || len(res) == 0 {
							errs <- fmt.Errorf("SearchCold: len=%d err=%v", len(res), err)
							return
						}
					}
					completed.Add(1)
				}
			}(g)
		}

		// Repeated concurrent Close() calls synchronized to start only after readers are actively executing.
		for c := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-closeNow
				if id%2 == 0 {
					time.Sleep(time.Duration(round%3) * 50 * time.Microsecond)
				}
				if err := r.Close(); err != nil {
					errs <- fmt.Errorf("Close(%d): %v", id, err)
				}
			}(c)
		}

		close(start)
		for completed.Load() < 32 {
			runtime.Gosched()
		}
		close(closeNow)

		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d (disableMmap=%v): %v", round, disableMmap, err)
		}
		// Ensure subsequent reads strictly return ErrClosed.
		if _, _, err := r.LookupWork(works[0].OLWorkNum); !errors.Is(err, ErrClosed) {
			t.Fatalf("round %d (disableMmap=%v): post-Close LookupWork err = %v, want ErrClosed", round, disableMmap, err)
		}
	}
}

func TestOLArchiveGCAndScaleProof(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping scale proof in -short mode")
	}

	const (
		numWorks    = 25000
		numEditions = 50000
		numLookups  = 20000
	)

	dir := t.TempDir()
	path := dir + "/scale.bin"

	w, err := NewWriter(path, WriterOptions{
		CompressionLevel: flate.BestSpeed,
		SortChunkEntries: 65536,
		TempDir:          dir,
		BuildUnix:        1700000000,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}

	sampleWorkNums := make([]uint32, 0, 1024)
	sampleISBNs := make([]uint64, 0, 1024)
	for i := range numWorks {
		wn := uint32(i + 1)
		p12a := uint64(978500000000) + uint64(i*2)
		p12b := uint64(978500000000) + uint64(i*2+1)
		isbnA := makeValidISBN13(p12a)
		isbnB := makeValidISBN13(p12b)
		if i < 1024 {
			sampleWorkNums = append(sampleWorkNums, wn)
			sampleISBNs = append(sampleISBNs, isbnA)
		}
		rec := WorkRecord{
			OLWorkNum:        wn,
			Title:            fmt.Sprintf("ScaleTitle%05d Series%03d", i, i%250),
			Authors:          []string{fmt.Sprintf("ScaleAuthor%04d", i%1000)},
			FirstPublishYear: int16(1950 + i%75),
			SeedPopularity:   uint16(1 + i%5000),
			Editions: []EditionRecord{
				{OLEditionNum: uint32(100000 + i*2), ISBN13: isbnA, Format: FormatPrint, Pages: 250},
				{OLEditionNum: uint32(100000 + i*2 + 1), ISBN13: isbnB, Format: FormatEbook, Pages: 260},
			},
		}
		if err := w.AddWork(rec); err != nil {
			_ = w.Abort()
			t.Fatalf("AddWork(%d): %v", i, err)
		}
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close(writer): %v", err)
	}
	if stats.WorkCount != numWorks || stats.EditionCount != numEditions {
		t.Fatalf("unexpected counts: works=%d eds=%d", stats.WorkCount, stats.EditionCount)
	}

	openStart := time.Now()
	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	openTime := time.Since(openStart)
	defer func() { _ = r.Close() }()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	missISBNs := make([]uint64, 16)
	for i := range missISBNs {
		missISBNs[i] = makeValidISBN13(978999888700 + uint64(i))
	}
	lookupStart := time.Now()
	for i := range numLookups {
		switch i % 4 {
		case 0:
			wn := sampleWorkNums[i%len(sampleWorkNums)]
			if _, ok, err := r.LookupWork(wn); err != nil || !ok {
				t.Fatalf("LookupWork(%d): ok=%v err=%v", wn, ok, err)
			}
		case 1:
			isbn := sampleISBNs[i%len(sampleISBNs)]
			if _, _, ok, err := r.ResolveISBN13(isbn); err != nil || !ok {
				t.Fatalf("ResolveISBN13(%d): ok=%v err=%v", isbn, ok, err)
			}
		case 2:
			if _, _, ok, err := r.ResolveISBN13(missISBNs[i%len(missISBNs)]); err != nil || ok {
				t.Fatalf("ResolveISBN13(miss): ok=%v err=%v", ok, err)
			}
		case 3:
			q := fmt.Sprintf("scaleauthor%04d", i%1000)
			if hits, err := r.SearchColdHits(q, 10); err != nil || len(hits) == 0 {
				t.Fatalf("SearchColdHits(%q): len=%d err=%v", q, len(hits), err)
			}
		}
	}
	lookupTime := time.Since(lookupStart)

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	pauseDelta := after.PauseTotalNs - before.PauseTotalNs
	gcDelta := after.NumGC - before.NumGC

	t.Logf("scale=25k works/50k eds fileSize=%dB (%.2f MiB) openTime=%v lookupTime(%d)=%v",
		stats.FileSize, float64(stats.FileSize)/(1024*1024), openTime, numLookups, lookupTime)
	t.Logf("beforeGC: HeapObjects=%d HeapInuse=%dB (%.2f MiB) NumGC=%d PauseTotalNs=%d",
		before.HeapObjects, before.HeapInuse, float64(before.HeapInuse)/(1024*1024), before.NumGC, before.PauseTotalNs)
	t.Logf("afterGC:  HeapObjects=%d HeapInuse=%dB (%.2f MiB) NumGC=%d (+%d) PauseTotalNs=%d (+%dns)",
		after.HeapObjects, after.HeapInuse, float64(after.HeapInuse)/(1024*1024), after.NumGC, gcDelta, after.PauseTotalNs, pauseDelta)
}

func TestWriterRejectsOversizedBlock(t *testing.T) {
	dir := t.TempDir()

	// Reject BlockTargetBytes exceeding the shared uncompressed block limit.
	if w, err := NewWriter(dir+"/bad-target.bin", WriterOptions{BlockTargetBytes: maxWorkBlockUncompressedBytes + 1}); !errors.Is(err, ErrInvalidRecord) {
		if w != nil {
			_ = w.Abort()
		}
		t.Fatalf("NewWriter(oversized target) err = %v, want ErrInvalidRecord", err)
	}

	// Reject a single work record whose encoded TLV exceeds maxWorkBlockUncompressedBytes.
	path := dir + "/oversized-work.bin"
	w, err := NewWriter(path, WriterOptions{DisableColdIndex: true})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	if err := w.AddWork(WorkRecord{OLWorkNum: 1, Title: "Small Valid"}); err != nil {
		t.Fatalf("AddWork(small): %v", err)
	}
	huge := WorkRecord{
		OLWorkNum:   2,
		Title:       "Too Big",
		Description: strings.Repeat("a", maxWorkBlockUncompressedBytes),
	}
	if err := w.AddWork(huge); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("AddWork(huge) err = %v, want ErrInvalidRecord", err)
	}
	// Earlier valid record remains intact and produces a valid, verifiable archive.
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close after rejected record: %v", err)
	}
	if stats.WorkCount != 1 {
		t.Fatalf("WorkCount = %d, want 1", stats.WorkCount)
	}
	if _, err := Verify(path); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
