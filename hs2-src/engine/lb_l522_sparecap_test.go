package engine

import (
	"net"
	"testing"
	"time"
)

func setL522SpareCap(t *testing.T, on bool) {
	t.Helper()
	old := l522SpareCap.Load()
	l522SpareCap.Store(on)
	t.Cleanup(func() { l522SpareCap.Store(old) })
}

// Key on: no past-cap spare while the pool's slots are above the edge's
// target; at or under it the spare starts as before. Key off: rc15p8.
func TestL522SpareCap(t *testing.T) {
	old := lbFillPct
	lbFillPct = 25
	t.Cleanup(func() { lbFillPct = old })
	oldPct := l522SpareCapPct.Load() // rc15p10: default PCT 25; this test runs at PCT 0 (the target itself)
	l522SpareCapPct.Store(0)
	t.Cleanup(func() { l522SpareCapPct.Store(oldPct) })
	for _, on := range []bool{false, true} {
		setL522SpareCap(t, on)
		tp := newTestPool(t, 1, 28)
		tp.setTarget(20)
		eventually(t, "20 links", func() bool { return tp.liveCount() == 20 })
		// at the target: a past-cap spare starts either way (21 > 20 after it)
		if n := tp.addSparePast(); n != 1 {
			t.Fatalf("on=%v: at the target the spare was refused", on)
		}
		eventually(t, "spare dialed", func() bool { return tp.liveCount() == tp.slots() })
		c0 := l522Stat.capped.Load()
		got := 0
		for i := 0; i < 5; i++ {
			got += tp.addSparePast()
			eventually(t, "spare dialed", func() bool { return tp.liveCount() == tp.slots() })
		}
		capped := l522Stat.capped.Load() - c0
		if on && (got != 0 || tp.slots() != 21 || capped != 5) {
			t.Fatalf("key on, above the target: started %d, slots %d, capped %d", got, tp.slots(), capped)
		}
		if !on && (got != 5 || tp.slots() != 26 || capped != 0) {
			t.Fatalf("key off: started %d, slots %d, capped %d (want rc15p8: 5, 26, 0)", got, tp.slots(), capped)
		}
		// HS2_L522_SPARECAP_PCT=10: at 21 and 22 slots (<= 20+2) the spare starts, at 23 not
		if on {
			l522SpareCapPct.Store(10)
			n := tp.addSparePast()
			eventually(t, "spare dialed", func() bool { return tp.liveCount() == tp.slots() })
			n += tp.addSparePast()
			eventually(t, "spare dialed", func() bool { return tp.liveCount() == tp.slots() })
			n += tp.addSparePast()
			l522SpareCapPct.Store(0)
			if n != 2 || tp.slots() != 23 {
				t.Fatalf("pct 10: started %d, slots %d (want 2, 23)", n, tp.slots())
			}
		}
		// the target grows past the slots: the key lets the spare start again
		if on {
			tp.setTarget(23)
			eventually(t, "23 links", func() bool { return tp.liveCount() == 23 })
			if n := tp.addSparePast(); n != 1 {
				t.Fatal("key on, at the target: spare refused")
			}
		}
	}
}

// The nocand census: alone, all dark on the same Iran IP, unheard on another IP.
func TestL522NoCandCensus(t *testing.T) {
	now := time.Now()
	nowc := ctrlNow()
	p := &msub{}
	p.dc.ok, p.dc.isDark, p.dc.path, p.dc.tc = true, true, "10.0.0.1>10.1.0.1", &net.TCPConn{}
	snap := func() [8]uint64 {
		return [8]uint64{l522NC.alone.Load(), l522NC.dark.Load(), l522NC.sameTc.Load(), l522NC.samePth.Load(),
			l522NC.lowKey.Load(), l522NC.unheard.Load(), l522NC.unacked.Load(), l522NC.sameIP.Load()}
	}
	diff := func(a, b [8]uint64) (d [8]uint64) {
		for i := range a {
			d[i] = b[i] - a[i]
		}
		return
	}
	s0 := snap()
	l522NoCandWhy(p, []*msub{p}, false, now, nowc)
	if d := diff(s0, snap()); d != [8]uint64{1, 0, 0, 0, 0, 0, 0, 1} {
		t.Fatalf("alone: %v", d)
	}
	q := &msub{}
	q.dc.ok, q.dc.isDark, q.dc.path, q.dc.tc = true, true, "10.0.0.1>10.1.0.2", &net.TCPConn{}
	s0 = snap()
	l522NoCandWhy(p, []*msub{p, q}, false, now, nowc)
	if d := diff(s0, snap()); d != [8]uint64{0, 1, 0, 0, 0, 0, 0, 1} {
		t.Fatalf("dark same IP: %v", d)
	}
	r := &msub{}
	r.dc.ok, r.dc.path, r.dc.tc = true, "10.0.0.2>10.1.0.1", &net.TCPConn{}
	s0 = snap()
	l522NoCandWhy(p, []*msub{p, q, r}, false, now, nowc)
	if d := diff(s0, snap()); d != [8]uint64{0, 0, 0, 0, 0, 1, 0, 0} {
		t.Fatalf("unheard other IP: %v", d)
	}
}
