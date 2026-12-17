package engine

import (
	"testing"
	"time"
)

func setL537(t *testing.T, on bool) {
	old, oldI := l537LastSub.Load(), l537IdleHold.Load()
	l537LastSub.Store(on)
	l537IdleHold.Store(on)
	t.Cleanup(func() { l537LastSub.Store(old); l537IdleHold.Store(oldI) })
}

// l537Case: an Iran conn whose last sub s is retired and already removed
// (subGone's state when it asks).
func l537Case() (*mConn, *msub) {
	m := &mConn{iran: true}
	s := &msub{m: m, idx: 3, retired: true}
	return m, s
}

func TestL537LastRetire(t *testing.T) {
	setL537(t, false)
	m, s := l537Case()
	m.mu.Lock()
	if m.l537LastRetireLocked(s) {
		t.Fatal("key off: a retired last sub stays a clean end (rc15p9)")
	}
	m.mu.Unlock()

	setL537(t, true)
	n0 := l537Stat.lastSub.Load()
	m, s = l537Case()
	m.mu.Lock()
	got := m.l537LastRetireLocked(s)
	m.mu.Unlock()
	if !got || l537Stat.lastSub.Load() != n0+1 {
		t.Fatalf("key on: got %v count %d->%d", got, n0, l537Stat.lastSub.Load())
	}

	// Not taken: another sub left, the peer finished, the user closed, an open
	// in flight, the handshake, the exit side, a sub that was not retired.
	cases := map[string]func(m *mConn, s *msub){
		"othersub":  func(m *mConn, s *msub) { m.subs = []*msub{{m: m, idx: 4}} },
		"peerfin":   func(m *mConn, s *msub) { m.peerFin = true },
		"closing":   func(m *mConn, s *msub) { m.closing = true },
		"ended":     func(m *mConn, s *msub) { m.ended = true },
		"opening":   func(m *mConn, s *msub) { m.lightOpening = true },
		"stopening": func(m *mConn, s *msub) { m.stOpening = true },
		"bulkopen":  func(m *mConn, s *msub) { m.bulkOpening = true },
		"handshake": func(m *mConn, s *msub) { m.handshaking = true },
		"exit":      func(m *mConn, s *msub) { m.iran = false },
		"dead":      func(m *mConn, s *msub) { s.retired = false },
	}
	for name, f := range cases {
		m, s := l537Case()
		f(m, s)
		m.mu.Lock()
		if m.l537LastRetireLocked(s) {
			t.Errorf("%s: must keep the old rule", name)
		}
		m.mu.Unlock()
	}
}

func TestL537IdleHold(t *testing.T) {
	now := time.Now()
	mk := func(ooo bool, age time.Duration, ready int) (*mConn, *msub) {
		m := &mConn{iran: true}
		if ooo {
			m.r.ooo = []rchunk{{}}
		}
		m.r.lastProgress = now.Add(-age)
		m.r.readyBytes = ready
		return m, &msub{m: m, idx: 1}
	}
	hold := func(m *mConn, s *msub) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.l537IdleHoldLocked(s, now)
	}
	setL537(t, false)
	if m, s := mk(true, 5*time.Second, 0); hold(m, s) {
		t.Fatal("key off: the idle close is the old rule")
	}
	setL537(t, true)
	if m, s := mk(true, 5*time.Second, 0); !hold(m, s) {
		t.Fatal("old hole: the idle second sub must be kept")
	}
	if m, s := mk(false, 0, mRecvBuf); !hold(m, s) {
		t.Fatal("full ready buffer: the idle second sub must be kept")
	}
	if m, s := mk(true, 200*time.Millisecond, 0); hold(m, s) {
		t.Fatal("a young reorder hole is a stripe's ordinary state: close as before")
	}
	if m, s := mk(false, 5*time.Second, 0); hold(m, s) {
		t.Fatal("nothing pending: close as before")
	}
	m, s := mk(true, 5*time.Second, 0)
	m.iran = false
	if hold(m, s) {
		t.Fatal("exit side: unchanged")
	}
}
