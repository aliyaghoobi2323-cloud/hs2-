package engine

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func setL669(t *testing.T, on bool, hold time.Duration) {
	o, h := l669On.Load(), l669Hold
	l669On.Store(on)
	l669Hold = hold
	t.Cleanup(func() { l669On.Store(o); l669Hold = h })
}

// l669Orphan: ترتیب بذر 2000003 از TestL584Fuzz، گام به گام و بی زمان‌بندی:
// زیراتصال 1 در خارج می‌میرد، سپس CLOSE-REQ، ACK و DONE روی زیراتصال 0.
func l669Orphan(t *testing.T) *mConn {
	t.Helper()
	setLite(t, true)
	setCloseHS(t, true)
	resetLiteBudget()
	or, oo, oc := rescueRstOn.Load(), rescueOn.Load(), rescueRecOn.Load()
	t.Cleanup(func() { rescueRstOn.Store(or); rescueOn.Store(oo); rescueRecOn.Store(oc) })
	rescueRstOn.Store(true) // مانند تولید: این راه از rr156 نمی‌گذرد
	rescueOn.Store(true)
	rescueRecOn.Store(true)
	m := newMConnExit(669)
	m.mu.Lock()
	m.rscCap = true
	m.mu.Unlock()
	closeAtEnd(t, m)
	a0, b0 := net.Pipe()
	a1, b1 := net.Pipe()
	m.attach(newTSub(b0), 0)
	m.attach(newTSub(b1), 1)
	a1.Close()
	mWaitFor(t, "sub 1 gone", 2*time.Second, func() bool { return liveSubs(m) == 1 })
	a0.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := a0.Write([]byte{mRecCloseReq}); err != nil {
		t.Fatal(err)
	}
	ack := make([]byte, mFinLen)
	if _, err := io.ReadFull(a0, ack); err != nil || ack[0] != mRecCloseAck {
		t.Fatalf("no CLOSE-ACK: % x %v", ack, err)
	}
	if _, err := a0.Write([]byte{mRecCloseDone}); err != nil {
		t.Fatal(err)
	}
	a0.Close()
	mWaitFor(t, "no sub left", 2*time.Second, func() bool { return liveSubs(m) == 0 })
	return m
}

func l669Dead(m *mConn, d time.Duration) bool {
	select {
	case <-m.GetDieCh():
		return true
	case <-time.After(d):
		return false
	}
}

// خارج پس از بستن تمیز واپسین زیراتصال: کلید خاموش هرگز پایان نمی‌گیرد (نشت
// rc15p26)، کلید روشن پس از مهلت پایان می‌گیرد و خواننده خطا می‌بیند، نه EOF.
func TestL669ExitOrphanEnds(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		setL669(t, false, 100*time.Millisecond)
		if m := l669Orphan(t); l669Dead(m, time.Second) {
			t.Fatalf("key off: ended (%v): the test shows nothing", m.err)
		}
	})
	t.Run("on", func(t *testing.T) {
		setL669(t, true, 100*time.Millisecond)
		n := l669Stat.ended.Load()
		m := l669Orphan(t)
		_, err := io.ReadAll(m)
		if !errors.Is(err, errMConnSubsDied) || !l669Dead(m, time.Second) {
			t.Fatalf("read err %v, want every sub died", err)
		}
		if l669Stat.ended.Load() != n+1 {
			t.Fatal("not counted")
		}
	})
}

// پیوستن پیش از پایان مهلت: اتصال می‌ماند و داده می‌گذرد؛ زمان‌سنج کهنه پس از
// صفر شدن دوباره کاری نمی‌کند.
func TestL669JoinInTime(t *testing.T) {
	setL669(t, true, 400*time.Millisecond)
	m := l669Orphan(t)
	a, b := net.Pipe()
	defer a.Close()
	m.attach(newTSub(b), 1)
	if l669Dead(m, 700*time.Millisecond) {
		t.Fatalf("ended with a live sub: %v", m.err)
	}
	go m.Write([]byte("hello"))
	a.SetDeadline(time.Now().Add(2 * time.Second))
	rec := make([]byte, mDataHdr+5)
	if _, err := io.ReadFull(a, rec); err != nil || rec[0] != mRecData || string(rec[mDataHdr:]) != "hello" {
		t.Fatalf("after the join: % x %v", rec, err)
	}
	m.mu.Lock()
	old := m.l669Gen
	m.l669Gen++ // پیوستن یا صفر شدن تازه
	s := m.subs
	m.subs = nil
	m.mu.Unlock()
	m.l669Fire(old)
	m.mu.Lock()
	ended := m.ended
	m.subs = s
	m.mu.Unlock()
	if ended {
		t.Fatal("a stale timer ended the connection")
	}
}

// ایران را l537 می‌پوشاند؛ اتصال بسته یا دارای زیراتصال زمان‌سنج نمی‌گیرد.
func TestL669ArmScope(t *testing.T) {
	setL669(t, true, time.Hour)
	for name, m := range map[string]*mConn{
		"iran": {iran: true}, "closing": {closing: true}, "ended": {ended: true}, "has a sub": {subs: []*msub{{}}},
	} {
		m.mu.Lock()
		m.l669ArmLocked()
		m.mu.Unlock()
		if m.l669Gen != 0 {
			t.Errorf("%s: armed", name)
		}
	}
}
