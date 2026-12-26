package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// l674Keys: نجات l478 روشن و همهٔ لینک‌ها تاریک.
func l674Keys(t *testing.T) {
	f0, h0, i0 := l478FastOpen.Swap(true), cs226SilentHook.Load(), l478Inflight.Load()
	l663Dark(true)
	cs226SilentHook.Store(l478SilHook.Load())
	t.Cleanup(func() {
		l663Until(t, "rescue slots leaked", func() bool { return l478Inflight.Load() == i0 })
		l478FastOpen.Store(f0)
		cs226SilentHook.Store(h0)
	})
}

var errL674 = errors.New("l674 test open")

// l674Conn: اتصالی تاریک که گشایش‌هایش راه واقعی openLight و صف b457 را می‌روند؛ picked پس از گرفتن نوبت.
func l674Conn(picked func(resc bool)) *mConn {
	m, s, e := l663Conn()
	s.m = m
	s.lastRecv.Store(monoNano(time.Now().Add(-2 * time.Second)))
	m.open = func(mPlane, []any) (mSub, any, error) {
		resc := m.l663Resc.Load() > 0
		rel, dead := b457PickAcquireDG(context.Background(), false, e)
		if dead {
			return nil, nil, errL674
		}
		picked(resc)
		rel()
		return nil, nil, errL674
	}
	return m
}

func l674Tick(m *mConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.l663TickLocked(m.subs)
	m.b449DarkOpenInnerLocked(m.subs, time.Now())
}

func l674Up(m *mConn) {
	m.mu.Lock()
	m.lightOpening = true
	m.mu.Unlock()
	go m.openLight(nil)
}

func l674Queued(m *mConn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.l663Up != nil
}

// لینک زنده یا سقف پر نجات: ارتقا در صف می‌ماند. سهم که باز شد یک بار رها می‌کند و همان دم نجات آغاز می‌شود.
func TestL674LeaveOnlyWithRescue(t *testing.T) {
	setL663(t, 1)
	l674Keys(t)
	full := *b457PickCap.Load()
	full <- struct{}{}
	y0, r0 := l663Stat.yield.Load(), l663Stat.resc.Load()
	var resc, norm atomic.Int64
	m := l674Conn(func(r bool) {
		if r {
			resc.Add(1)
		} else {
			norm.Add(1)
		}
	})
	l674Up(m)
	l663Until(t, "not queued", func() bool { return l674Queued(m) })
	l663Dark(false)
	cs226SilentHook.Store(l478SilHook.Load())
	l674Tick(m)
	l663Dark(true)
	cs226SilentHook.Store(l478SilHook.Load())
	l478Inflight.Add(l478Global)
	for i := 0; i < 50; i++ {
		l674Tick(m)
	}
	stay := l674Queued(m) && l663Stat.yield.Load() == y0
	l478Inflight.Add(-l478Global)
	if !stay {
		t.Fatal("left the queue with no rescue to take its place")
	}
	l674Tick(m)
	l663Until(t, "no rescue", func() bool { return resc.Load() == 1 })
	for i := 0; i < 50; i++ {
		l674Tick(m)
	}
	if y, r := l663Stat.yield.Load()-y0, l663Stat.resc.Load()-r0; y != 1 || r != 1 || norm.Load() != 0 || len(full) != 1 {
		t.Fatalf("yield %d resc %d normal picks %d", y, r, norm.Load())
	}
}

// داده در میانهٔ رها کردن رسید، یا ارتقا همان دم باز شد: سهم نجات پس داده می‌شود.
func TestL674ReserveBack(t *testing.T) {
	setL663(t, 1)
	l674Keys(t)
	*b457PickCap.Load() <- struct{}{}
	i0 := l478Inflight.Load()
	for _, ok := range []bool{true, false} {
		m := l674Conn(func(bool) {})
		m.lightOpening, m.lightOpenT0, m.l663Up = true, time.Now(), make(chan struct{})
		l674Tick(m)
		m.mu.Lock()
		if m.l663Then == nil || l478Inflight.Load() != i0+1 {
			t.Fatal("no reserve")
		}
		m.lightOpening = false
		m.subs[0].lastRecv.Store(monoNano(time.Now()))
		m.l663Then(ok)
		m.l663Then = nil
		if m.lightOpening || m.l674Resv || l478Inflight.Load() != i0 {
			t.Fatalf("ok=%v: the reserve leaked", ok)
		}
		m.mu.Unlock()
	}
}

// بیکار (l511، سه ثانیه سکوت و بی شرط تازگی b449): ارتقای در صف جایش را به آن هم می‌دهد.
func TestL674IdleLeave(t *testing.T) {
	setL663(t, 1)
	l674Keys(t)
	*b457PickCap.Load() <- struct{}{}
	old := l511SilentHook.Load()
	l511SilentHook.Store(l478SilHook.Load())
	t.Cleanup(func() { l511SilentHook.Store(old) })
	var resc atomic.Int64
	m := l674Conn(func(r bool) {
		if r {
			resc.Add(1)
		}
	})
	m.subs[0].lastRecv.Store(monoNano(time.Now().Add(-2 * b449DarkRecent)))
	l674Up(m)
	l663Until(t, "not queued", func() bool { return l674Queued(m) })
	l674Tick(m)
	if !l674Queued(m) {
		t.Fatal("b449 took a conn silent past its window")
	}
	m.mu.Lock()
	m.l511TickLocked(m.subs, time.Now())
	m.mu.Unlock()
	l663Until(t, "no idle rescue", func() bool { return resc.Load() == 1 })
}

// ۲۰ هزار ارتقای در صف که همه تاریک‌اند، سقف نجات ۲۵۶، تیک هر ۲۵۰ میلی‌ثانیه و ارتقای دوباره مانند mconn.go: هر رها
// کردن یک نجات است، شمارشان از شمار اتصال‌ها نمی‌گذرد، همه نوبت می‌گیرند و چیزی نشت نمی‌کند.
func TestL674Scale20k(t *testing.T) {
	setL663(t, 2)
	l674Keys(t)
	const n = 20000
	y0, r0, n0 := l663Stat.yield.Load(), l663Stat.resc.Load(), l663Norm.Load()
	var left, picks, ups atomic.Int64
	left.Store(n)
	ms, done := make([]*mConn, n), make([]atomic.Bool, n)
	for i := range ms {
		ms[i] = l674Conn(func(bool) {
			picks.Add(1)
			time.Sleep(200 * time.Microsecond)
			if !done[i].Swap(true) {
				left.Add(-1)
			}
		})
		ups.Add(1)
		l674Up(ms[i])
	}
	t0 := time.Now()
	var work time.Duration
	for left.Load() > 0 {
		if time.Since(t0) > 60*time.Second {
			t.Fatalf("%d of %d never got a turn", left.Load(), n)
		}
		p0 := time.Now()
		for i, m := range ms {
			if done[i].Load() {
				continue
			}
			l674Tick(m)
			m.mu.Lock()
			again := !m.lightOpening && !p0.Before(m.lightRetryAt)
			if again {
				m.lightOpening = true
			}
			m.mu.Unlock()
			if again {
				ups.Add(1)
				go m.openLight(nil)
			}
		}
		work += time.Since(p0)
		time.Sleep(max(0, b449DarkFast-time.Since(p0)))
	}
	l663Until(t, "normal count leaked", func() bool { return l663Norm.Load() == n0 && len(l663Lane) == 0 })
	y, r := l663Stat.yield.Load()-y0, l663Stat.resc.Load()-r0
	t.Logf("%d conns in %v (tick work %v): upgrades %d yield %d resc %d picks %d", n, time.Since(t0).Round(time.Millisecond), work.Round(time.Millisecond), ups.Load(), y, r, picks.Load())
	if y > n || r != y || ups.Load() > n+n/100 {
		t.Fatalf("yield %d resc %d upgrades %d", y, r, ups.Load())
	}
}
