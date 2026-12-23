package engine

import (
	"fmt"
	"math"
	"runtime/metrics"
	"sync"
)

// l574: the collector's part of the minute's mem: line (always on, log only;
// runtime/metrics does not stop the world): since the last line, the number of
// GC cycles, the CPU of the background mark workers and of the mark assists
// (allocating goroutines made to mark), the longest stop of the world, and how
// long ready goroutines waited for a P (p99, p99.9, bucket upper bounds, and
// the count over 10 ms).
// Lab3 l574 asked whether the latency jumps beside a cycle are its doing; this
// line answers the same question in production, where gctrace is not on.
var l574GCNames = []string{
	"/gc/cycles/total:gc-cycles",
	"/cpu/classes/gc/mark/dedicated:cpu-seconds",
	"/cpu/classes/gc/mark/assist:cpu-seconds",
	"/sched/pauses/total/gc:seconds",
	"/sched/latencies:seconds",
}

type l574GCSnap struct {
	cycles         uint64
	mark, assist   float64
	pause, latency *metrics.Float64Histogram
}

var l574GCLast struct {
	mu sync.Mutex
	s  l574GCSnap
}

func l574GCRead() (r l574GCSnap) {
	s := make([]metrics.Sample, len(l574GCNames))
	for i, n := range l574GCNames {
		s[i].Name = n
	}
	metrics.Read(s)
	if s[0].Value.Kind() == metrics.KindUint64 {
		r.cycles = s[0].Value.Uint64()
	}
	for i, p := range []*float64{&r.mark, &r.assist} {
		if s[1+i].Value.Kind() == metrics.KindFloat64 {
			*p = s[1+i].Value.Float64()
		}
	}
	for i, p := range []**metrics.Float64Histogram{&r.pause, &r.latency} {
		if s[3+i].Value.Kind() == metrics.KindFloat64Histogram {
			*p = s[3+i].Value.Float64Histogram()
		}
	}
	return r
}

// l574HistDiff: b's counts minus a's (a nil: b's own).
func l574HistDiff(a, b *metrics.Float64Histogram) (counts []uint64, total uint64) {
	if b == nil {
		return nil, 0
	}
	counts = make([]uint64, len(b.Counts))
	for i, c := range b.Counts {
		if a != nil && i < len(a.Counts) && c >= a.Counts[i] {
			c -= a.Counts[i]
		}
		counts[i] = c
		total += c
	}
	return counts, total
}

// l574HistQ: the upper bound of the bucket holding quantile q, in ms (the
// lower bound for the open last bucket; 0: no samples).
func l574HistQ(buckets []float64, counts []uint64, total uint64, q float64) float64 {
	if total == 0 {
		return 0
	}
	want, sum := uint64(math.Ceil(q*float64(total))), uint64(0)
	for i, c := range counts {
		if sum += c; sum >= want {
			if v := buckets[i+1]; !math.IsInf(v, 1) {
				return v * 1e3
			}
			return buckets[i] * 1e3
		}
	}
	return 0
}

func l574GCFormat(a, b l574GCSnap) string {
	s := fmt.Sprintf(" · gc n=%d mark=%.2fs assist=%.2fs", b.cycles-a.cycles, b.mark-a.mark, b.assist-a.assist)
	if c, n := l574HistDiff(a.pause, b.pause); n > 0 {
		s += fmt.Sprintf(" stwmax=%.2fms", l574HistQ(b.pause.Buckets, c, n, 1))
	}
	if c, n := l574HistDiff(a.latency, b.latency); n > 0 {
		over := uint64(0)
		for i, k := range c {
			if b.latency.Buckets[i] >= 0.01 {
				over += k
			}
		}
		s += fmt.Sprintf(" schedwait p99=%.2fms p999=%.2fms over10ms=%d of %d", l574HistQ(b.latency.Buckets, c, n, .99),
			l574HistQ(b.latency.Buckets, c, n, .999), over, n)
	}
	return s
}

func l574GCLine() string {
	b := l574GCRead()
	l574GCLast.mu.Lock()
	defer l574GCLast.mu.Unlock()
	s := l574GCFormat(l574GCLast.s, b)
	l574GCLast.s = b
	return s
}
