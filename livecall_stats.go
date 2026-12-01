package main

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// histogram keeps durations in exponential buckets (about 20 % apart) for
// percentiles without keeping samples.
type histogram struct {
	counts [histBuckets]int64
	n      int64
	max    time.Duration
}

const (
	histBuckets = 96
	histBase    = 10 * time.Microsecond
	histGrowth  = 1.2
)

func histBucket(d time.Duration) int {
	if d <= histBase {
		return 0
	}
	i := int(math.Log(float64(d)/float64(histBase))/math.Log(histGrowth)) + 1
	if i >= histBuckets {
		return histBuckets - 1
	}
	return i
}

func histUpper(i int) time.Duration {
	return time.Duration(float64(histBase) * math.Pow(histGrowth, float64(i)))
}

func (h *histogram) add(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.counts[histBucket(d)]++
	h.n++
	if d > h.max {
		h.max = d
	}
}

// quantile is the upper bound of the bucket holding the q-th sample.
func (h *histogram) quantile(q float64) time.Duration {
	if h.n == 0 {
		return 0
	}
	want := int64(math.Ceil(q * float64(h.n)))
	var seen int64
	for i, c := range h.counts {
		seen += c
		if seen >= want {
			if u := histUpper(i); u < h.max {
				return u
			}
			return h.max
		}
	}
	return h.max
}

func (h *histogram) summary() string {
	if h.n == 0 {
		return "none"
	}
	return fmt.Sprintf("p50=%s p99=%s max=%s n=%d", fmtDur(h.quantile(0.5)), fmtDur(h.quantile(0.99)), fmtDur(h.max), h.n)
}

func fmtDur(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%dus", d.Microseconds())
	case d < time.Second:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	default:
		return d.Round(time.Millisecond).String()
	}
}

// liveStats is the emitter's per-minute report (README: Logs): what it read and
// kept by event name, the read loop's lag, the queue, the batches, and the
// process's CPU and memory. Counts and timings only, never a number or name.
type liveStats struct {
	mu       sync.Mutex
	readBy   map[string]int64
	keptBy   map[string]int64
	counters map[string]int64
	lagHist  histogram
	loopHist histogram
	sendHist histogram
	outcomes [3]int64
	sent     int64
	depthNow int
	depthMax int
}

func newLiveStats() *liveStats {
	s := &liveStats{}
	s.resetLocked()
	return s
}

func (s *liveStats) resetLocked() {
	s.readBy = make(map[string]int64)
	s.keptBy = make(map[string]int64)
	s.counters = make(map[string]int64)
	s.lagHist, s.loopHist, s.sendHist = histogram{}, histogram{}, histogram{}
	s.outcomes = [3]int64{}
	s.sent = 0
	s.depthMax = s.depthNow
}

func (s *liveStats) read(name string) {
	s.mu.Lock()
	s.readBy[name]++
	s.mu.Unlock()
}

func (s *liveStats) kept(name string) {
	s.mu.Lock()
	s.keptBy[name]++
	s.mu.Unlock()
}

func (s *liveStats) count(name string) { s.add(name, 1) }

func (s *liveStats) add(name string, n int) {
	if n == 0 {
		return
	}
	s.mu.Lock()
	s.counters[name] += int64(n)
	s.mu.Unlock()
}

// lag records, for one event, the time from FreeSWITCH's stamp to the read
// loop finishing with it, and the read loop's own part, from reading
// the frame. FreeSWITCH's stamp clock runs up to about 20 ms behind the
// system's and its event socket delivers in ticks of about 20 ms, so the
// first holds a floor that isn't fs-api's; the second is what fs-api spends.
func (s *liveStats) lag(stampMicros int64, readAt time.Time) {
	now := time.Now()
	s.mu.Lock()
	if stampMicros > 0 {
		s.lagHist.add(now.Sub(time.UnixMicro(stampMicros)))
	}
	s.loopHist.add(now.Sub(readAt))
	s.mu.Unlock()
}

func (s *liveStats) depth(n int) {
	s.mu.Lock()
	s.depthNow = n
	if n > s.depthMax {
		s.depthMax = n
	}
	s.mu.Unlock()
}

func (s *liveStats) batch(o sendOutcome, took time.Duration, changes int, snapshot bool) {
	s.mu.Lock()
	s.outcomes[o]++
	s.sendHist.add(took)
	if o == sendAcked {
		s.sent += int64(changes)
	}
	if snapshot {
		s.counters["snapshot_parts_sent"]++
	}
	s.mu.Unlock()
}

// report formats the minute and starts the next one.
func (s *liveStats) report(cpu string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.readBy))
	var read, kept int64
	for n, c := range s.readBy {
		names = append(names, n)
		read += c
	}
	sort.Strings(names)
	var by []string
	for _, n := range names {
		kept += s.keptBy[n]
		by = append(by, fmt.Sprintf("%s %d/%d", n, s.keptBy[n], s.readBy[n]))
	}
	keys := make([]string, 0, len(s.counters))
	for k := range s.counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var other []string
	for _, k := range keys {
		other = append(other, k+"="+strconv.FormatInt(s.counters[k], 10))
	}
	line := fmt.Sprintf("minute: read=%d kept=%d [%s] lag %s loop %s | queue now=%d max=%d | batches ok=%d refused=%d retried=%d changes_sent=%d latency %s | %s",
		read, kept, strings.Join(by, ", "), s.lagHist.summary(), s.loopHist.summary(), s.depthNow, s.depthMax,
		s.outcomes[sendAcked], s.outcomes[sendRefused], s.outcomes[sendRetry], s.sent, s.sendHist.summary(), cpu)
	if len(other) > 0 {
		line += " | " + strings.Join(other, " ")
	}
	s.resetLocked()
	return line
}

// procUsage measures the process's CPU (percent of one core over the
// interval) and resident memory, for the emitter's budget (README: Budget).
type procUsage struct {
	lastCPU  time.Duration
	lastWall time.Time
}

func (u *procUsage) sample(now time.Time) string {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return "cpu=unknown (" + err.Error() + ")"
	}
	cpu := time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	out := "cpu=n/a"
	if !u.lastWall.IsZero() {
		if wall := now.Sub(u.lastWall); wall > 0 {
			out = fmt.Sprintf("cpu=%.2f%%", 100*float64(cpu-u.lastCPU)/float64(wall))
		}
	}
	u.lastCPU, u.lastWall = cpu, now
	return out + " rss=" + residentMB()
}

// residentMB reads the resident set from /proc (Linux, the call servers).
func residentMB() string {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return "unknown"
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return "unknown"
	}
	pages, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1fMB", float64(pages*int64(os.Getpagesize()))/(1<<20))
}
