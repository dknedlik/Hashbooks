package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
)

const crashWriters = 6

type crashValues struct {
	Work    model.Work
	Edition model.Edition
	User    model.User
	Book    model.UserBook
	Read    model.ReadThrough
	Log     model.ProgressLog
}

type crashReceipt struct {
	Kind  string
	Value json.RawMessage
}

// Write one independently verifiable chain, acknowledging each mutation as
// soon as its store call succeeds. Nonzero IDs update a parent-seeded chain.
func crashWrite(s *Store, v crashValues, tag string, ack func(string, any) error) (crashValues, error) {
	var err error
	v.Work.Title, v.Work.MedianPages = "Crash "+tag, v.Work.MedianPages+1
	if v.Work.ID == 0 {
		v.Work.Key = tag
	}
	if v.Work, err = s.PutWork(v.Work); err != nil {
		return v, err
	}
	if err = ack("work", v.Work); err != nil {
		return v, err
	}
	v.Edition.WorkID, v.Edition.Title = v.Work.ID, "Edition "+tag
	v.Edition.PageCount++
	if v.Edition, err = s.PutEdition(v.Edition); err != nil {
		return v, err
	}
	if err = ack("edition", v.Edition); err != nil {
		return v, err
	}
	v.User.DisplayName = "User " + tag
	if v.User.ID == 0 {
		v.User.Key, v.User.Handle = tag, tag
		v.User, err = s.CreateUser(v.User)
	} else {
		v.User, err = s.UpdateUser(v.User)
	}
	if err != nil {
		return v, err
	}
	if err = ack("user", v.User); err != nil {
		return v, err
	}
	v.Book.UserID, v.Book.WorkID, v.Book.EditionID = v.User.ID, v.Work.ID, v.Edition.ID
	v.Book.UpdatedAt++
	if v.Book, err = s.PutUserBook(v.User.ID, v.Book); err != nil {
		return v, err
	}
	if err = ack("book", v.Book); err != nil {
		return v, err
	}
	v.Read.UserID, v.Read.UserBookID, v.Read.WorkID, v.Read.EditionID = v.User.ID, v.Book.ID, v.Work.ID, v.Edition.ID
	v.Read.DNFPages++
	if v.Read, err = s.PutReadThrough(v.User.ID, v.Read); err != nil {
		return v, err
	}
	if err = ack("read", v.Read); err != nil {
		return v, err
	}
	v.Log.ReadThroughID, v.Log.Value = v.Read.ID, v.Log.Value+1
	if v.Log, err = s.AppendProgress(v.User.ID, v.Log); err != nil {
		return v, err
	}
	return v, ack("log", v.Log)
}

func TestSIGKILLCrashHelper(t *testing.T) {
	if os.Getenv("PZ_SIGKILL_HELPER") != "1" {
		return
	}
	var seeds [crashWriters]crashValues
	check(t, json.Unmarshal([]byte(os.Getenv("PZ_SIGKILL_SEEDS")), &seeds))
	s := capture(Open(os.Getenv("PZ_SIGKILL_DIR"), Options{DisableSync: false})).must(t)
	var out sync.Mutex
	ack := func(kind string, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		out.Lock()
		defer out.Unlock()
		// Encode writes one complete newline-delimited receipt to the pipe.
		return json.NewEncoder(os.Stdout).Encode(crashReceipt{kind, payload})
	}
	errs := make(chan error, crashWriters+1)
	ready := make(chan struct{}, crashWriters)
	for _, seed := range seeds {
		go func() {
			if _, err := crashWrite(s, seed, seed.Work.Key+"-updated", ack); err != nil {
				errs <- err
				return
			}
			ready <- struct{}{}
			for n := 0; ; n++ {
				if _, err := crashWrite(s, crashValues{}, fmt.Sprintf("%s-%d", seed.Work.Key, n), ack); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	go func() {
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Compact(); err != nil {
				errs <- err
				return
			}
		}
	}()
	for range seeds {
		select {
		case <-ready:
		case err := <-errs:
			t.Fatal(err)
		}
	}
	check(t, ack("ready", nil))
	t.Fatal(<-errs)
}

func TestSIGKILLCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	exe := capture(os.Executable()).must(t)
	r := rand.New(rand.NewPCG(0x5349474b494c4c, 8))
	ledger := newOracle()
	s := capture(Open(dir, Options{})).must(t)
	defer func() { check(t, s.Close()) }()
	for cycle := 1; cycle <= 8; cycle++ {
		var seeds [crashWriters]crashValues
		for i := range seeds {
			seed, err := crashWrite(s, crashValues{}, fmt.Sprintf("cycle%d-writer%d", cycle, i),
				func(string, any) error { return nil })
			check(t, err)
			seeds[i] = seed
		}
		check(t, s.Close())
		before := crashCount(ledger)
		crashCycle(t, exe, dir, seeds, time.Duration(40+r.IntN(61))*time.Millisecond, ledger)
		s = capture(Open(dir, Options{})).must(t)
		check(t, s.VerifyInvariants())
		verifyCrashReceipts(t, s, ledger)
		t.Logf("cycle %d recovered %d newly acknowledged mutations (%d total)", cycle,
			crashCount(ledger)-before, crashCount(ledger))
	}
}

func crashCycle(t *testing.T, exe, dir string, seeds [crashWriters]crashValues, delay time.Duration, ledger oracleState) {
	t.Helper()
	cmd := exec.Command(exe, "-test.run=^TestSIGKILLCrashHelper$")
	seedsJSON := capture(json.Marshal(seeds)).must(t)
	cmd.Env = append(os.Environ(), "PZ_SIGKILL_HELPER=1", "PZ_SIGKILL_DIR="+dir, "PZ_SIGKILL_SEEDS="+string(seedsJSON))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout := capture(cmd.StdoutPipe()).must(t)
	check(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	ready := make(chan struct{})
	drained := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var receipt crashReceipt
			if err := json.Unmarshal(scanner.Bytes(), &receipt); err != nil {
				drained <- fmt.Errorf("invalid helper receipt %q: %w", scanner.Bytes(), err)
				return
			}
			if receipt.Kind == "ready" {
				close(ready)
			} else if err := recordCrashReceipt(ledger, receipt); err != nil {
				drained <- err
				return
			}
		}
		drained <- scanner.Err()
	}()
	select {
	case <-ready:
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper exited before readiness: %v\n%s", err, stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for crash helper")
	}
	select {
	case <-time.After(delay):
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper exited before SIGKILL: %v\n%s", err, stderr.String())
	}
	check(t, syscall.Kill(cmd.Process.Pid, syscall.SIGKILL))
	check(t, <-drained)
	err := cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("helper did not exit via SIGKILL: %v\n%s", err, stderr.String())
	}
}

func crashCount(o oracleState) int {
	return len(o.works) + len(o.editions) + len(o.users) + len(o.books) + len(o.reads) + len(o.logs)
}

func recordCrashValue[V any](table map[uint32]V, payload []byte, id func(V) uint32) error {
	var v V
	if err := json.Unmarshal(payload, &v); err != nil {
		return err
	}
	key := id(v)
	if _, duplicate := table[key]; key == 0 || duplicate {
		return fmt.Errorf("invalid or reused receipt ID %d for %T", key, v)
	}
	table[key] = v
	return nil
}

func recordCrashReceipt(o oracleState, r crashReceipt) error {
	switch r.Kind {
	case "work":
		return recordCrashValue(o.works, r.Value, func(v model.Work) uint32 { return v.ID })
	case "edition":
		return recordCrashValue(o.editions, r.Value, func(v model.Edition) uint32 { return v.ID })
	case "user":
		return recordCrashValue(o.users, r.Value, func(v model.User) uint32 { return v.ID })
	case "book":
		return recordCrashValue(o.books, r.Value, func(v model.UserBook) uint32 { return v.ID })
	case "read":
		return recordCrashValue(o.reads, r.Value, func(v model.ReadThrough) uint32 { return v.ID })
	case "log":
		return recordCrashValue(o.logs, r.Value, func(v model.ProgressLog) uint32 { return v.ID })
	default:
		return fmt.Errorf("unexpected crash receipt kind %q", r.Kind)
	}
}

func verifyCrashValues[V any](t *testing.T, want map[uint32]V, get func(uint32) (V, bool)) {
	t.Helper()
	for id, w := range want {
		g, found := get(id)
		if !found {
			t.Fatalf("acknowledged %T ID %d missing", w, id)
		}
		equal(t, g, w)
	}
}

func crashFind[V any](t *testing.T, s *Store, id uint32, find func(*userLibrary, uint32) (uint32, bool), records func(*userLibrary) []V) (v V, ok bool) {
	t.Helper()
	for uid := uint32(1); int(uid) < len(s.libs); uid++ {
		slot, err := s.pinHotLibrary(uid)
		check(t, err)
		idx, found := find(slot.lib, id)
		if found {
			v = records(slot.lib)[idx]
			s.unpinLibrary(slot)
			return v, true
		}
		s.unpinLibrary(slot)
	}
	return v, false
}

func verifyCrashReceipts(t *testing.T, s *Store, o oracleState) {
	t.Helper()
	verifyCrashValues(t, o.works, s.GetWork)
	verifyCrashValues(t, o.editions, s.GetEdition)
	verifyCrashValues(t, o.users, s.GetUser)
	verifyCrashValues(t, o.books, func(id uint32) (model.UserBook, bool) {
		return crashFind(t, s, id, (*userLibrary).bookIndex, func(l *userLibrary) []model.UserBook { return l.books })
	})
	verifyCrashValues(t, o.reads, func(id uint32) (model.ReadThrough, bool) {
		return crashFind(t, s, id, (*userLibrary).readIndex, func(l *userLibrary) []model.ReadThrough { return l.reads })
	})
	verifyCrashValues(t, o.logs, func(id uint32) (model.ProgressLog, bool) {
		return crashFind(t, s, id, (*userLibrary).logIndex, func(l *userLibrary) []model.ProgressLog { return l.logs })
	})
}
