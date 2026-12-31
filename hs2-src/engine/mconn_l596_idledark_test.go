package engine

import (
	"testing"
	"time"
)

func l596Key(t *testing.T, on bool) {
	t.Helper()
	o := l596On.Load()
	t.Cleanup(func() { l596On.Store(o) })
	l596On.Store(on)
}

func l596Send(t *testing.T, m *mConn) {
	t.Helper()
	c := getChunkN(mRecData, mDataHdr+100)
	c.n = 100
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.sendLocked(c); err != nil {
		t.Fatal(err)
	}
}

// l596 STICK: l478 moved the primary to b, the connection went idle, the old
// link read again long ago: the first bytes after idle ride both subs (key
// off: only b, the sub that went dark meanwhile).
func TestL596StickOverAfterIdle(t *testing.T) {
	silent, rd := l477Setup(t)
	l480Keys(t, true, false)
	for _, on := range []bool{false, true} {
		l596Key(t, on)
		m, a, b := l477Conn(true)
		a.dcMtr = &linkMeter{}
		a.dcMtr.lastRd.Store(5)
		silent[a], rd[a] = time.Second, 7
		m.l477TailResLocked(nil, time.Now(), 0)
		if m.primary.Load() != b || m.l480Old != a {
			t.Fatal("no l478 move or no stick")
		}
		a.dcMtr.lastRd.Store(99)           // the old link reads again
		m.l596At = ctrlNow() - int64(1e10) // 10 s idle: nobody looked
		aq, bq := len(a.q), len(b.q)
		l596Send(t, m)
		if len(b.q) != bq+1 {
			t.Fatalf("on=%v: no copy on the new primary", on)
		}
		if got := len(a.q) - aq; on && got != 1 || !on && got != 0 {
			t.Fatalf("on=%v: %d copies on the old, live sub", on, got)
		}
	}
}

// The stick still holds while the old link is dark, however old it is, and
// for l480Hold when the return is seen by a look inside it.
func TestL596StickStillHolds(t *testing.T) {
	silent, rd := l477Setup(t)
	l480Keys(t, true, false)
	l596Key(t, true)
	m, a, _ := l477Conn(true)
	a.dcMtr = &linkMeter{}
	a.dcMtr.lastRd.Store(5)
	silent[a], rd[a] = time.Second, 7
	m.l477TailResLocked(nil, time.Now(), 0)
	m.l596At = ctrlNow() - int64(1e10)
	if m.l480SkipSubLocked() != a {
		t.Fatal("stick over while the old link is dark")
	}
	a.dcMtr.lastRd.Store(99)
	if m.l480SkipSubLocked() != a {
		t.Fatal("no hold after a return seen at once")
	}
}

// l596WatchConn: a stick narrows the send to b (a hedged conn without a
// records ring: rrConns never holds it), then b's link goes silent.
func l596WatchConn(t *testing.T, on bool) (m *mConn, a, b *msub, dark map[*msub]bool) {
	t.Helper()
	l477Setup(t)
	l480Keys(t, true, false)
	l596Key(t, on)
	od := darkcallOn.Load()
	darkcallOn.Store(true)
	holdDarkcallLoop(t)
	dark = map[*msub]bool{}
	h := func(s *msub) bool { return dark[s] }
	l596SilentHook.Store(&h)
	t.Cleanup(func() { l596SilentHook.Store(nil); darkcallOn.Store(od) })
	m, a, b = l477Conn(false)
	a.sent = nil
	a.dcMtr, b.dcMtr = &linkMeter{}, &linkMeter{}
	a.dcMtr.lastRd.Store(5)
	m.primary.Store(b)
	m.l480ArmLocked(a, b)
	t.Cleanup(func() {
		if m.l596Reg {
			l596Conns.Delete(m)
			l596N.Add(-1)
		}
	})
	return
}

// l596 WATCH: the lone copy on a sub whose link went silent reaches the live
// sub at the next tick, once, and only its own bytes; key off: never.
func TestL596LoneCopyResent(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, on)
		l596Send(t, m)
		if len(a.q) != 0 || len(b.q) != 1 {
			t.Fatalf("copies %d %d, want one on the new primary", len(a.q), len(b.q))
		}
		if m.l596Reg != on {
			t.Fatalf("on=%v: on the watch list %v", on, m.l596Reg)
		}
		b.cur, b.q = b.q[0], nil // the write blocks behind the dead link's full socket
		l596Tick(time.Now(), ctrlNow())
		if len(a.q) != 0 {
			t.Fatal("resent while the link was not silent")
		}
		dark[b] = true
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if lo, hi, n := l477Offs(a); on && (n != 100 || lo != 30000 || hi != 30100) || !on && n != 0 {
			t.Fatalf("on=%v: %d bytes [%d,%d) on the live sub", on, n, lo, hi)
		}
	}
}

// The list lets go: calm links after l596Calm, silent ones after l596Max, an
// ended connection at once; no target: nothing is queued.
func TestL596WatchEnds(t *testing.T) {
	p32TxKeys(t, false) // l596Calm alone
	for i, c := range []struct {
		age  time.Duration
		dark bool
		end  bool
		want bool
	}{{0, false, false, true}, {2 * time.Second, false, false, false}, {2 * time.Second, true, false, true},
		{16 * time.Second, true, false, false}, {0, true, true, false}} {
		m, a, b, dark := l596WatchConn(t, true)
		n0 := l596N.Load()
		l596Send(t, m)
		if l596N.Load() != n0+1 {
			t.Fatal("not on the list")
		}
		a.closeHS = true // no target
		dark[b], m.ended = c.dark, c.end
		now := ctrlNow()
		m.l596T = now - int64(c.age)
		l596Tick(time.Now(), now)
		if m.l596Reg != c.want || l596N.Load() != n0+map[bool]int64{true: 1}[c.want] {
			t.Fatalf("case %d: on the list %v, count %d (was %d)", i, m.l596Reg, l596N.Load(), n0)
		}
		if len(a.q) != 0 {
			t.Fatalf("case %d: resent on a closing sub", i)
		}
		m.ended = true
		l596Tick(time.Now(), now) // off the list before the next case
	}
}

// A long kept run goes over in ticks of at most l477TailMax, whole, in order
// and each byte once; its FIN too, once, although the target forgot it.
func TestL596LongRunAndFin(t *testing.T) {
	m, a, b, dark := l596WatchConn(t, true)
	l596Send(t, m) // [30000, 30100)
	b.q, b.sent = nil, nil
	a.missEnd = 1 << 40 // a missed all of it
	off := uint64(30000)
	for _, n := range []int{9000, 9000, 20000, 500} {
		b.sent = append(b.sent, sentRec{c: cs223Chunk(off, n), t: time.Now()})
		off += uint64(n)
	}
	fin := cs223Chunk(off, 0)
	fin.kind = mRecFin
	b.sent = append(b.sent, sentRec{c: fin, t: time.Now()})
	dark[b] = true
	next, fins := uint64(30000), 0
	for i := 0; i < 8; i++ {
		m.mu.Lock()
		m.l596ResendLocked(b, time.Now(), ctrlNow())
		nb := 0
		for _, c := range a.q {
			if c.off != next {
				t.Fatalf("tick %d: chunk at %d, want %d", i, c.off, next)
			}
			next += uint64(c.n)
			nb += c.n
			if c.kind == mRecFin {
				fins++
			}
		}
		if len(a.q) > 1 && nb > l477TailMax {
			t.Fatalf("tick %d: %d bytes", i, nb)
		}
		a.q, a.qBytes = nil, 0 // written and forgotten
		m.mu.Unlock()
	}
	if next != off || fins != 1 {
		t.Fatalf("up to %d of %d, %d FINs", next, off, fins)
	}
}
