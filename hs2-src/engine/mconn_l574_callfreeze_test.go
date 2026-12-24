package engine

import (
	"errors"
	"testing"
	"time"
)

func setL574(t *testing.T, on bool) {
	t.Helper()
	setL612(t, false) // پیوستن و باز کردن l612 جدا آزموده می‌شود
	old := l574On.Load()
	l574On.Store(on)
	t.Cleanup(func() { l574On.Store(old) })
}

// l574Conn: Iran's (or Kharej's) lite call without a records ring whose subs
// (each with one kept chunk, the chunks differ) went silent sil ago.
func l574Conn(iran bool, subs int, sil time.Duration, now time.Time) (*mConn, []*msub) {
	m := &mConn{lite: true, iran: iran, callLikeAt: now, mode: planeLight}
	m.sendCond.L = &m.mu
	m.sendOff = uint64(subs) * 1000
	for i := 0; i < subs; i++ {
		s := &msub{m: m, idx: i}
		s.sent = []sentRec{{c: cs223Chunk(uint64(i)*1000, 1000), t: now}}
		s.lastRecv.Store(monoNano(now.Add(-sil)))
		m.subs = append(m.subs, s)
	}
	m.nsubs = subs
	m.primary.Store(m.subs[0])
	return m, m.subs
}

func l574Silent(t *testing.T, f func(*msub) bool) {
	t.Helper()
	h := func(s *msub, _ int64) bool { return f(s) }
	cs226SilentHook.Store(&h)
	t.Cleanup(func() { cs226SilentHook.Store(nil) })
}

// The freeze seen in lab3 CA1 conn 76e1610186eb6b28: the dark open's fresh sub
// joins on Iran, bytes [128640,138240) stay on the two dark subs, and Kharej
// waits behind that hole. Key off: the joining sub gets nothing. Key on: it
// gets every stranded chunk, once; not from a live sub, not on Kharej (rc15f
// is there), not for a non-call.
func TestL574JoinTakesStrandedChunks(t *testing.T) {
	cs223Keys(t)
	now := time.Now()
	join := func(m *mConn) int {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.addSubLocked(nil, nil, false).q)
	}
	all := func(*msub) bool { return true }
	for _, c := range []struct {
		name   string
		on     bool
		silent func(*msub) bool
		prep   func(*mConn)
		want   int
	}{
		{"off", false, all, nil, 0},
		{"on", true, all, nil, 2},
		{"one sub's link live", true, func(s *msub) bool { return s.idx == 0 }, nil, 1},
		{"not a call", true, all, func(m *mConn) { m.callLikeAt = time.Time{} }, 0},
		{"heard just now", true, all, func(m *mConn) { m.subs[0].lastRecv.Store(monoNano(now)) }, 1},
	} {
		setL574(t, c.on)
		l574Silent(t, c.silent)
		m, _ := l574Conn(true, 2, 1100*time.Millisecond, now)
		if c.prep != nil {
			c.prep(m)
		}
		if n := join(m); n != c.want {
			t.Errorf("%s: %d chunks on the joining sub, want %d", c.name, n, c.want)
		}
	}
	setL574(t, true)
	l574Silent(t, all)
	m, _ := l574Conn(true, 2, 1100*time.Millisecond, now)
	nw := m.addSubLocked(nil, nil, false)
	m.mu.Lock()
	n := m.l574StrandedLocked(nw, now)
	m.mu.Unlock()
	if n != 0 {
		t.Errorf("a second pass queued %d chunks again", n)
	}
}

// The other freeze (CA1 conn 1632742916177008798, second 149): a call that was
// rescued before has three subs, all dark, and b449's dark open skips it. Key
// on: it opens; again l574Gap later while everything is still dark; at most
// l574MaxOpens times; never while a link lives, nor past l574MaxLive subs.
func TestL574DarkOpenThreeSubs(t *testing.T) {
	cs223Keys(t)
	setB449(t, true)
	run := func(on bool, subs int, silent func(*msub) bool) (opens int) {
		setL574(t, on)
		l574Silent(t, silent)
		now := time.Now()
		m, _ := l574Conn(true, subs, 1500*time.Millisecond, now)
		got := make(chan struct{}, 16)
		m.open = func(mPlane, []any) (mSub, any, error) {
			got <- struct{}{}
			return nil, nil, errors.New("no link")
		}
		for i := 0; i < 6; i++ {
			at := now.Add(time.Duration(i) * (l574Gap + 10*time.Millisecond))
			m.mu.Lock()
			m.callLikeAt = at
			m.lightRetryAt = time.Time{}
			n0 := m.l574N
			m.b449DarkOpenInnerLocked(m.subs, at)
			// not l574Gap later: no second one
			opened := m.lightOpening
			m.mu.Unlock()
			if opened {
				<-got
				opens++
				for d := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
					m.mu.Lock()
					busy := m.lightOpening
					m.mu.Unlock()
					if !busy {
						break
					}
					if time.Now().After(d) {
						t.Fatal("the open never ended")
					}
				}
				m.mu.Lock()
				m.lightRetryAt = time.Time{}
				m.b449DarkOpenInnerLocked(m.subs, at.Add(l574Gap/2))
				if on && m.l574N != n0+1 || m.lightOpening {
					t.Errorf("a second open within l574Gap (on=%v)", on)
				}
				m.mu.Unlock()
			}
		}
		return opens
	}
	all := func(*msub) bool { return true }
	if n := run(false, 3, all); n != 0 {
		t.Fatalf("key off: %d opens (the test does not show the freeze)", n)
	}
	if n := run(true, 3, all); n != l574MaxOpens {
		t.Fatalf("key on, three dark subs: %d opens, want %d", n, l574MaxOpens)
	}
	if n := run(true, 3, func(s *msub) bool { return s.idx != 1 }); n != 0 {
		t.Fatalf("a live link among them: %d opens", n)
	}
	if n := run(true, l574MaxLive+1, all); n != 0 {
		t.Fatalf("%d subs: %d opens", l574MaxLive+1, n)
	}
}

// darkcall's switch on a call without a records ring: key off it resends
// nothing ("covered=false", resent 0); key on the dark subs' kept chunks go on
// the new primary.
func TestL574UncoveredSwitchResends(t *testing.T) {
	cs223Keys(t)
	setDarkcall(t)
	holdDarkcallLoop(t)
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 2000, 0, true })
	for _, on := range []bool{false, true} {
		setL574(t, on)
		now := time.Now()
		m, s := l574Conn(true, 2, 1500*time.Millisecond, now)
		s[0].dc.isDark, s[1].dc.isDark = true, true
		to := &msub{m: m, idx: 2, missEnd: m.sendOff}
		to.lastRecv.Store(monoNano(now))
		m.mu.Lock()
		m.subs = append(m.subs, to)
		m.dcSwitchLocked(s[0], to, now, 0)
		n, p := len(to.q), m.primary.Load()
		m.mu.Unlock()
		if p != to {
			t.Fatal("no switch")
		}
		if want := map[bool]int{false: 0, true: 2}[on]; n != want {
			t.Fatalf("on=%v: %d chunks on the new primary, want %d", on, n, want)
		}
	}
}

// The call's last call-like window is older than callFreeTTL (a freeze of its
// own, or the recovery from the last outage), and the primary being left was
// left before (dcLeft: a stale switch): the stranded chunks still move.
func TestL574StaleSwitchOldCallResends(t *testing.T) {
	cs223Keys(t)
	setDarkcall(t)
	holdDarkcallLoop(t)
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 2000, 0, true })
	for _, c := range []struct {
		on   bool
		age  time.Duration
		want int
	}{{false, 7 * time.Second, 0}, {true, 7 * time.Second, 2}, {true, 2 * l574CallTTL, 0}} {
		setL574(t, c.on)
		now := time.Now()
		m, s := l574Conn(true, 2, 1500*time.Millisecond, now)
		m.callOn, m.callLikeAt = false, now.Add(-c.age)
		s[0].dcLeft, s[1].dcLeft = true, true
		to := &msub{m: m, idx: 2, missEnd: m.sendOff}
		to.lastRecv.Store(monoNano(now))
		m.mu.Lock()
		m.subs = append(m.subs, to)
		m.dcSwitchLocked(s[0], to, now, 0)
		n := len(to.q)
		m.mu.Unlock()
		if n != c.want {
			t.Fatalf("%+v: %d chunks on the new primary", c, n)
		}
	}
}

// l575: a link whose buffer filled before the cut is never "silent" (no write
// after its last read), but TCP_INFO says dark: the call opens anyway.
func TestL574DarkByTCPInfo(t *testing.T) {
	cs223Keys(t)
	setB449(t, true)
	for _, on := range []bool{false, true} {
		setL574(t, on)
		l574Silent(t, func(s *msub) bool { return s.idx != 1 })
		now := time.Now()
		m, s := l574Conn(true, 2, 1500*time.Millisecond, now)
		s[1].dc.txDark = true
		got := make(chan struct{}, 4)
		m.open = func(mPlane, []any) (mSub, any, error) { got <- struct{}{}; return nil, nil, errors.New("no link") }
		m.mu.Lock()
		m.b449DarkOpenLocked(m.subs, now)
		m.mu.Unlock()
		n := 0
		select {
		case <-got:
			n = 1
		case <-time.After(200 * time.Millisecond):
		}
		if on != (n == 1) {
			t.Fatalf("on=%v: %d opens", on, n)
		}
	}
}

// l575: an open is pending already (it waits in the pick queue): l574Gap
// later a second, latency-class one goes, once. Key off: none.
func TestL574SecondOpenWhilePending(t *testing.T) {
	cs223Keys(t)
	setB449(t, true)
	for _, on := range []bool{false, true} {
		setL574(t, on)
		l574Silent(t, func(*msub) bool { return true })
		now := time.Now()
		m, _ := l574Conn(true, 1, 1500*time.Millisecond, now)
		got, hold := make(chan struct{}, 4), make(chan struct{})
		m.open = func(mPlane, []any) (mSub, any, error) {
			got <- struct{}{}
			<-hold
			return nil, nil, errors.New("no link")
		}
		m.mu.Lock()
		m.lightOpening = true
		for i := 0; i < 4; i++ {
			at := now.Add(time.Duration(i) * (l574Gap + 10*time.Millisecond))
			m.b449DarkOpenLocked(m.subs, at)
		}
		m.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		n := len(got)
		close(hold)
		if want := map[bool]int{false: 0, true: 1}[on]; n != want {
			t.Fatalf("on=%v: %d second opens, want %d", on, n, want)
		}
		if on && m.b458LatAt.Load() == 0 {
			t.Fatal("not latency-class")
		}
	}
}

// l575: a conn that carried call-like bytes since it opened counts before the
// detector does; an idle echo, a download and an old conn do not.
func TestL574Young(t *testing.T) {
	cs223Keys(t)
	setL574(t, true)
	for _, c := range []struct {
		name      string
		sent, got uint64
		age       time.Duration
		want      bool
	}{{"call", 16000, 15000, 3 * time.Second, true}, {"echo", 100, 100, 3 * time.Second, false},
		{"download", 12, 1 << 20, 3 * time.Second, false}, {"old", 160000, 150000, 30 * time.Second, false}} {
		now := time.Now()
		m, _ := l574Conn(true, 1, 1100*time.Millisecond, now)
		m.callLikeAt, m.zsBorn, m.sendOff, m.r.next = time.Time{}, now.Add(-c.age), c.sent, c.got
		m.mu.Lock()
		if y := m.l574YoungLocked(m.subs, now); y != c.want {
			t.Errorf("%s: %v", c.name, y)
		}
		m.mu.Unlock()
	}
}

// l575: a rescue left the call with four subs: 5 s later, with two good ones,
// the extra ones go one a second, the dark one first; never below two, never
// while the primary or all the others are dark, never with the key off.
func TestL574TrimExtraSubs(t *testing.T) {
	cs223Keys(t)
	setL574(t, true)
	old := mconnCloseHS.Load()
	mconnCloseHS.Store(true)
	t.Cleanup(func() { mconnCloseHS.Store(old) })
	l574Silent(t, func(*msub) bool { return false })
	now := time.Now()
	trim := func(prep func(*mConn)) (closed []int) {
		m, _ := l574Conn(true, 4, 100*time.Millisecond, now)
		for _, s := range m.subs {
			s.rw = &mconnSub{closeHS: true}
		}
		m.l574At = now.Add(-l574TrimAfter)
		m.subs[2].dc.isDark = true
		if prep != nil {
			prep(m)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		live := append([]*msub(nil), m.subs...)
		for i := 0; i < 5; i++ {
			at := now.Add(time.Duration(i) * l574Gap)
			for k := 0; k < len(live); k++ {
				live[k].lastRecv.Store(monoNano(at.Add(-100 * time.Millisecond)))
			}
			for k, s := range live {
				if m.callLikeAt = at; m.l574TrimLocked(live, s, m.primary.Load(), at) {
					closed = append(closed, s.idx)
					live = append(live[:k:k], live[k+1:]...)
					break
				}
			}
		}
		return closed
	}
	if got := trim(nil); len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Errorf("closed %v, want [2 1]", got)
	}
	for name, prep := range map[string]func(*mConn){
		"primary dark": func(m *mConn) { m.subs[0].dc.isDark = true },
		"no rescue":    func(m *mConn) { m.l574At = time.Time{} },
		"others dark":  func(m *mConn) { m.subs[1].dc.isDark, m.subs[3].dc.isDark = true, true },
		"open pending": func(m *mConn) { m.lightOpening = true },
		"just rescued": func(m *mConn) { m.l574At = now.Add(4 * l574Gap) },
	} {
		if got := trim(prep); len(got) != 0 {
			t.Errorf("%s: closed %v", name, got)
		}
	}
	setL574(t, false)
	if got := trim(nil); len(got) != 0 {
		t.Errorf("key off: closed %v", got)
	}
}
