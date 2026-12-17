package engine

import "testing"

func setL549(t *testing.T, on bool) {
	old := l549LiveOpen.Load()
	l549LiveOpen.Store(on)
	t.Cleanup(func() { l549LiveOpen.Store(old) })
}

// l549Case: r3B id 7607060828748174702 at +41.3 s: Iran's primary sub 0 just
// died; subs 1-3 are retired (idle second-sub close), sub 5 is closing
// (CLOSE-REQ sent at +39.3 s, the exit's only sub, 6.4 MB still queued there).
func l549Case() *mConn {
	m := &mConn{iran: true, mode: planeLight, lite: true}
	m.subs = []*msub{
		{m: m, idx: 1, retired: true},
		{m: m, idx: 2, retired: true},
		{m: m, idx: 3, retired: true},
		{m: m, idx: 5, retired: true, closeHS: true},
	}
	return m
}

func TestL549NoLiveOpen(t *testing.T) {
	setL549(t, false)
	m := l549Case()
	m.mu.Lock()
	if m.l549NoLiveOpenLocked() {
		t.Fatal("key off: no open while retiring subs remain (rc15p9: len(m.subs) >= 2)")
	}
	m.mu.Unlock()

	setL549(t, true)
	m = l549Case()
	m.mu.Lock()
	if !m.l549NoLiveOpenLocked() {
		t.Fatal("key on: every sub retiring/closing must open a light sub (r3B, r7B, r9B chain)")
	}
	n0 := l549Stat.opens.Load()
	m.l549NoteOpenLocked()
	if l549Stat.opens.Load() != n0+1 {
		t.Fatal("open not counted")
	}
	m.mu.Unlock()

	// Not taken: one live sub left (the usual idle second-sub close: no
	// churn), no sub at all (the plain len < 2 rule opens), conn ended or
	// closing, handshake, the exit side.
	cases := map[string]func(m *mConn){
		"onelive":   func(m *mConn) { m.subs = append(m.subs, &msub{m: m, idx: 6}) },
		"nosub":     func(m *mConn) { m.subs = nil },
		"ended":     func(m *mConn) { m.ended = true },
		"closing":   func(m *mConn) { m.closing = true },
		"handshake": func(m *mConn) { m.handshaking = true },
		"exit":      func(m *mConn) { m.iran = false },
	}
	for name, f := range cases {
		m := l549Case()
		f(m)
		m.mu.Lock()
		if m.l549NoLiveOpenLocked() {
			t.Errorf("%s: opened", name)
		}
		m.mu.Unlock()
	}

	// A sub that is dead, closing after its queue, or being ended by b449
	// is not live either.
	for name, f := range map[string]func(s *msub){
		"dead":       func(s *msub) { s.dead = true },
		"closeAfter": func(s *msub) { s.closeAfter = true },
		"b449Kill":   func(s *msub) { s.b449Kill = true },
	} {
		m := l549Case()
		s := &msub{m: m, idx: 7}
		f(s)
		m.subs = append(m.subs, s)
		m.mu.Lock()
		if !m.l549NoLiveOpenLocked() {
			t.Errorf("%s: a sub that cannot carry data counted as live", name)
		}
		m.mu.Unlock()
	}
}
