package engine

import (
	"testing"
	"time"
)

func p31PairKey(t *testing.T, on bool) {
	t.Helper()
	o := p31PairWatch.Load()
	t.Cleanup(func() { p31PairWatch.Store(o) })
	p31PairWatch.Store(on)
}

// پیام روی دو زیراتصال کند (rtt ۶۰۰ms) رفت و هر دو لینک ۱٫۷ ثانیه پس از ثبت خاموش شمرده شدند: بایت یک بار به
// سومی زنده می‌رسد. کلید خاموش: فهرست پیش از آن رها شده است.
func TestP31PairWatchThirdLive(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		p31PairKey(t, on)
		c := &msub{m: m, idx: 2, missEnd: 1 << 40, dcMtr: &linkMeter{}}
		m.subs = append(m.subs, c)
		now := time.Now()
		off := m.sendOff
		ch := cs223Chunk(off, 100)
		m.sendOff += 100
		for _, s := range []*msub{a, b} {
			s.sent, s.q, s.cur = []sentRec{{c: ch, t: now}}, nil, ch // در راه
			s.dcMtr.rttMicros.Store(600000)
		}
		m.l613At = now.Add(-time.Second)
		m.l613ThirdLocked(off, 3, now)
		if !m.l596Reg {
			t.Fatal("پیام تنک در فهرست نرفت")
		}
		nowc := ctrlNow()
		m.l596T = nowc - int64(1700*time.Millisecond)
		l596Tick(time.Now(), nowc)
		if m.l596Reg != on || len(c.q) != 0 {
			t.Fatalf("on=%v: پیش از خاموشی در فهرست %v، صف %d", on, m.l596Reg, len(c.q))
		}
		dark[a], dark[b] = true, true
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		lo, hi, n := l477Offs(c)
		if on && (n == 0 || n > 200 || lo != off || hi != off+100) || !on && n != 0 {
			t.Fatalf("on=%v: %d بایت [%d,%d) روی زیراتصال زنده", on, n, lo, hi)
		}
	}
}

// فهرست پیش از آستانهٔ خاموشی لینک کند (3*600ms) رها نمی‌کند؛ لینک تند و کلید خاموش همان l596Calm.
func TestP31PairWatchCalm(t *testing.T) {
	p32TxKeys(t, false) // JOINWATCH همین را بلندتر می‌کند
	for _, c := range []struct {
		on   bool
		rtt  uint64
		age  time.Duration
		want bool
	}{{true, 600000, 1700 * time.Millisecond, true}, {false, 600000, 1700 * time.Millisecond, false},
		{true, 85000, 1700 * time.Millisecond, false}, {true, 600000, 2500 * time.Millisecond, false}} {
		m, a, b, _ := l596WatchConn(t, true)
		p31PairKey(t, c.on)
		l596Send(t, m)
		b.cur, b.q = b.q[0], nil
		b.dcMtr.rttMicros.Store(c.rtt)
		_ = a
		nowc := ctrlNow()
		m.l596T = nowc - int64(c.age)
		l596Tick(time.Now(), nowc)
		if m.l596Reg != c.want {
			t.Errorf("%+v: در فهرست %v", c, m.l596Reg)
		}
	}
}
