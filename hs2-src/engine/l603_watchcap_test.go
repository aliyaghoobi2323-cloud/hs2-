package engine

import (
	"fmt"
	"runtime"
	"testing"
	"time"
)

func TestL603CapFrom(t *testing.T) {
	for _, c := range []struct {
		v    string
		ram  int64
		want int64
	}{{"", 0, 20000}, {"", 1 << 30, 20000}, {"", 4 << 30, 65536}, {"", 8 << 30, 131072}, {"", 64 << 30, 200000},
		{"0", 8 << 30, 20000}, {"70000", 0, 70000}, {"x", 8 << 30, 131072}, {"-1", 8 << 30, 131072}} {
		if got := l603CapFrom(c.v, func() int64 { return c.ram }); got != c.want {
			t.Errorf("%q ram %d: %d, want %d", c.v, c.ram, got, c.want)
		}
	}
}

// l603Fill puts n connections with one lone copy each on the watch list.
func l603Fill(t testing.TB, n int) []*mConn {
	ms := make([]*mConn, n)
	mtr := make([]*linkMeter, 160)
	for i := range mtr {
		mtr[i] = &linkMeter{}
	}
	o1, o2, o3 := mconnSubResend.Load(), keepStallOn.Load(), stripeResend.Load()
	mconnSubResend.Store(true)
	keepStallOn.Store(true)
	stripeResend.Store(true)
	t.Cleanup(func() { mconnSubResend.Store(o1); keepStallOn.Store(o2); stripeResend.Store(o3) })
	now := ctrlNow()
	for i := range ms {
		m := &mConn{lite: true, iran: true, mode: planeLight, sendOff: 1000}
		a, b := &msub{m: m, idx: 0, dcMtr: mtr[i%160]}, &msub{m: m, idx: 1, dcMtr: mtr[(i+7)%160]}
		b.sent = []sentRec{{c: cs223Chunk(0, 1000), t: time.Now()}}
		m.subs = []*msub{a, b}
		m.primary.Store(b)
		m.mu.Lock()
		m.l596LoneLocked(0)
		m.l596T = now
		m.mu.Unlock()
		ms[i] = m
	}
	t.Cleanup(func() {
		for _, m := range ms {
			if m.l596Reg {
				l596Conns.Delete(m)
				l596N.Add(-1)
			}
		}
	})
	return ms
}

// A wide cut with 60000 connections: the old cap leaves 40000 of them without
// a watch, the new one none.
func TestL603WatchHolds60k(t *testing.T) {
	holdDarkcallLoop(t)
	l596Key(t, true)
	od, oc := darkcallOn.Load(), l603Cap.Load()
	darkcallOn.Store(true)
	t.Cleanup(func() { darkcallOn.Store(od); l603Cap.Store(oc) })
	for _, c := range []struct{ cap, full int64 }{{l603CapFrom("0", nil), 40000}, {l603CapFrom("", func() int64 { return 4 << 30 }), 0}} {
		t.Run(fmt.Sprint(c.cap), func(t *testing.T) {
			l603Cap.Store(c.cap)
			n0, f0 := l596N.Load(), l596Stat.full.Load()
			l603Fill(t, 60000)
			if got := int64(l596Stat.full.Load() - f0); got != c.full+n0 && got != c.full {
				t.Fatalf("%d connections refused, want %d", got, c.full)
			}
		})
	}
}

// Above l603Inline the sweep runs beside the loop and still looks at every
// member once a tick; calm members leave.
func TestL603SweepLooksAtAll(t *testing.T) {
	p32TxKeys(t, false) // l596Calm alone
	holdDarkcallLoop(t)
	l596Key(t, true)
	od, oc := darkcallOn.Load(), l603Cap.Load()
	darkcallOn.Store(true)
	l603Cap.Store(1 << 30)
	t.Cleanup(func() { darkcallOn.Store(od); l603Cap.Store(oc) })
	n0 := l596N.Load()
	ms := l603Fill(t, l603Inline+3000)
	v0 := l596Stat.visits.Load()
	done := l603Sweep(time.Now(), ctrlNow())
	if done == nil {
		t.Fatal("busy")
	}
	<-done
	if v := l596Stat.visits.Load() - v0; v < uint64(len(ms)) {
		t.Fatalf("%d of %d looked at", v, len(ms))
	}
	t0 := time.Now()
	l596Tick(t0, ctrlNow()+int64(2*l596Calm))
	eventually(t, "the calm ones leave", func() bool { return l596N.Load() <= n0 && !l603Busy.Load() })
	for _, m := range ms {
		m.mu.Lock()
		reg := m.l596Reg
		m.mu.Unlock()
		if reg {
			t.Fatal("still registered")
		}
	}
}

func BenchmarkL603Tick(b *testing.B) {
	darkcallLoopHold.Add(1)
	defer darkcallLoopHold.Add(-1)
	l596On.Store(true)
	darkcallOn.Store(true)
	l603Cap.Store(1 << 30)
	for _, dark := range []bool{false, true} {
		for _, n := range []int{20000, 60000, 100000} {
			b.Run(fmt.Sprintf("dark=%v/%d", dark, n), func(b *testing.B) {
				var a0, a1 runtime.MemStats
				h := func(s *msub) bool { return dark && s.idx == 1 }
				if dark { // the worst case: the live sub is no target either, every tick looks again
					l596SilentHook.Store(&h)
					defer l596SilentHook.Store(nil)
				}
				ms := l603Fill(b, n)
				if !ms[n-1].l596Reg {
					b.Fatal("not on the list")
				}
				runtime.GC()
				runtime.ReadMemStats(&a0)
				for _, m := range ms {
					l596Conns.Delete(m)
				}
				runtime.GC()
				runtime.ReadMemStats(&a1)
				for _, m := range ms {
					l596Conns.Store(m, struct{}{})
				}
				var loop time.Duration // how long the darkcall loop itself is held
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					nowc := ctrlNow()
					for _, m := range ms { // stay on the list
						m.l596T = nowc
					}
					t0 := time.Now()
					l596Tick(t0, nowc)
					loop += time.Since(t0)
					for l603Busy.Load() {
						time.Sleep(100 * time.Microsecond)
					}
				}
				b.ReportMetric(float64(loop.Microseconds())/float64(b.N), "loop-us")
				b.ReportMetric(float64(a0.HeapAlloc-a1.HeapAlloc)/float64(n), "B/member")
			})
		}
	}
}
