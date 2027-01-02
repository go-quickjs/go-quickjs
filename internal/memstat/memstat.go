// Package memstat reads what a process's memory and its collector have
// cost: the most memory the process has had resident (PeakRSS), and the
// collector's work from runtime/metrics (ReadGC) -- the CPU each of its
// classes took, the cycles, the heap left live and scannable -- which the
// benchmark runner and the conformance run print, so that a change that
// keeps memory longer, or has the collector mark more, shows in their
// output beside its time. A test that holds a process to a bound reads the
// most memory it has held (PeakHeld), which is without what it has given back.
package memstat

import (
	"fmt"
	"runtime/metrics"
	"time"
)

// GC is the collector's work as runtime/metrics counts it. Its CPU
// figures are the runtime's estimates, made at each cycle's end.
type GC struct {
	// MarkAssist, MarkDedicated and MarkIdle are the CPU the mark phase
	// took in allocating goroutines' assists, in its dedicated workers and
	// on idle Ps; Pause the CPU of the stop-the-world pauses; Total all of
	// it, the sweeping and scavenging's included.
	MarkAssist, MarkDedicated, MarkIdle, Pause, Total time.Duration
	// Cycles counts the cycles completed.
	Cycles uint64
	// Live is the heap the last cycle marked live; Scannable the heap,
	// stacks and globals the next one would scan.
	Live, Scannable uint64
	// Marked is the bytes the cycles marked, summed (StartMarked).
	Marked uint64
}

var gcNames = []string{
	"/cpu/classes/gc/mark/assist:cpu-seconds",
	"/cpu/classes/gc/mark/dedicated:cpu-seconds",
	"/cpu/classes/gc/mark/idle:cpu-seconds",
	"/cpu/classes/gc/pause:cpu-seconds",
	"/cpu/classes/gc/total:cpu-seconds",
	"/gc/cycles/total:gc-cycles",
	"/gc/heap/live:bytes",
	"/gc/scan/heap:bytes",
	"/gc/scan/stack:bytes",
	"/gc/scan/globals:bytes",
}

// ReadGC reads the collector's work so far.
func ReadGC() GC {
	s := make([]metrics.Sample, len(gcNames))
	for i, n := range gcNames {
		s[i].Name = n
	}
	metrics.Read(s)
	sec := func(i int) time.Duration {
		if s[i].Value.Kind() != metrics.KindFloat64 {
			return 0
		}
		return time.Duration(s[i].Value.Float64() * float64(time.Second))
	}
	u := func(i int) uint64 {
		if s[i].Value.Kind() != metrics.KindUint64 {
			return 0
		}
		return s[i].Value.Uint64()
	}
	return GC{
		MarkAssist: sec(0), MarkDedicated: sec(1), MarkIdle: sec(2), Pause: sec(3), Total: sec(4),
		Cycles: u(5), Live: u(6), Scannable: u(7) + u(8) + u(9), Marked: Marked(),
	}
}

// Sub is g's work since b: its CPU and cycles less b's, its heap figures
// g's own.
func (g GC) Sub(b GC) GC {
	g.MarkAssist -= b.MarkAssist
	g.MarkDedicated -= b.MarkDedicated
	g.MarkIdle -= b.MarkIdle
	g.Pause -= b.Pause
	g.Total -= b.Total
	g.Cycles -= b.Cycles
	g.Marked -= b.Marked
	return g
}

// Mark is the mark phase's CPU, its three classes together.
func (g GC) Mark() time.Duration { return g.MarkAssist + g.MarkDedicated + g.MarkIdle }

// String is g as a line's figures: the bytes marked and the cycles, the
// mark CPU and its classes, the pauses', the collector's in all, and the
// live and scannable heap in MB.
func (g GC) String() string {
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	return fmt.Sprintf("marked %.1f MB in %d cycles, mark %.1f ms (assist %.1f, dedicated %.1f, idle %.1f), pause %.1f ms, gc %.1f ms, live %.1f MB, scannable %.1f MB",
		float64(g.Marked)/(1<<20), g.Cycles, ms(g.Mark()), ms(g.MarkAssist), ms(g.MarkDedicated), ms(g.MarkIdle), ms(g.Pause), ms(g.Total),
		float64(g.Live)/(1<<20), float64(g.Scannable)/(1<<20))
}
