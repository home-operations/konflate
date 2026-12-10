package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A render that can't fit in konflate's memory limit doesn't always die fast.
// The cgroup sits at its limit, the kernel evicts konflate's own code pages to
// make room, and konflate crawls on page faults: it stops answering HTTP, and
// the kernel's OOM killer holds off for as long as anything is left to
// reclaim, which can be many minutes. The memory stall watch notices that
// state from the kernel's pressure stall information (PSI) and exits, so
// konflate restarts instead of hanging.
const (
	// memoryStallFull is the share of time, averaged over the kernel's 10 s
	// window, that every task in konflate's cgroup is stalled on memory (PSI
	// "full avg10") at or above which konflate counts as stalled. A burst of
	// renders that fits, even within a few percent of the limit, reads 0; a
	// render that can't fit reads above 80.
	memoryStallFull = 50.0
	// memoryStallFor is how long full avg10 must stay at or above
	// memoryStallFull before konflate exits. The average itself takes several
	// seconds of heavy stall to get there, and the watch slows down with
	// everything else, so konflate exits some 20 to 30 s into a stall: before
	// the chart's liveness probe (three missed checks 20 s apart) would act.
	memoryStallFor = 10 * time.Second
	// memoryStallEvery is how often the pressure is read.
	memoryStallEvery = 2 * time.Second
)

// watchMemoryStall starts the memory stall watch when konflate's cgroup
// reports memory pressure; without it (cgroup v1, or PSI disabled) there is
// nothing to watch. ctx should outlive a graceful shutdown, which waits for
// the in-flight renders: a stall holds those up too.
func (s *Server) watchMemoryStall(ctx context.Context) {
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		s.log.Debug("memory stall watch off", "error", err)
		return
	}
	path := memoryPressurePath("/sys/fs/cgroup", string(cgroup))
	if path == "" {
		s.log.Debug("memory stall watch off: no cgroup v2 memory pressure")
		return
	}
	w := &memoryStallWatch{
		path: path, threshold: memoryStallFull, sustain: memoryStallFor, every: memoryStallEvery,
		inFlight: s.queue.inFlight, exit: os.Exit, log: s.log,
	}
	go w.run(ctx)
}

// memoryStallWatch exits the process once its cgroup has been stalled on
// memory for a while (see memoryStallFull). A graceful shutdown can't help:
// it waits for renders that are themselves stalled.
type memoryStallWatch struct {
	path      string // the cgroup's memory.pressure file
	threshold float64
	sustain   time.Duration
	every     time.Duration
	inFlight  func() []int // the PRs rendering or queued, for the log line
	exit      func(code int)
	log       *slog.Logger

	since   time.Time // when the current stall was first read; zero outside one
	failing bool      // the last read failed
}

// run reads the pressure every w.every until ctx ends, and exits once check
// reports a stall that has lasted.
func (w *memoryStallWatch) run(ctx context.Context) {
	ticker := time.NewTicker(w.every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if w.check(now) {
				w.exit(1)
				return
			}
		}
	}
}

// check reads the pressure once, at now, and reports whether it has stayed at
// or above w.threshold for w.sustain. A failed read counts as no stall: it
// logs the first failure of a run of them.
func (w *memoryStallWatch) check(now time.Time) bool {
	full, err := readMemoryStall(w.path)
	if err != nil {
		if !w.failing {
			w.log.Warn("memory stall watch can't read the pressure", "error", err)
		}
		w.failing, w.since = true, time.Time{}
		return false
	}
	w.failing = false
	if full < w.threshold {
		w.since = time.Time{}
		return false
	}
	if w.since.IsZero() {
		w.since = now
	}
	stalled := now.Sub(w.since)
	if stalled < w.sustain {
		return false
	}
	w.log.Error("konflate is stalled on memory; exiting so it restarts",
		"psi_full_avg10", full, "stalled", stalled.Round(time.Second), "in_flight", w.inFlight())
	return true
}

// memoryPressurePath returns the memory.pressure file, under the cgroupfs
// mount root, of the cgroup v2 that procSelfCgroup (the contents of
// /proc/self/cgroup) names, or "" when there is none or it can't be read:
// cgroup v1, or PSI disabled, where the file can exist but every read fails.
// In a container with its own cgroup namespace that is the container's
// cgroup. It takes no context: os.ReadFile can't be cancelled.
func memoryPressurePath(root, procSelfCgroup string) string {
	for line := range strings.Lines(procSelfCgroup) {
		rel, ok := strings.CutPrefix(strings.TrimSpace(line), "0::")
		if !ok {
			continue
		}
		path := filepath.Join(root, rel, "memory.pressure")
		if _, err := readMemoryStall(path); err != nil {
			return ""
		}
		return path
	}
	return ""
}

// readMemoryStall returns the "full avg10" figure of a memory.pressure file.
// It takes no context: os.ReadFile can't be cancelled, and run checks its
// context between reads.
func readMemoryStall(path string) (float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("server: read memory pressure: %w", err)
	}
	return parseMemoryStall(string(data))
}

// parseMemoryStall returns the "full avg10" figure of memory.pressure content:
//
//	some avg10=0.00 avg60=0.00 avg300=0.00 total=0
//	full avg10=0.00 avg60=0.00 avg300=0.00 total=0
func parseMemoryStall(content string) (float64, error) {
	for line := range strings.Lines(content) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "full" {
			continue
		}
		value, ok := strings.CutPrefix(fields[1], "avg10=")
		if !ok {
			break
		}
		full, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return 0, fmt.Errorf("server: memory pressure avg10: %w", err)
		}
		return full, nil
	}
	return 0, errors.New("server: memory pressure has no full avg10")
}
