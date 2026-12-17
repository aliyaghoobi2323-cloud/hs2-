package engine

import (
	"testing"
	"time"
)

func setL550HSPool(t *testing.T, on bool) {
	old := l550HSPool.Load()
	l550HSPool.Store(on)
	t.Cleanup(func() { l550HSPool.Store(old) })
}

// l550: a sub opened on a link whose kindInfo is not answered yet (fast-link:
// it carries users on the pool's answer) had closeHS=false for life, and the
// idle rule closed it without CLOSE-REQ (lab3 l547 p1B: Kharej's last sub).
func TestL550HSPoolAtOpen(t *testing.T) {
	setCloseHS(t, true)
	flag := &peerInfo{V2: true, Caps: capPortTags | capMConn, Flags: flagMConnCloseHS}
	l := newMCLink(capPortTags | capMConn)
	l.mtr.peerInfo.Store(nil) // own answer pending
	m := mcManager()
	m.exitInfo.Store(flag)
	for _, on := range []bool{false, true} {
		setL550HSPool(t, on)
		s := &mconnSub{closeHS: l550CloseHSAtOpen(m, l), hsLink: l}
		if subCloseHS(s) != on {
			t.Fatalf("key %v: closeHS %v (link info pending, pool has the flag)", on, subCloseHS(s))
		}
	}
	// the link's own answer without the flag rules (an older exit)
	setL550HSPool(t, true)
	l.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn})
	if s := (&mconnSub{closeHS: l550CloseHSAtOpen(m, l), hsLink: l}); subCloseHS(s) {
		t.Fatal("closeHS toward a link whose exit did not announce the flag")
	}
	// no pool answer either: none
	l.mtr.peerInfo.Store(nil)
	m.exitInfo.Store(nil)
	if l550CloseHSAtOpen(m, l) {
		t.Fatal("closeHS with no answer anywhere")
	}
}

// The flag learned after the open: the sub closes through the handshake.
func TestL550HSPoolLate(t *testing.T) {
	setCloseHS(t, true)
	l := newMCLink(capPortTags | capMConn)
	l.mtr.peerInfo.Store(nil)
	m := mcManager()
	for _, on := range []bool{false, true} {
		setL550HSPool(t, on)
		l.mtr.peerInfo.Store(nil)
		s := &mconnSub{closeHS: l550CloseHSAtOpen(m, l), hsLink: l}
		if subCloseHS(s) {
			t.Fatalf("key %v: closeHS before any answer", on)
		}
		l.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn, Flags: flagMConnCloseHS})
		if subCloseHS(s) != on {
			t.Fatalf("key %v: closeHS %v after the link's answer", on, subCloseHS(s))
		}
	}
}

// l550 d1B: Kharej moved to sub 1 (its primary on Iran, sub 0, half dead);
// sub 1 idle only because Kharej's queue is blocked. With IDLELAST it is
// kept; a quiet call's twin copies (ms apart) or a primary that reads again
// let it go; off: the old rule.
func TestL550IdleLast(t *testing.T) {
	m := &mConn{iran: true}
	p, s := &msub{idx: 0}, &msub{idx: 1}
	now := monoNano(time.Now())
	p.lastRecv.Store(now - int64(30*time.Second))
	s.lastRecv.Store(now - int64(11*time.Second))
	old := l550IdleLast.Load()
	t.Cleanup(func() { l550IdleLast.Store(old) })
	l550IdleLast.Store(false)
	if m.l550IdleLastLocked(s, p) {
		t.Fatal("kept with the key off")
	}
	l550IdleLast.Store(true)
	if !m.l550IdleLastLocked(s, p) {
		t.Fatal("Kharej's last sub closed")
	}
	p.lastRecv.Store(now - int64(11*time.Second) - int64(5*time.Millisecond)) // twin copies
	if m.l550IdleLastLocked(s, p) {
		t.Fatal("quiet twin kept")
	}
	p.lastRecv.Store(now) // the primary reads again
	if m.l550IdleLastLocked(s, p) {
		t.Fatal("kept though the primary reads")
	}
	s.lastRecv.Store(0) // never received (an upload's second sub)
	p.lastRecv.Store(0)
	if m.l550IdleLastLocked(s, p) || m.l550IdleLastLocked(s, nil) || (&mConn{}).l550IdleLastLocked(s, p) {
		t.Fatal("kept without a receive / primary / on Kharej")
	}
}

// l550ZeroLiveRun: every sub retired on both ends (Iran's idle closes and
// Kharej's CLOSE-REQ answer), 300 ms later their links end (the subs leave
// clean on Iran, as at d1B's CLOSE-DONE); then more bytes both ways.
func l550ZeroLiveRun(t *testing.T, on bool) (bool, uint64) {
	old := l550ZeroLive.Load()
	l550ZeroLive.Store(on)
	t.Cleanup(func() { l550ZeroLive.Store(old) })
	rstBigRing(t)
	setRst(t, true, true)
	setL537(t, false)
	n, iran, exit := newRstPair(t)
	z0 := l550Stat.zeroLive.Load()
	n.mu.Lock()
	ls := append([]*tLink(nil), n.links...)
	n.mu.Unlock()
	for _, m := range []*mConn{iran, exit} {
		m.mu.Lock()
		for _, s := range m.subs {
			s.retired = true
		}
		m.mu.Unlock()
	}
	iran.kickMgr()
	time.Sleep(300 * time.Millisecond)
	for _, l := range ls { // the retired subs end (CLOSE-DONE / EOF): clean on Iran
		l.iran.Close()
		l.exit.Close()
	}
	time.Sleep(100 * time.Millisecond)
	up, down := randBytes(40000, 71), randBytes(50000, 72)
	done := make(chan error, 4)
	go func() { done <- xfer(iran, up, 2000, 0) }()
	go func() { done <- xfer(exit, down, 2000, 0) }()
	go func() { done <- readN(exit, up) }()
	go func() { done <- readN(iran, down) }()
	ok := true
	tm := time.After(3 * time.Second)
	for i := 0; i < 4 && ok; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("key %v: %v", on, err)
			}
		case <-tm:
			ok = false
		}
	}
	iran.Close()
	exit.Close()
	return ok, l550Stat.zeroLive.Load() - z0
}

// Off (l547 code): 0 live subs on Iran, nothing opened, both directions
// stall. On: a fresh sub joins, both arrive byte-exact (readN checks the bytes).
func TestL550ZeroLive(t *testing.T) {
	if ok, n := l550ZeroLiveRun(t, false); ok || n != 0 {
		t.Fatalf("key off: delivered %v opens %d, want the stall", ok, n)
	}
	if ok, n := l550ZeroLiveRun(t, true); !ok || n == 0 {
		t.Fatalf("key on: delivered %v opens %d", ok, n)
	}
}
