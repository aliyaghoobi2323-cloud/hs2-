package engine

import (
	"math"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
)

func TestL574GCFormat(t *testing.T) {
	bk := []float64{0, .001, .01, .1, math.Inf(1)}
	h := func(c ...uint64) *metrics.Float64Histogram {
		return &metrics.Float64Histogram{Counts: c, Buckets: bk}
	}
	a := l574GCSnap{cycles: 3, mark: 1, assist: .5, pause: h(3, 0, 0, 0), latency: h(1000, 0, 0, 7)}
	b := l574GCSnap{cycles: 5, mark: 2.5, assist: .75, pause: h(4, 1, 0, 0), latency: h(1980, 18, 2, 7)}
	if got, want := l574GCFormat(a, b), " · gc n=2 mark=1.50s assist=0.25s stwmax=10.00ms schedwait p99=10.00ms p999=100.00ms over10ms=2 of 1000"; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// Every name exists in this Go version, and a forced cycle is counted.
func TestL574GCRead(t *testing.T) {
	a := l574GCRead()
	runtime.GC()
	b := l574GCRead()
	if b.cycles <= a.cycles || b.pause == nil || b.latency == nil || b.mark <= 0 {
		t.Fatalf("a metric is missing: %+v", b)
	}
	if s := l574GCFormat(a, b); !strings.Contains(s, "schedwait p99=") {
		t.Fatal(s)
	}
}
