package engine

import (
	"testing"
	"time"
)

// l540 r4B mechanism: a lite conn over the sub-resend scope (keeps nothing),
// dup on, primary queue full, second sub warm. Key off: the chunk goes ONLY
// on the second sub — the copy a dead second link loses for good (the gap
// "missing bytes never arrived"). Key on: the send waits for the primary and
// then the chunk rides it (and the second sub), once.
func l540Conn(t *testing.T) (*mConn, *msub, *msub) {
	t.Helper()
	m := &mConn{lite: true, iran: false, mode: planeLight, sendOff: 300 << 20}
	m.sendCond.L = &m.mu
	a := &msub{m: m, idx: 0, kick: make(chan struct{}, 1)}
	b := &msub{m: m, idx: 1, kick: make(chan struct{}, 1)}
	a.qBytes = mSubQueueLite // full
	b.lastPush = time.Now()  // warm
	m.subs = []*msub{a, b}
	m.primary.Store(a)
	if m.anyKeepLocked() {
		t.Fatal("test conn keeps copies")
	}
	return m, a, b
}

func l540Chunk() *mchunk {
	c := getChunkN(mRecData, mDataHdr+16000)
	c.n = 16000
	return c
}

func setL540(t *testing.T, on bool) {
	t.Helper()
	o := l540DupPrim.Load()
	t.Cleanup(func() { l540DupPrim.Store(o) })
	l540DupPrim.Store(on)
}

func TestL540DupPrimOffLoneCopy(t *testing.T) {
	setL540(t, false)
	m, a, b := l540Conn(t)
	m.mu.Lock()
	err := m.sendLocked(l540Chunk())
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(a.q) != 0 || len(b.q) != 1 {
		t.Fatalf("key off: primary %d / second %d chunks, want the lone copy on the second sub (0/1)", len(a.q), len(b.q))
	}
	t.Logf("key off: chunk [%d,+%d) only on non-primary sub 1 (no kept copy): the r4B gap", b.q[0].off, b.q[0].n)
}

func TestL540DupPrimOnWaits(t *testing.T) {
	setL540(t, true)
	m, a, b := l540Conn(t)
	w0 := l540Stat.waits.Load()
	done := make(chan error, 1)
	go func() {
		m.mu.Lock()
		err := m.sendLocked(l540Chunk())
		m.mu.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("key on: send returned (%v) while the primary was full", err)
	case <-time.After(100 * time.Millisecond):
	}
	m.mu.Lock()
	if len(b.q) != 0 {
		m.mu.Unlock()
		t.Fatal("key on: lone copy queued on the second sub")
	}
	a.qBytes = 0 // the primary's writer took its queue
	m.sendCond.Broadcast()
	m.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(a.q) != 1 || len(b.q) != 1 || a.q[0] != b.q[0] || a.q[0].off != 300<<20 {
		t.Fatalf("key on: primary %d / second %d chunks, want the same chunk on both", len(a.q), len(b.q))
	}
	if l540Stat.waits.Load() == w0 {
		t.Fatal("no wait counted")
	}
	if m.sendOff != 300<<20+16000 {
		t.Fatalf("sendOff %d: chunk placed twice or not at all", m.sendOff)
	}
}

// A dark primary (or a kept conn) keeps the old rule: the copy goes on the
// live second sub at once.
func TestL540DupPrimDarkOrKeptOldRule(t *testing.T) {
	setL540(t, true)
	oc := b262CoverOn.Load()
	t.Cleanup(func() { b262CoverOn.Store(oc) })
	b262CoverOn.Store(true)
	m, a, b := l540Conn(t)
	a.dc.txDark = true
	m.mu.Lock()
	if m.l540DupPrimWaitLocked(a, nil, 16000) {
		m.mu.Unlock()
		t.Fatal("waited on a dark primary")
	}
	a.dc.txDark = false
	if !m.l540DupPrimWaitLocked(a, nil, 16000) {
		m.mu.Unlock()
		t.Fatal("no wait on a live full primary")
	}
	if m.l540DupPrimWaitLocked(a, a, 16000) {
		m.mu.Unlock()
		t.Fatal("waited on the l480-skipped primary")
	}
	m.stN = 2
	if m.l540DupPrimWaitLocked(a, nil, 16000) {
		m.mu.Unlock()
		t.Fatal("waited on a striped conn")
	}
	m.mu.Unlock()
	_ = b
}
