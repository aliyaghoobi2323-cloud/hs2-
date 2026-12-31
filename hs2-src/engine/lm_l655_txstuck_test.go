package engine

import (
	"context"
	"testing"
	"time"
)

func setL655(t *testing.T, on bool) {
	old, oj, of := l655On.Load(), l590Join.Load(), l627First.Load()
	l655On.Store(on)
	l627First.Store(on)
	l590Join.Store(true)
	l576Sec.Store(0)
	t.Cleanup(func() { l655On.Store(old); l590Join.Store(oj); l627First.Store(of) })
}

// نشان: RTO بلند با backoff صفر (نمونهٔ RTT ‏۲۲ ثانیه‌ای) زود، backoff تنها پس از ایست بلندتر؛ اتلاف عادی هرگز.
func TestL655Step(t *testing.T) {
	const ms = int64(time.Millisecond)
	type smp struct {
		at      int64 // ms
		acked   uint64
		unacked uint32
		rto     uint32 // ms
		want    bool
	}
	for _, c := range []struct {
		name string
		s    []smp
	}{
		{"یخ‌زده RTO ‏۲۲ ثانیه", []smp{{0, 1, 500, 300, false}, {200, 5, 500, 22600, false}, {400, 5, 500, 22600, false}, {600, 5, 500, 22600, true},
			{800, 9, 400, 22600, true}, {1000, 20, 300, 9000, false}}},
		{"backoff در قطع", []smp{{0, 1, 9, 300, false}, {400, 1, 9, 600, false}, {800, 1, 9, 1200, false}, {1600, 1, 9, 2400, true}, {1800, 9, 0, 2400, false}}},
		{"اتلاف ۴٪: یک RTO", []smp{{0, 1, 9, 300, false}, {200, 1, 9, 300, false}, {400, 1, 9, 600, false}, {600, 1, 9, 600, false}, {900, 1, 9, 1200, false}, {1000, 3, 9, 400, false}}},
		{"بیکار با RTO بلند", []smp{{0, 1, 0, 22600, false}, {5000, 1, 0, 22600, false}, {10000, 1, 0, 22600, false}, {10200, 1, 3, 22600, false}}},
		{"پرصف ولی پیش‌رونده", []smp{{0, 1, 900, 6000, false}, {200, 2, 900, 6000, false}, {400, 3, 900, 6000, false}, {600, 4, 900, 6000, false}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var s l655St
			for i, x := range c.s {
				if on := s.step(tcpStat{bytesAcked: x.acked, unacked: x.unacked, rtoUs: x.rto * 1000, minRttUs: 80000}, 1+x.at*ms); on != x.want {
					t.Fatalf("نمونهٔ %d: %v", i, on)
				}
			}
		})
	}
}

// حلقه: نشان، جایگزینی تنها برای لینکی که می‌شنود و با سقف، و پس از پاک شدن retiring بی بستن اتصال.
func TestL655Pass(t *testing.T) {
	a, b, c := newL576Link("10.0.0.1"), newL576Link("10.0.0.2"), newL576Link("10.0.0.3")
	lm, add := l576Pool(a, b)
	add()
	lm.links = append(lm.links, &managedLink{link: c, id: 2, mtr: c.mtr})
	st := map[Link]tcpStat{a: {unacked: 9, rtoUs: 22e6, bytesAcked: 5}, b: {unacked: 9, rtoUs: 3e5, bytesAcked: 5}, c: {unacked: 9, rtoUs: 22e6, bytesAcked: 5}}
	read := func(l Link) (tcpStat, bool) { s, ok := st[l]; return s, ok }
	sts := map[*managedLink]*l655St{}
	n0 := l655Stat.now.Load()
	now := ctrlNow()
	pass := func(d time.Duration) {
		for e := now + int64(d); now < e; {
			now += int64(l655Tick)
			s := st[b]
			s.bytesAcked++
			st[b] = s
			a.mtr.lastRd.Store(now)
			c.mtr.lastRd.Store(now)
			lm.l655Pass(sts, now, read)
		}
	}
	pass(time.Second)
	if !l655Stuck(a.mtr) || l655Stuck(b.mtr) || !l655Stuck(c.mtr) || lm.links[0].degraded {
		t.Fatal("نشان نادرست")
	}
	if !lm.steerCutNewLocked(lm.links[0]) || lm.steerCutNewLocked(lm.links[1]) || !l488Avoid(a.mtr, now) || l576Heard(a.mtr, now) {
		t.Fatal("انتخاب نشان را نمی‌بیند")
	}
	pass(3 * time.Second)
	if x, y := lm.links[0].degraded, lm.links[2].degraded; x == y {
		t.Fatalf("سقف یک جایگزینی: %v %v", x, y)
	}
	i := 0
	if lm.links[2].degraded {
		i = 2
	}
	st[lm.links[i].link] = tcpStat{bytesAcked: 9}
	pass(time.Second)
	if ml := lm.links[i]; ml.degraded || ml.draining || !ml.retiring || l655Stuck(ml.mtr) {
		t.Fatal("پس از پاک شدن باید retiring باشد")
	}
	lm.links = lm.links[1:2]
	pass(time.Second)
	if l655Stat.now.Load() != n0 {
		t.Fatalf("نشان ماند: %d", l655Stat.now.Load()-n0)
	}
}

// گشایش نخست پشت لینکی که می‌شنود ولی نمی‌فرستد: به لینک زنده می‌رود و سرآیندی روی لینک یخ‌زده نمی‌رود.
func TestL655FirstOpenMoves(t *testing.T) {
	setL576(t, false)
	setLite(t, true)
	for _, on := range []bool{false, true} {
		setL655(t, on)
		dark, live := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
		dark.syn, dark.gate = true, make(chan struct{})
		l576Hear(t, dark.mtr)
		l576Hear(t, live.mtr)
		live.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute)) // HS2_L627_ACKDST
		lm, add := l576Pool(dark, live)
		e := &mconnEdge{ctx: context.Background(), lm: lm, port: 2090, id: 655}
		ch := l576Go(e, nil)
		mWaitFor(t, "گشایش روی لینک یخ‌زده", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		dark.mtr.l655Tx.Store(on) // تنها حلقهٔ کلید روشن نشان می‌گذارد
		var r l576Res
		select {
		case r = <-ch:
			if !on {
				t.Fatal("کلید خاموش: نباید جابه‌جا شود")
			}
		case <-time.After(1500 * time.Millisecond):
			if on {
				t.Fatal("گشایش پشت لینک یخ‌زده ماند")
			}
		}
		close(dark.gate)
		if !on {
			r = <-ch
		}
		if r.err != nil {
			t.Fatal(r.err)
		}
		time.Sleep(100 * time.Millisecond)
		if w := map[bool][2]int64{false: {1, 0}, true: {0, 1}}[on]; dark.headers.Load() != w[0] || live.headers.Load() != w[1] {
			t.Fatalf("کلید %v: سرآیند یخ‌زده %d زنده %d", on, dark.headers.Load(), live.headers.Load())
		}
		if on && live.role.Load() != int64(mconnRoleFirst) {
			t.Fatal("نقش باید first بماند")
		}
		r.s.Close()
	}
}

// انتخاب نخست: لینک نشان‌دار کنار می‌رود؛ اگر همه نشان دارند انتخاب سر جایش می‌ماند.
func TestL655FirstPick(t *testing.T) {
	a, b := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
	l576Hear(t, a.mtr)
	l576Hear(t, b.mtr)
	lm, add := l576Pool(a, b)
	add()
	e := &mconnEdge{ctx: context.Background(), lm: lm}
	a.mtr.l655Tx.Store(true)
	if l, _ := e.l655FirstPick(a, func() {}); l != Link(b) {
		t.Fatal("روی لینک یخ‌زده ماند")
	}
	b.mtr.l655Tx.Store(true)
	if l, _ := e.l655FirstPick(a, func() {}); l != Link(a) {
		t.Fatal("بی لینک بهتر نباید عوض شود")
	}
}
