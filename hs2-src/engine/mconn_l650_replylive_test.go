package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func setL650(t *testing.T, on bool) {
	old := l650On.Load()
	l650On.Store(on)
	t.Cleanup(func() { l650On.Store(old) })
}

// l650Conn: خارج پس از یک آپلود: زیراتصال نخست a (اصلی) روی لینکی که ۳ ثانیه چیزی نخوانده و نوشتهٔ بی پاسخ دارد،
// واپسین بایت‌های آپلود از b رسیده و لینکش زنده است، و اتصال hedge دارد، پس با حجم گرفته «پرکار» است.
func l650Conn() (m *mConn, a, b *msub) {
	now, nowc := time.Now(), ctrlNow()
	m = &mConn{lite: true, h3: true, mode: planeLight}
	mk := func(i int, heard, recv time.Duration) *msub {
		s := &msub{m: m, idx: i, kick: make(chan struct{}, 1), dcMtr: &linkMeter{}}
		s.lastRecv.Store(monoNano(now.Add(-recv)))
		s.dcMtr.lastRd.Store(nowc - int64(heard))
		s.dcMtr.lastWr.Store(nowc - int64(heard) + 1000)
		s.dcMtr.pendSince.Store(nowc - int64(heard) + 1000)
		return s
	}
	a, b = mk(0, 3*time.Second, 3*time.Second), mk(1, 10*time.Millisecond, 20*time.Millisecond)
	m.sendCond.L = &m.mu
	m.subs = []*msub{a, b}
	m.primary.Store(a)
	m.r.next = 4000036
	return
}

// l650Reply: پاسخ ۳۲ بایتی مقصد و سپس بستن؛ دادهٔ پاسخ روی کدام زیراتصال نشست.
func l650Reply(t *testing.T, m *mConn, a, b *msub) (onA, onB bool) {
	t.Helper()
	c := getChunkN(mRecData, mDataHdr+32)
	c.n = 32
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.sendLocked(c); err != nil {
		t.Fatal(err)
	}
	if !m.h3Heavy {
		t.Fatal("the upload did not make the conn heavy: not the failure's path")
	}
	m.finLocked()
	has := func(s *msub) bool {
		if n := len(s.q); n == 0 || s.q[n-1].kind != mRecFin {
			t.Fatalf("no FIN on sub %d", s.idx)
		}
		return len(s.q) == 2
	}
	return has(a), has(b)
}

// شکست l647: پاسخ آپلود تنها روی زیراتصال اصلی تاریک می‌رفت و زیراتصال زنده تنها FIN می‌گرفت.
func TestL650ReplyLeavesDarkPrimary(t *testing.T) {
	setHedge3(t, true)
	for _, on := range []bool{false, true} {
		setL650(t, on)
		m, a, b := l650Conn()
		n := l650Stat.moves.Load()
		onA, onB := l650Reply(t, m, a, b)
		if onB != on || onA == on {
			t.Fatalf("key %v: reply on the dark primary %v, on the live sub %v", on, onA, onB)
		}
		if moved := l650Stat.moves.Load() - n; (moved == 1) != on {
			t.Fatalf("key %v: moves %d", on, moved)
		}
	}
}

func TestL650Reply(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	setL664(t, false, new(atomic.Int64)) // قاعدهٔ زمانی خود l650؛ سند ACK در TestL664WrongGuess
	fresh := func(s *msub) { s.dcMtr.lastRd.Store(ctrlNow()) }
	old := func(s *msub) { s.dcMtr.lastRd.Store(ctrlNow() - int64(3*time.Second)) }
	for _, c := range []struct {
		name string
		live bool // پاسخ روی b
		set  func(m *mConn, a, b *msub)
	}{
		{"مقصد کند", true, func(m *mConn, a, b *msub) { b.lastRecv.Store(monoNano(time.Now().Add(-2 * time.Second))) }},
		{"لینک اصلی زنده", false, func(m *mConn, a, b *msub) { fresh(a) }},
		{"لینک اصلی بیکار", false, func(m *mConn, a, b *msub) {
			a.dcMtr.lastWr.Store(a.dcMtr.lastRd.Load() - 1)
			a.dcMtr.pendSince.Store(0)
		}},
		{"هر دو خاموش", false, func(m *mConn, a, b *msub) { old(b) }},
		{"دیگری چیزی تازه‌تر نگرفته", false, func(m *mConn, a, b *msub) { b.lastRecv.Store(a.lastRecv.Load() - 1) }},
		{"دیگری در حال بستن", false, func(m *mConn, a, b *msub) { b.closeHS = true }},
		{"پاسخ‌های پیشین رسیده‌اند", true, func(m *mConn, a, b *msub) { m.sendOff, a.lastPush = 500, time.Now().Add(-10*time.Second) }},
		{"پاسخ پیشین شاید در راه است", false, func(m *mConn, a, b *msub) { m.sendOff, a.lastPush = 500, time.Now().Add(-3*time.Second) }},
		{"ایران", false, func(m *mConn, a, b *msub) { m.iran = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, a, b := l650Conn()
			c.set(m, a, b)
			if onA, onB := l650Reply(t, m, a, b); onB != c.live || onA == c.live {
				t.Fatalf("on primary %v, on the other %v", onA, onB)
			}
		})
	}
}
