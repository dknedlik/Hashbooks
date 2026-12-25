package service

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/store"
)

func TestPBKDF2ConcurrencySemaphore(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const maxSlots = 2
	s := New(st, Options{
		PBKDF2Iterations:  2000,
		MaxConcurrentHash: maxSlots,
	})
	if cap(s.hashSem) != maxSlots {
		t.Fatalf("hashSem cap = %d, want %d", cap(s.hashSem), maxSlots)
	}

	// Default cap check.
	sDef := New(st, Options{PBKDF2Iterations: 10})
	if cap(sDef.hashSem) < 2 {
		t.Fatalf("default hashSem cap = %d, want >= 2", cap(sDef.hashSem))
	}

	if _, err := s.RegisterLocal(RegisterInput{
		Handle:   "semuser",
		Email:    "sem@example.com",
		Password: "password123",
	}); err != nil {
		t.Fatal(err)
	}

	var cur, peak atomic.Int32
	var wg sync.WaitGroup
	// Monitor semaphore occupancy concurrently with 16 hashing/login calls.
	stopMon := make(chan struct{})
	monDone := make(chan struct{})
	go func() {
		defer close(monDone)
		for {
			select {
			case <-stopMon:
				return
			default:
				occ := int32(len(s.hashSem))
				for {
					prev := peak.Load()
					if occ <= prev || peak.CompareAndSwap(prev, occ) {
						break
					}
				}
				if occ > maxSlots {
					t.Errorf("hashSem occupancy %d exceeded max %d", occ, maxSlots)
				}
			}
		}
	}()

	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				if _, err := s.HashPassword("password123"); err != nil {
					t.Errorf("HashPassword: %v", err)
				}
			} else {
				if _, err := s.LoginLocal("semuser", "password123", ""); err != nil {
					t.Errorf("LoginLocal: %v", err)
				}
			}
		}(i)
	}
	// Also test withHashSlot directly enforces the bound strictly.
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.withHashSlot(func() {
				n := cur.Add(1)
				defer cur.Add(-1)
				for {
					prev := peak.Load()
					if n <= prev || peak.CompareAndSwap(prev, n) {
						break
					}
				}
				if n > maxSlots {
					t.Errorf("concurrent slots %d exceeded max %d", n, maxSlots)
				}
				time.Sleep(5 * time.Millisecond)
			})
		}()
	}

	wg.Wait()
	close(stopMon)
	<-monDone

	if p := peak.Load(); p > maxSlots || p < 2 {
		t.Fatalf("peak concurrent hash slots = %d, want in [2, %d]", p, maxSlots)
	}
}
