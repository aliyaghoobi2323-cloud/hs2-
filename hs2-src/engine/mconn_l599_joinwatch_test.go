package engine

import (
	"testing"
	"time"
)

func l599Key(t *testing.T, on bool) {
	t.Helper()
	o := l599On.Load()
	t.Cleanup(func() { l599On.Store(o) })
	l599On.Store(on)
}

// The exit's reply rode both subs and both went dark; a fresh sub joins
// before any bar for a resend is reached: the reply reaches it at the tick
// that finds the links silent, once; a reply written on the dark primary after
// the join goes too. Key off: never (the 10 s failures of lab1 l599).
func TestL599ReplyOnTwoDarkSubs(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		l599Key(t, on)
		m.l480Old = nil // no stick: the reply rides both
		m.primary.Store(a)
		l596Send(t, m)
		if len(a.q) != 1 || len(b.q) != 1 || m.l596Reg {
			t.Fatalf("copies %d %d, watched %v; want one on each, not watched", len(a.q), len(b.q), m.l596Reg)
		}
		for _, s := range []*msub{a, b} {
			s.sent, s.q, s.qBytes = append(s.sent, sentRec{c: s.q[0], t: time.Now()}), nil, 0
		}
		nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
		nw.dcMtr.lastRd.Store(ctrlNow())
		dark[a], dark[b] = true, true // quiet at the join
		m.mu.Lock()
		m.subs = append(m.subs, nw)
		m.l599JoinLocked(nw, ctrlNow())
		m.mu.Unlock()
		if m.l596Reg != on {
			t.Fatalf("on=%v: watched %v", on, m.l596Reg)
		}
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if lo, hi, n := l477Offs(nw); on && (n != 100 || lo != 30000 || hi != 30100) || !on && n != 0 {
			t.Fatalf("on=%v: %d bytes [%d,%d) on the fresh sub", on, n, lo, hi)
		}
		if !on {
			continue
		}
		nw.sent, nw.q, nw.qBytes = append(nw.sent, sentRec{c: nw.q[0], t: time.Now()}), nil, 0
		c := cs223Chunk(m.sendOff, 100) // the next reply, on the old primary only
		m.sendOff += 100
		a.sent = append(a.sent, sentRec{c: c, t: time.Now()})
		nw.missEnd = m.sendOff
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if lo, hi, n := l477Offs(nw); n != 100 || lo != 30100 || hi != 30200 {
			t.Fatalf("second reply: %d bytes [%d,%d) on the fresh sub", n, lo, hi)
		}
	}
}

// A join beside links that read just now (a healthy second sub) is not
// watched; nor is a stripe, a call or a heavy conn.
func TestL599HealthyJoinNotWatched(t *testing.T) {
	for i, f := range []func(*mConn, map[*msub]bool, *msub){
		func(*mConn, map[*msub]bool, *msub) {},
		func(m *mConn, d map[*msub]bool, a *msub) { d[a], m.stN = true, 2 },
		func(m *mConn, d map[*msub]bool, a *msub) { d[a], m.callOn = true, true },
		func(m *mConn, d map[*msub]bool, a *msub) { d[a], m.heavy = true, true },
	} {
		m, a, _, dark := l596WatchConn(t, true)
		l599Key(t, true)
		p32TxKeys(t, false) // قاعدهٔ خود l599؛ بایت در راه: TestP32JoinInFlight
		f(m, dark, a)
		nw := &msub{m: m, idx: 2, dcMtr: &linkMeter{}}
		m.mu.Lock()
		m.subs = append(m.subs, nw)
		m.l599JoinLocked(nw, ctrlNow())
		m.mu.Unlock()
		if m.l596Reg {
			t.Fatalf("case %d: watched", i)
		}
	}
}

// What l595 already gave to a live sub is not resent by the watch; what was
// written after that is.
func TestL599NotTwiceAfterUpkeep(t *testing.T) {
	m, a, b, dark := l596WatchConn(t, true)
	l599Key(t, true)
	for i := range 4 {
		a.sent = append(a.sent, sentRec{c: cs223Chunk(uint64(30000+i*1000), 1000), t: time.Now()})
	}
	m.sendOff = 34000
	b.missEnd = 1 << 40 // b wrote and forgot them
	a.l595End = 33000
	dark[a] = true
	nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
	nw.dcMtr.lastRd.Store(ctrlNow())
	m.mu.Lock()
	b.closeHS = true
	m.subs = append(m.subs, nw)
	m.l599JoinLocked(nw, ctrlNow())
	m.mu.Unlock()
	l596Tick(time.Now(), ctrlNow())
	if lo, hi, n := l477Offs(nw); n != 1000 || lo != 33000 || hi != 34000 {
		t.Fatalf("%d bytes [%d,%d), want [33000,34000)", n, lo, hi)
	}
}
