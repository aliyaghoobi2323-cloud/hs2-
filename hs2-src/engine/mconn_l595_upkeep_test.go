package engine

import (
	"testing"
	"time"
)

func l595Setup(t *testing.T, on bool) map[*msub][2]bool {
	t.Helper()
	cs223Keys(t)
	o1, o2, o3, o4 := l595On.Load(), mconnSubResend.Load(), keepStallOn.Load(), l595Max.Load()
	l595Hold.Store(true)
	t.Cleanup(func() {
		l595On.Store(o1)
		mconnSubResend.Store(o2)
		keepStallOn.Store(o3)
		l595Max.Store(o4)
		l595DarkHook.Store(nil)
		l595Hold.Store(false)
	})
	o5, o6 := l604On.Load(), l79On.Load()
	t.Cleanup(func() { l604On.Store(o5); l79On.Store(o6) })
	l79On.Store(false)
	l604On.Store(false) // l604 widens l595 to the exit; its own tests turn it on
	l595On.Store(on)
	mconnSubResend.Store(true)
	keepStallOn.Store(true)
	st := map[*msub][2]bool{} // dark, live
	h := func(s *msub) (bool, bool) { return st[s][0], st[s][1] }
	l595DarkHook.Store(&h)
	return st
}

// l595Conn: an upload of 600 KB (past the 256 KB scope); a, the primary, wrote
// it through the real keep path; b is a live second sub without a copy. m.mu is
// held until l595Release: the shared sweeper visits m too.
func l595Conn() (*mConn, *msub, *msub) {
	m := &mConn{lite: true, iran: true, mode: planeLight}
	m.mu.Lock()
	a, b := &msub{m: m, idx: 0}, &msub{m: m, idx: 1, missEnd: 1 << 40}
	m.subs = []*msub{a, b}
	m.primary.Store(a)
	now := time.Now()
	for i := 0; i < 600; i++ {
		c := cs223Chunk(uint64(i*1000), 1000)
		m.sendOff += 1000
		if m.stripeKeepOnLocked(a) {
			m.keepSentLocked(a, now, c)
		}
	}
	return m, a, b
}

func l595Release(m *mConn) {
	for _, s := range m.subs {
		m.dropSentLocked(s, len(s.sent))
	}
	l595Conns.Delete(m)
	m.mu.Unlock()
}

// The lab failure: the primary goes dark beside a live sub. Off: past the
// scope nothing is kept and nothing moves. On: every byte is on b, once.
func TestL595DarkPrimary(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l595Setup(t, on)
		k0 := l595Stat.kept.Load()
		m, a, b := l595Conn()
		st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
		m.l595VisitLocked(time.Now(), 0)
		lo, hi, n := l477Offs(b)
		if !on {
			if n != 0 || m.primary.Load() != a || a.sent[len(a.sent)-1].c.off > 256<<10 {
				t.Fatalf("off: %d B on the live sub", n)
			}
			l595Release(m)
			continue
		}
		if lo != 0 || hi != 600000 || n != 600000 || m.primary.Load() != b {
			t.Fatalf("live sub got [%d,%d) %d B, primary %d; want [0,600000)", lo, hi, n, m.primary.Load().idx)
		}
		for i := 1; i < len(b.q); i++ {
			if b.q[i].off != b.q[i-1].off+uint64(b.q[i-1].n) {
				t.Fatal("out of order")
			}
		}
		m.l595VisitLocked(time.Now(), 0)
		if _, _, n2 := l477Offs(b); n2 != n {
			t.Fatal("resent twice")
		}
		l595Release(m)
		if k := l595Stat.kept.Load(); k != k0 {
			t.Fatalf("kept gauge leaks %d", k-k0)
		}
	}
}

// The target dies too: its own copies go on to the next live sub.
func TestL595SecondDark(t *testing.T) {
	st := l595Setup(t, true)
	m, a, b := l595Conn()
	st[a], st[b] = [2]bool{true, false}, [2]bool{true, false}
	m.l595VisitLocked(time.Now(), 0)
	if len(b.q) != 0 || m.primary.Load() != a {
		t.Fatal("moved to a dark sub")
	}
	st[b] = [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	c := &msub{m: m, idx: 2, missEnd: 1 << 40}
	m.subs = append(m.subs, c)
	st[b], st[c] = [2]bool{true, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	if lo, hi, n := l477Offs(c); lo != 0 || hi != 600000 || n != 600000 || m.primary.Load() != c {
		t.Fatalf("third sub got [%d,%d) %d B", lo, hi, n)
	}
	l595Release(m)
}

// b gave bytes away once, came back, and took a's lower offsets: dark again,
// it must give those too. An upload stripe's dark sub gives its chunks away.
func TestL595DarkAgainStripe(t *testing.T) {
	st := l595Setup(t, true)
	m, a, b := l595Conn()
	c := &msub{m: m, idx: 2, missEnd: 1 << 40}
	m.subs = append(m.subs, c)
	b.l595End = 900000
	st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	st[b], st[c] = [2]bool{true, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	if lo, hi, n := l477Offs(c); lo != 0 || hi != 600000 || n != 600000 {
		t.Fatalf("second darkness gave [%d,%d) %d B", lo, hi, n)
	}
	l595Release(m)
	m, a, b = l595Conn()
	m.stN = 2
	st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	if _, _, n := l477Offs(b); n != 600000 {
		t.Fatalf("stripe: %d B moved", n)
	}
	// a stripe that was not watched any more is watched again once it writes
	m.l595Reg = false
	l595Conns.Delete(m)
	m.keepSentLocked(b, time.Now(), cs223Chunk(m.sendOff, 1000))
	if _, ok := l595Conns.Load(m); !ok || !m.l595Reg {
		t.Fatal("stripe not watched")
	}
	l595Release(m)
}

// A quiet or lossy link, a call, Kharej: nothing moves. The bounds hold.
func TestL595Bounds(t *testing.T) {
	st := l595Setup(t, true)
	m, a, b := l595Conn()
	st[a], st[b] = [2]bool{false, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	st[a] = [2]bool{true, false}
	m.callLikeAt = time.Now()
	m.l595VisitLocked(time.Now(), 0)
	m.callLikeAt = time.Time{}
	m.iran = false
	m.l595VisitLocked(time.Now(), 0)
	if len(b.q) != 0 || m.primary.Load() != a {
		t.Fatal("moved without cause")
	}
	m.iran = true
	now := time.Now()
	for i := 0; i < 5000; i++ {
		c := cs223Chunk(m.sendOff, 1000)
		m.sendOff += 1000
		if m.stripeKeepOnLocked(a) {
			m.keepSentLocked(a, now, c)
		}
	}
	if m.keptBytes > l595ConnMax {
		t.Fatalf("kept %d over the conn bound", m.keptBytes)
	}
	l595Max.Store(1)
	if m.stripeKeepOnLocked(a) || a.subGapT.IsZero() {
		t.Fatal("over the process budget: kept, or no gap noted")
	}
	l595Release(m)
}

// The reader: the resent copies and the dead link's late ones give each byte once.
func TestL595Exact(t *testing.T) {
	m := newMConn(1595, false, nil)
	m.lite = true
	s := &msub{m: m}
	data := randBytes(300000, 9)
	put := func(o int) {
		c := getChunk(mRecData)
		copy(c.buf[:], data[o:o+1000])
		m.deliver(s, uint64(o), c, 1000)
	}
	for o := 0; o < 100000; o += 1000 {
		put(o)
	}
	for o := 200000; o < 300000; o += 1000 {
		put(o) // written on the live sub after the move
	}
	for o := 50000; o < 200000; o += 1000 {
		put(o) // the resend
	}
	for o := 90000; o < 210000; o += 1000 {
		put(o) // the dark link comes back
	}
	m.recvFin(uint64(len(data)))
	if err := readAllCheck(m, data); err != nil {
		t.Fatal(err)
	}
	m.end(errMConnClosed, false)
}
