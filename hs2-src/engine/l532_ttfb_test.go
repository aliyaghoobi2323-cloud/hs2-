package engine

import (
	"regexp"
	"strconv"
	"testing"
	"time"
)

func l532Reset() {
	for k := range l532Stat.h {
		for i := range l532Stat.h[k].b {
			l532Stat.h[k].b[i].Store(0)
		}
		l532Stat.max[k].Store(0)
	}
	l532Stat.heavy.Store(0)
}

// The minute line's percentiles are those of the observations (within the
// histogram's ~12 %), and the next line counts only what came after.
func TestL532Quantiles(t *testing.T) {
	l532Reset()
	defer l532Reset()
	var last [l532N]l532Snap
	var lh uint64
	l532Line(&last, &lh)
	// 1000 values 1..1000 ms: p50 500, p90 900, p99 990, p999 999, max 1000.
	for i := 1; i <= 1000; i++ {
		l532Obs(l532Full, uint64(i)*1000)
	}
	s := l532Line(&last, &lh)
	re := regexp.MustCompile(`full p50/p90/p99/p999/max ([0-9.]+)/([0-9.]+)/([0-9.]+)/([0-9.]+)/([0-9.]+)`)
	g := re.FindStringSubmatch(s)
	if g == nil {
		t.Fatalf("no full field: %s", s)
	}
	want := []float64{500, 900, 990, 999, 1000}
	for i, w := range want {
		v, _ := strconv.ParseFloat(g[i+1], 64)
		if v < w*0.97 || v > w*1.03 {
			t.Errorf("field %d = %v, want ~%v (%s)", i, v, w, s)
		}
	}
	if !regexp.MustCompile(` n=1000 `).MatchString(s) {
		t.Errorf("count: %s", s)
	}
	if s2 := l532Line(&last, &lh); s2 != "" {
		t.Errorf("empty minute logged: %s", s2)
	}
	l532Obs(l532Full, 50000)
	if s3 := l532Line(&last, &lh); !regexp.MustCompile(` n=1 .*max [0-9.]+/[0-9.]+/[0-9.]+/[0-9.]+/50\.0 `).MatchString(s3) {
		t.Errorf("delta line: %s", s3)
	}
}

// Per conn: one full sample at the first byte only, req from the first Write,
// a byte before the arm drops the conn, the exit side never counts.
func TestL532Conn(t *testing.T) {
	l532Reset()
	defer l532Reset()
	cnt := func(k int) uint64 { return l532Stat.h[k].snapshot().Count() }
	m := &mConn{iran: true}
	m.l532Start(time.Now().Add(-30*time.Millisecond), 0)
	m.l532Write()
	m.l532Rx(nil)
	m.l532Rx(nil)
	if cnt(l532Full) != 1 || cnt(l532Req) != 1 || cnt(l532Hedge) != 1 || cnt(l532Open) != 1 || cnt(l532First) != 0 {
		t.Fatalf("counts full %d req %d hedge %d open %d first %d", cnt(l532Full), cnt(l532Req), cnt(l532Hedge), cnt(l532Open), cnt(l532First))
	}
	if v, _ := l532Stat.h[l532Full].snapshot().Quantile(.5); v < 26000 || v > 60000 {
		t.Errorf("full = %d us, want ~30000", v)
	}
	early := &mConn{iran: true}
	early.l532Rx(nil)
	early.l532Start(time.Now(), 0)
	early.l532Rx(nil)
	if cnt(l532Full) != 1 {
		t.Errorf("a byte before the arm counted: %d", cnt(l532Full))
	}
	ex := &mConn{}
	ex.l532Start(time.Now(), 0)
	ex.l532Write()
	ex.l532Rx(nil)
	if cnt(l532Full) != 1 {
		t.Errorf("exit conn counted")
	}
	hv := &mConn{iran: true}
	hv.l532Start(time.Now(), 0)
	hv.b311Heavy.Store(true)
	hv.l532Rx(nil)
	if cnt(l532Full) != 1 || l532Stat.heavy.Load() != 1 {
		t.Errorf("heavy: full %d heavy %d", cnt(l532Full), l532Stat.heavy.Load())
	}
}

// Every value lies in its bucket [lo, lo+w), and a bucket is at most ~6 %
// of its values wide.
func TestL532Buckets(t *testing.T) {
	for v := uint64(0); v < 1<<22; v = v*17/16 + 1 {
		i := l532Bucket(v)
		lo, w := l532Lo(i)
		if v < lo || v >= lo+w {
			t.Fatalf("v=%d bucket %d [%d,%d)", v, i, lo, lo+w)
		}
		if v >= 16 && float64(w) > 0.0625*float64(v)+1 {
			t.Fatalf("v=%d bucket width %d", v, w)
		}
	}
}
