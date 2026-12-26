//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// linuxUserHZ is USER_HZ on standard Linux amd64/arm64 kernels.
	linuxUserHZ = 100.0
	sectorBytes = 512.0

	diskDevRetryTicks = 10
	findmntTimeout    = 2 * time.Second
)

type procStatSnap struct {
	utime uint64
	stime uint64
	has   bool
}

type hostStatSnap struct {
	total  uint64
	iowait uint64
	steal  uint64
	has    bool
}

type procIOSnap struct {
	readBytes  uint64
	writeBytes uint64
	has        bool
}

type diskStatSnap struct {
	reads        uint64
	writes       uint64
	readSectors  uint64
	writeSectors uint64
	readTimeMS   uint64
	writeTimeMS  uint64
	has          bool
}

type osSampler struct {
	pid               int
	dataPath          string
	diskDev           string
	diskDevErr        string
	diskDevRetryAfter int

	prevProc procStatSnap
	prevHost hostStatSnap
	prevIO   procIOSnap
	prevDisk diskStatSnap
}

func newOSSampler(pid int, dataPath string) *osSampler {
	if dataPath == "" {
		dataPath = "."
	}
	s := &osSampler{
		pid:      pid,
		dataPath: dataPath,
	}
	s.refreshDiskDevice()
	return s
}

func (s *osSampler) refreshDiskDevice() {
	dev, err := detectDiskDevice(s.dataPath)
	if err != nil {
		s.diskDev = ""
		s.diskDevErr = err.Error()
		s.diskDevRetryAfter = diskDevRetryTicks
		return
	}
	s.diskDev = dev
	s.diskDevErr = ""
	s.diskDevRetryAfter = 0
}

func notifyFlightSignal() (<-chan struct{}, func()) {
	sigCh := make(chan os.Signal, 1)
	out := make(chan struct{}, 1)
	done := make(chan struct{})
	signal.Notify(sigCh, syscall.SIGUSR1)
	go func() {
		defer close(done)
		for range sigCh {
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	stop := func() {
		signal.Stop(sigCh)
		close(sigCh)
		<-done
	}
	return out, stop
}

func (s *osSampler) sample(intervalSec float64) (ProcMetrics, DiskMetrics, float64, error) {
	var pm ProcMetrics
	var dm DiskMetrics
	var errs []error

	if s.pid > 0 {
		if err := readProcStatus(s.pid, &pm); err != nil {
			errs = append(errs, err)
		}
		if err := readProcSmapsRollup(s.pid, &pm); err != nil && !isIgnorableProcErr(err) {
			errs = append(errs, err)
		}
		if err := s.readProcStat(intervalSec, &pm); err != nil {
			errs = append(errs, err)
		}
		if err := s.readProcIO(intervalSec, &pm); err != nil && !isIgnorableProcErr(err) {
			errs = append(errs, err)
		}
		if fdCount, err := readProcFDCount(s.pid); err != nil {
			if !isIgnorableProcErr(err) {
				errs = append(errs, err)
			}
		} else {
			pm.FDCount = fdCount
		}
	}

	if err := s.readHostStat(&pm); err != nil {
		errs = append(errs, err)
	}

	if s.diskDev == "" {
		if s.diskDevRetryAfter > 0 {
			s.diskDevRetryAfter--
		}
		if s.diskDevRetryAfter == 0 {
			s.refreshDiskDevice()
		}
	}
	if s.diskDev != "" {
		if err := s.readDiskStats(intervalSec, &dm); err != nil {
			dm.DeviceErr = err.Error()
			errs = append(errs, err)
		}
	} else if s.diskDevErr != "" {
		dm.DeviceErr = s.diskDevErr
	}

	diskFreePct := -1.0
	dataPath := s.dataPath
	if dataPath == "" {
		dataPath = "."
	}
	paths := []string{dataPath}
	if filepath.Clean(dataPath) != "/" {
		paths = append(paths, "/")
	}
	var statfsErrs []error
	minFree := -1.0
	for _, p := range paths {
		pct, err := statfsFreePct(p)
		if err != nil {
			statfsErrs = append(statfsErrs, err)
			continue
		}
		if minFree < 0 || pct < minFree {
			minFree = pct
		}
	}
	if len(statfsErrs) > 0 {
		// Fail closed if either dataPath or "/" cannot be statfs'd.
		diskFreePct = -1.0
		errs = append(errs, statfsErrs...)
	} else {
		diskFreePct = minFree
	}

	return pm, dm, diskFreePct, errors.Join(errs...)
}

func statfsFreePct(path string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1, fmt.Errorf("statfs %q: %w", path, err)
	}
	if st.Blocks == 0 {
		return -1, fmt.Errorf("statfs %q: total blocks is 0", path)
	}
	return float64(st.Bavail) / float64(st.Blocks) * 100.0, nil
}

func isIgnorableProcErr(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOENT)
}

func readProcStatus(pid int, pm *ProcMetrics) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return fmt.Errorf("read /proc/%d/status: %w", pid, err)
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("RssAnon:")) {
			if kb, ok := parseProcKiB(line[len("RssAnon:"):]); ok {
				pm.RSSAnonBytes = kb * 1024
			}
		} else if bytes.HasPrefix(line, []byte("Threads:")) {
			fields := bytes.Fields(line[len("Threads:"):])
			if len(fields) > 0 {
				if n, pErr := strconv.Atoi(string(fields[0])); pErr == nil {
					pm.Threads = n
				}
			}
		}
	}
	return nil
}

func readProcSmapsRollup(pid int, pm *ProcMetrics) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return fmt.Errorf("read /proc/%d/smaps_rollup: %w", pid, err)
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		switch {
		case bytes.HasPrefix(line, []byte("Rss:")):
			if kb, ok := parseProcKiB(line[len("Rss:"):]); ok {
				pm.SmapsRSSBytes = kb * 1024
			}
		case bytes.HasPrefix(line, []byte("Pss:")):
			if kb, ok := parseProcKiB(line[len("Pss:"):]); ok {
				pm.SmapsPSSBytes = kb * 1024
			}
		case bytes.HasPrefix(line, []byte("Private_Dirty:")):
			if kb, ok := parseProcKiB(line[len("Private_Dirty:"):]); ok {
				pm.PrivateDirtyBytes = kb * 1024
			}
		case bytes.HasPrefix(line, []byte("Swap:")):
			if kb, ok := parseProcKiB(line[len("Swap:"):]); ok {
				pm.SwapBytes = kb * 1024
			}
		}
	}
	return nil
}

func parseProcKiB(rest []byte) (int64, bool) {
	fields := bytes.Fields(rest)
	if len(fields) == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(string(fields[0]), 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func (s *osSampler) readProcStat(intervalSec float64, pm *ProcMetrics) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", s.pid))
	if err != nil {
		return fmt.Errorf("read /proc/%d/stat: %w", s.pid, err)
	}
	// Parse strictly past the last ')' so comm names containing spaces or
	// parentheses never shift field indices.
	rparen := bytes.LastIndexByte(raw, ')')
	if rparen < 0 || rparen+1 >= len(raw) {
		return fmt.Errorf("malformed /proc/%d/stat", s.pid)
	}
	fields := bytes.Fields(raw[rparen+1:])
	// fields[0] is field 3 (state); utime is field 14 (idx 11), stime is field 15 (idx 12).
	if len(fields) < 13 {
		return fmt.Errorf("short /proc/%d/stat (%d fields after comm)", s.pid, len(fields))
	}
	utime, err := strconv.ParseUint(string(fields[11]), 10, 64)
	if err != nil {
		return fmt.Errorf("parse utime: %w", err)
	}
	stime, err := strconv.ParseUint(string(fields[12]), 10, 64)
	if err != nil {
		return fmt.Errorf("parse stime: %w", err)
	}
	if s.prevProc.has && intervalSec > 0 {
		dU := deltaU64(utime, s.prevProc.utime)
		dS := deltaU64(stime, s.prevProc.stime)
		pm.CPUUserPct = float64(dU) / linuxUserHZ / intervalSec * 100.0
		pm.CPUSysPct = float64(dS) / linuxUserHZ / intervalSec * 100.0
	}
	s.prevProc = procStatSnap{utime: utime, stime: stime, has: true}
	return nil
}

func (s *osSampler) readHostStat(pm *ProcMetrics) error {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return fmt.Errorf("read /proc/stat: %w", err)
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte("cpu ")) {
			continue
		}
		fields := bytes.Fields(line[4:])
		if len(fields) < 8 {
			return fmt.Errorf("short /proc/stat cpu line (%d fields)", len(fields))
		}
		var vals [8]uint64
		var total uint64
		for i := range 8 {
			v, pErr := strconv.ParseUint(string(fields[i]), 10, 64)
			if pErr != nil {
				return fmt.Errorf("parse /proc/stat field %d: %w", i, pErr)
			}
			vals[i] = v
			total += v
		}
		// fields[4] is iowait, fields[7] is steal. guest/guest_nice are already
		// included in user/nice on Linux and must not be added to total.
		iowait := vals[4]
		steal := vals[7]
		if s.prevHost.has {
			dTotal := deltaU64(total, s.prevHost.total)
			if dTotal > 0 {
				pm.HostIOWaitPct = float64(deltaU64(iowait, s.prevHost.iowait)) / float64(dTotal) * 100.0
				pm.HostStealPct = float64(deltaU64(steal, s.prevHost.steal)) / float64(dTotal) * 100.0
			}
		}
		s.prevHost = hostStatSnap{total: total, iowait: iowait, steal: steal, has: true}
		return nil
	}
	return errors.New("aggregate cpu line not found in /proc/stat")
}

func (s *osSampler) readProcIO(intervalSec float64, pm *ProcMetrics) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", s.pid))
	if err != nil {
		return fmt.Errorf("read /proc/%d/io: %w", s.pid, err)
	}
	var readBytes, writeBytes uint64
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("read_bytes:")) {
			fields := bytes.Fields(line[len("read_bytes:"):])
			if len(fields) > 0 {
				if v, pErr := strconv.ParseUint(string(fields[0]), 10, 64); pErr == nil {
					readBytes = v
				}
			}
		} else if bytes.HasPrefix(line, []byte("write_bytes:")) {
			fields := bytes.Fields(line[len("write_bytes:"):])
			if len(fields) > 0 {
				if v, pErr := strconv.ParseUint(string(fields[0]), 10, 64); pErr == nil {
					writeBytes = v
				}
			}
		}
	}
	if s.prevIO.has && intervalSec > 0 {
		pm.IOReadMBS = float64(deltaU64(readBytes, s.prevIO.readBytes)) / bytesPerMiB / intervalSec
		pm.IOWriteMBS = float64(deltaU64(writeBytes, s.prevIO.writeBytes)) / bytesPerMiB / intervalSec
	}
	s.prevIO = procIOSnap{readBytes: readBytes, writeBytes: writeBytes, has: true}
	return nil
}

func readProcFDCount(pid int) (int, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return 0, fmt.Errorf("open /proc/%d/fd: %w", pid, err)
	}
	defer func() { _ = f.Close() }()
	// Readdirnames avoids statting every fd symlink under /proc/<pid>/fd.
	names, err := f.Readdirnames(-1)
	if err != nil {
		return 0, fmt.Errorf("readdirnames /proc/%d/fd: %w", pid, err)
	}
	return len(names), nil
}

func detectDiskDevice(dataPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), findmntTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "findmnt", "-no", "SOURCE", "-T", dataPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("findmnt %q: %w (%s)", dataPath, err, msg)
		}
		return "", fmt.Errorf("findmnt %q: %w", dataPath, err)
	}
	src := strings.TrimSpace(string(out))
	if src == "" {
		return "", fmt.Errorf("findmnt %q: empty source", dataPath)
	}
	if resolved, rErr := filepath.EvalSymlinks(src); rErr == nil {
		src = resolved
	}
	if !strings.HasPrefix(src, "/dev/") {
		return "", fmt.Errorf("findmnt %q: non-block source %q", dataPath, src)
	}
	dev := strings.TrimPrefix(src, "/dev/")
	if dev == "" || strings.Contains(dev, "/") {
		return "", fmt.Errorf("findmnt %q: unsupported device path %q", dataPath, src)
	}
	base := stripPartitionSuffix(dev)
	diskstats, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return "", fmt.Errorf("read /proc/diskstats for device %q: %w", base, err)
	}
	if base != dev && diskstatsContains(diskstats, base) {
		return base, nil
	}
	if diskstatsContains(diskstats, dev) {
		return dev, nil
	}
	return "", fmt.Errorf("device %q (base %q) not found in /proc/diskstats", dev, base)
}

func stripPartitionSuffix(dev string) string {
	if dev == "" {
		return ""
	}
	// Trim trailing digits.
	end := len(dev)
	for end > 0 && dev[end-1] >= '0' && dev[end-1] <= '9' {
		end--
	}
	if end == len(dev) || end == 0 {
		return dev
	}
	// Devices with numeric namespace suffixes only use "p<digits>" for partitions:
	// nvme0n1p1 -> nvme0n1, mmcblk0p1 -> mmcblk0, loop0p1 -> loop0.
	if strings.HasPrefix(dev, "nvme") || strings.HasPrefix(dev, "mmcblk") || strings.HasPrefix(dev, "loop") {
		if dev[end-1] == 'p' && end >= 2 && dev[end-2] >= '0' && dev[end-2] <= '9' {
			return dev[:end-1]
		}
		return dev
	}
	// vda1 -> vda, sda1 -> sda, xvda1 -> xvda
	if dev[end-1] >= 'a' && dev[end-1] <= 'z' {
		return dev[:end]
	}
	return dev
}

func diskstatsContains(raw []byte, dev string) bool {
	target := []byte(dev)
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		fields := bytes.Fields(line)
		if len(fields) >= 14 && bytes.Equal(fields[2], target) {
			return true
		}
	}
	return false
}

func (s *osSampler) readDiskStats(intervalSec float64, dm *DiskMetrics) error {
	raw, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return fmt.Errorf("read /proc/diskstats: %w", err)
	}
	target := []byte(s.diskDev)
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		fields := bytes.Fields(line)
		if len(fields) < 14 || !bytes.Equal(fields[2], target) {
			continue
		}
		reads, err1 := strconv.ParseUint(string(fields[3]), 10, 64)
		readSectors, err2 := strconv.ParseUint(string(fields[5]), 10, 64)
		readTimeMS, err3 := strconv.ParseUint(string(fields[6]), 10, 64)
		writes, err4 := strconv.ParseUint(string(fields[7]), 10, 64)
		writeSectors, err5 := strconv.ParseUint(string(fields[9]), 10, 64)
		writeTimeMS, err6 := strconv.ParseUint(string(fields[10]), 10, 64)
		if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
			return fmt.Errorf("parse /proc/diskstats for %q: %w", s.diskDev, err)
		}
		dm.Device = s.diskDev
		if s.prevDisk.has && intervalSec > 0 {
			dReads := deltaU64(reads, s.prevDisk.reads)
			dWrites := deltaU64(writes, s.prevDisk.writes)
			dReadSec := deltaU64(readSectors, s.prevDisk.readSectors)
			dWriteSec := deltaU64(writeSectors, s.prevDisk.writeSectors)
			dReadMS := deltaU64(readTimeMS, s.prevDisk.readTimeMS)
			dWriteMS := deltaU64(writeTimeMS, s.prevDisk.writeTimeMS)

			dm.ReadIOPS = float64(dReads) / intervalSec
			dm.WriteIOPS = float64(dWrites) / intervalSec
			dm.ReadMBS = float64(dReadSec) * sectorBytes / bytesPerMiB / intervalSec
			dm.WriteMBS = float64(dWriteSec) * sectorBytes / bytesPerMiB / intervalSec
			if dReads > 0 {
				dm.RAwaitMS = float64(dReadMS) / float64(dReads)
			}
			if dWrites > 0 {
				dm.WAwaitMS = float64(dWriteMS) / float64(dWrites)
			}
		}
		s.prevDisk = diskStatSnap{
			reads:        reads,
			writes:       writes,
			readSectors:  readSectors,
			writeSectors: writeSectors,
			readTimeMS:   readTimeMS,
			writeTimeMS:  writeTimeMS,
			has:          true,
		}
		return nil
	}
	return fmt.Errorf("device %q not found in /proc/diskstats", s.diskDev)
}
