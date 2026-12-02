package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func withL491(t *testing.T, on bool) {
	t.Helper()
	for _, b := range []*atomic.Bool{&l491On, &l491Keep, &l491HedgeApart, &l491CallApart} {
		old := b.Load()
		b.Store(on)
		t.Cleanup(func() { b.Store(old) })
	}
}

// l491: 2 Iran IPs (a, b) x 2 Kharej IPs (x, y). The call's first sub rides
// a>x; cs286 keeps the copy off path a>x only, so a>y (same Iran IP) is
// allowed. APART puts it on b>*.
func TestL491CallApartIP(t *testing.T) {
	withDupPaths(t, false)
	withCs226(t, true)
	withCs229(t, true)
	withCs286(t, true)
	for _, on := range []bool{false, true} {
		withL491(t, on)
		m, ls := pathLinks("a>x", "a>x", "a>y", "a>y", "a>y", "a>y", "b>x")
		m.links[6].heavy = 1 // the other IP's only link is busier: the light pick prefers a>y
		got := pickCallSecond(t, m, ls, 0, 30)
		sameIP := got[1] + got[2] + got[3] + got[4] + got[5]
		if on && sameIP != 0 {
			t.Fatalf("on: call copy on the primary's Iran IP: %v", got)
		}
		if !on && sameIP == 0 {
			t.Fatalf("off: expected the cs286 same-IP pick (a>y), got %v", got)
		}
	}
}

// The hedge open (l491ApartMark, no call mark): off the first sub's Iran IP;
// only one Iran IP: the pick stays (nocand).
func TestL491HedgeApartIP(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, true)
	m, ls := pathLinks("a>x", "a>x", "a>y", "a>y", "b>x", "b>y")
	for i := 0; i < 30; i++ {
		l, rel, ok := m.pickPlaneCall(planeLight, l491HedgeAvoid([]any{Link(ls[0])}, Link(ls[0])))
		if !ok {
			t.Fatal("no link")
		}
		if j := linkIndex(ls, l); j < 4 {
			t.Fatalf("hedge on the first sub's Iran IP: link %d", j)
		}
		rel()
	}
	m, ls = pathLinks("a>x", "a>x", "a>y")
	nc := l491Stat.nocand.Load()
	for i := 0; i < 5; i++ {
		l, rel, ok := m.pickPlaneCall(planeLight, l491HedgeAvoid([]any{Link(ls[0])}, Link(ls[0])))
		if !ok || linkIndex(ls, l) == 0 {
			t.Fatalf("one IP: ok=%v", ok)
		}
		rel()
	}
	if l491Stat.nocand.Load()-nc != 5 {
		t.Fatalf("nocand %d", l491Stat.nocand.Load()-nc)
	}
	// off: no mark, the plain pick
	withL491(t, false)
	if a := l491HedgeAvoid([]any{Link(ls[0])}, Link(ls[0])); len(a) != 1 {
		t.Fatalf("off: mark added")
	}
}

// KEEPPROOF: the sweeper's TCP look (sys) drops chunks older than the keep
// age when the link is not in an RTO loss; with l491 it keeps them while the
// link has unacked bytes and read nothing for the age (t2B: RTO not fired
// yet, the IP already dark).
func TestL491KeepProof(t *testing.T) {
	for _, on := range []bool{false, true} {
		withL491(t, on)
		sil := func(*msub, time.Duration) bool { return true }
		l491SilentHook.Store(&sil)
		t.Cleanup(func() { l491SilentHook.Store(nil) })
		m := &mConn{mode: planeLight}
		s := &msub{m: m}
		m.subs = []*msub{s}
		now := time.Now()
		s.lastRecv.Store(monoNano(now))
		m.mu.Lock()
		fx212Keep(m, s, 100)
		s.sent[0].t = now.Add(-2 * time.Second)
		look := func(*msub) (linkAck, bool) { return linkAck{srtt: 80 * time.Millisecond, unacked: 3}, true }
		m.subAgeTrimLookLocked(now, true, look)
		n := len(s.sent)
		if on && n != 1 || !on && n != 0 {
			m.mu.Unlock()
			t.Fatalf("on=%v: %d kept", on, n)
		}
		// a live link (read within the age) or nothing unacked: trimmed
		if on {
			live := func(*msub, time.Duration) bool { return false }
			l491SilentHook.Store(&live)
			m.subAgeTrimLookLocked(now, true, look)
			if len(s.sent) != 0 {
				m.mu.Unlock()
				t.Fatal("live link: not trimmed")
			}
		}
		m.dropSentLocked(s, len(s.sent))
		m.mu.Unlock()
	}
}

// lab t3D: l480 NEWPICK adds silent-pending pool links (on every Iran IP)
// to the hedge's avoid list; the hosts come from the mark's first link only.
func TestL491HedgeApartExtraAvoid(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, true)
	m, ls := pathLinks("a>x", "a>x", "a>y", "b>x", "b>y")
	for i := 0; i < 20; i++ {
		avoid := l491HedgeAvoid([]any{Link(ls[0]), Link(ls[3])}, Link(ls[0]))
		l, rel, ok := m.pickPlaneCall(planeLight, avoid)
		if !ok {
			t.Fatal("no link")
		}
		if j := linkIndex(ls, l); j != 4 {
			t.Fatalf("hedge on link %d, want 4 (b>y)", j)
		}
		rel()
	}
}
