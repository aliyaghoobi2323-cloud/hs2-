package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// l79NoAck: the peer confirms nothing (installed once, so that a goroutine of
// an ended conn never races with a test that puts the real marks back).
var l79NoAck atomic.Bool

func init() {
	real := subAckMarks
	subAckMarks = func(s *msub) (uint32, uint32, bool) {
		if l79NoAck.Load() {
			return 1, 0, true
		}
		return real(s)
	}
}

func l79Setup(t *testing.T, on bool) map[*msub][2]bool {
	st := l595Setup(t, true) // DLKEEP off
	o, b, p := l79On.Load(), l79Max.Load(), l607On.Load()
	l79On.Store(on)
	l607On.Store(false) // the pace has its own tests
	t.Cleanup(func() { l79On.Store(o); l79Max.Store(b); l607On.Store(p) })
	return st
}

// The lab failure (step 74, t2/56372): the primary of a download goes dark
// beside a live sub. Off: past 256 KB nothing is kept, nothing moves. On: every
// byte the peer has not consumed is on the live sub, once.
func TestL79DarkDownload(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l79Setup(t, on)
		k0 := l595Stat.kept.Load()
		m, a, b := l604Conn(st)
		m.l595VisitLocked(time.Now(), 0)
		lo, hi, n := l477Offs(b)
		if on && (lo != 0 || hi != 600000 || n != 600000 || m.primary.Load() != b) {
			t.Fatalf("on: live sub got [%d,%d) %d B", lo, hi, n)
		}
		if !on && (n != 0 || a.sent[len(a.sent)-1].c.off > 256<<10) {
			t.Fatalf("off: %d B moved", n)
		}
		if on {
			m.l595VisitLocked(time.Now(), 0)
			if _, _, n2 := l477Offs(b); n2 != n {
				t.Fatal("resent twice")
			}
		}
		l595Release(m)
		if k := l595Stat.kept.Load(); k != k0 {
			t.Fatalf("kept gauge leaks %d", k-k0)
		}
	}
}

// A conn with a records ring is the ring's; a call and Iran are not ours.
func TestL79NotOurs(t *testing.T) {
	st := l79Setup(t, true)
	o := l543On.Load()
	l543On.Store(true)
	t.Cleanup(func() { l543On.Store(o) })
	m, _, _ := l604Conn(st)
	if !m.l604DownLocked() {
		t.Fatal("a download is not kept")
	}
	m.rscCap = true // l597 arms a ring at a sub's death
	if !m.l604DownLocked() {
		t.Fatal("a ring that came later took the cover away")
	}
	m.l79Has = false // raw born: the ring was there first
	if m.l604DownLocked() {
		t.Fatal("kept beside its ring")
	}
	m.rscCap, m.callLikeAt = false, time.Now()
	if m.l604DownLocked() {
		t.Fatal("a call is kept")
	}
	m.callLikeAt, m.iran = time.Time{}, true
	if m.l604DownLocked() {
		t.Fatal("Iran's sends are kept as a download")
	}
	l595Release(m)
}

// The budget: a conn that finds it spent lets go of everything and stays out;
// the others keep a copy without a hole. It may come back after l79Rest bytes.
func TestL79Budget(t *testing.T) {
	st := l79Setup(t, true)
	k0 := l595Stat.kept.Load()
	m1, a1, b1 := l604Conn(st)
	kept1 := m1.keptBytes
	l79Max.Store(l595Stat.kept.Load() + 200<<10)
	m2, a2, _ := l604Conn(st) // crosses the budget on its way
	if m2.keptBytes != 0 || len(a2.sent) != 0 || a2.subGapT.IsZero() || m2.l79Out <= m2.sendOff {
		t.Fatalf("over budget: kept %d out %d gap %v", m2.keptBytes, m2.l79Out, a2.subGapT)
	}
	if m1.keptBytes != kept1 || !a1.subGapT.IsZero() {
		t.Fatal("the other conn lost its copy")
	}
	l604Write(m2, a2, 100)
	if m2.keptBytes != 0 {
		t.Fatal("came back at once")
	}
	m1.l595VisitLocked(time.Now(), 0)
	if lo, hi, n := l477Offs(b1); lo != 0 || hi != 600000 || n != 600000 {
		t.Fatalf("live sub got [%d,%d) %d B", lo, hi, n)
	}
	m2.sendOff = m2.l79Out
	l604Write(m2, a2, 10)
	if m2.keptBytes == 0 && l595Stat.kept.Load() <= l79Max.Load()*7/8 {
		t.Fatal("did not come back")
	}
	l595Release(m1)
	l595Release(m2)
	if k := l595Stat.kept.Load(); k != k0 {
		t.Fatalf("kept gauge leaks %d", k-k0)
	}
}

func TestL79ConnCap(t *testing.T) {
	st := l79Setup(t, true)
	l79NoAck.Store(true)
	t.Cleanup(func() { l79NoAck.Store(false) })
	m, a, _ := l604Conn(st)
	l604Write(m, a, l79ConnBig/1000)
	if m.keptBytes > l79ConnBig || a.subGapT.IsZero() || m.l79Out == 0 {
		t.Fatalf("kept %d, gap %v, out %d", m.keptBytes, a.subGapT, m.l79Out)
	}
	l595Release(m)
}

// End to end: the exit's first sub swallows everything from the middle of a
// 3 MB download on, and never dies. Every byte arrives once, in order, and no
// 64 KB waits 2 s. Off: the download stands still.
func TestL79EndToEnd(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			l79Setup(t, on)
			l607On.Store(true)
			n, iran, exit := newLitePair(t)
			hello := randBytes(300, 79)
			both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
			mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			exit.mu.Lock()
			exit.rscCap = false // opened hedged: no ring
			exit.mu.Unlock()
			l := n.link(0)
			l79NoAck.Store(true)
			h := func(s *msub) (bool, bool) { d := s.idx == 0 && l.exit.drop.Load(); return d, !d }
			l595DarkHook.Store(&h)
			l595Hold.Store(false)
			t.Cleanup(func() { iran.Close(); exit.Close(); l79NoAck.Store(false) })
			data := randBytes(3<<20, 80)
			exit.mu.Lock()
			for _, s := range exit.subs {
				if s.idx == 0 {
					exit.prefPrimary = s
				}
			}
			exit.setPrimaryLocked()
			exit.mu.Unlock()
			go func() {
				_ = xfer(exit, data[:1<<20], 16<<10, 0)
				l.exit.drop.Store(true)
				_ = xfer(exit, data[1<<20:], 16<<10, 0)
			}()
			// each 64 KB within 2 s: the download never stands still
			t0, worst := time.Now(), time.Duration(0)
			for o := 0; o < len(data); o += 64 << 10 {
				t1, done := time.Now(), make(chan error, 1)
				go func() { done <- readN(iran, data[o:o+64<<10]) }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("at %d: %v", o, err)
					}
					worst = max(worst, time.Since(t1))
				case <-time.After(2 * time.Second):
					if on {
						t.Fatalf("stands still at %d", o)
					}
					return // the lab failure
				}
			}
			if !on {
				t.Fatal("off: the download went on, the test shows nothing")
			}
			t.Logf("3 MB in %v, longest wait %v", time.Since(t0), worst)
		})
	}
}

// A resend piece is no more than the target link can send now.
func TestL79Fit(t *testing.T) {
	st := l79Setup(t, true)
	l607On.Store(true)
	o := l79Fit
	t.Cleanup(func() { l79Fit = o })
	for _, c := range []struct{ fit, lo, hi int }{{-1, 200 << 10, l607Piece}, {0, 1, l79PieceMin}, {100 << 10, 64 << 10, 100 << 10}} {
		l607All.n.Store(0)
		l79Fit = func(*msub) int { return c.fit }
		m, _, b := l604Conn(st)
		m.l595VisitLocked(time.Now(), 0)
		if _, _, n := l477Offs(b); n < c.lo || n > c.hi {
			t.Fatalf("fit %d: gave %d B, want %d..%d", c.fit, n, c.lo, c.hi)
		}
		l595Release(m)
	}
}

// Lab3 g1/g2: b449 and p31 end the stuck primary of a download; subGone arms
// l597's ring (rscCap) first, and the kept chunks must still go to the live sub.
func TestL79SubDeath(t *testing.T) {
	st := l79Setup(t, true)
	o := l543On.Load()
	l543On.Store(true)
	t.Cleanup(func() { l543On.Store(o) })
	m, a, b := l604Conn(st)
	m.removeSubLocked(a)
	m.rscCap = true // as l597ArmLocked leaves it
	b.lastRecv.Store(monoNano(time.Now()))
	if !m.stripeResendLocked(a) {
		t.Fatal("no resend at the sub's death")
	}
	if lo, hi, n := l477Offs(b); lo != 0 || hi != 600000 || n != 600000 {
		t.Fatalf("live sub got [%d,%d) %d B", lo, hi, n)
	}
	l595Release(m)
}
