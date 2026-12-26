package engine

import (
	"context"
	"testing"
	"time"
)

func setL668(t *testing.T) {
	setL666(t, true) // l663 و l666 روشن، l668 خاموش؛ پاک‌سازی وضع پیشین را برمی‌گرداند
	l668On.Store(true)
	u, a := l668Until.Swap(0), l668Since.Swap(0)
	t.Cleanup(func() { l668Until.Store(u); l668Since.Store(a) })
}

// l668Marks: لینکی که sil پیش واپسین بار خواند و از آن پس نوشته‌اش بی‌پاسخ است (sil صفر: سالم).
func l668Marks(l *mcLink, now int64, sil time.Duration) {
	if sil == 0 {
		l.mtr.lastRd.Store(now)
		l.mtr.lastWr.Store(now - 1)
		l.mtr.pendSince.Store(0)
		return
	}
	l.mtr.lastRd.Store(now - int64(sil) - 1)
	l.mtr.lastWr.Store(now)
	l.mtr.pendSince.Store(now - int64(sil))
}

// نشانهٔ قطع: دست‌کم سه لینک و یک بیستم آن‌ها؛ سکوت کوتاه یا لینک مرده نشانه نیست؛ پس از l668Hold می‌رود.
func TestL668Cut(t *testing.T) {
	setL668(t)
	var ls []*mcLink
	for i := 0; i < 100; i++ {
		ls = append(ls, newMCLink(capMConn))
	}
	lm := mcManager(ls...)
	st := tcpStat{unacked: 1, backoff: 1}
	read := func(Link) (tcpStat, bool) { return st, true }
	now := ctrlNow()
	pass := func(dark int, sil time.Duration) bool {
		l668Until.Store(0)
		for i, l := range ls {
			if i < dark {
				l668Marks(l, now, sil)
			} else {
				l668Marks(l, now, 0)
			}
		}
		lm.l668Pass(now, read)
		return l668Cut()
	}
	if pass(0, 0) || pass(4, time.Second) {
		t.Fatal("a sign below the bound")
	}
	if pass(50, l668Sil-time.Millisecond) {
		t.Fatal("a sign for a short silence")
	}
	for _, st = range []tcpStat{{}, {unacked: 1}, {backoff: 1}} {
		if pass(100, time.Second) {
			t.Fatalf("idle links with nothing in retransmit are a sign: %+v", st)
		}
	}
	st = tcpStat{unacked: 1, backoff: 1}
	c0 := l668Stat.cuts.Load()
	if !pass(5, l668Sil) || l668Stat.cuts.Load() != c0+1 {
		t.Fatal("no sign at the bound")
	}
	lm.l668Pass(now, read) // همان قطع
	if l668Stat.cuts.Load() != c0+1 {
		t.Fatal("one cut counted twice")
	}
	l668Until.Store(ctrlNow() - 1)
	if l668Cut() {
		t.Fatal("the sign does not end")
	}
	for i := 0; i < 10; i++ {
		l668Marks(ls[i], now, time.Second)
		ls[i].dead.Store(true)
	}
	l668Until.Store(0)
	lm.l668Pass(now, read)
	if l668Cut() {
		t.Fatal("dead links are a sign")
	}
	small := mcManager(ls[20], ls[21])
	l668Marks(ls[20], now, time.Second)
	l668Marks(ls[21], now, time.Second)
	small.l668Pass(now, read)
	if l668Cut() {
		t.Fatal("two links are a sign")
	}
}

// ارتقای عادی در شبکهٔ سالم هرگز نگه داشته نمی‌شود، هر چند صف پر باشد؛ با نشانهٔ قطع مانند l663.
func TestL668HoldOnlyInCut(t *testing.T) {
	setL668(t)
	l663Dark(false)
	n0 := l663Norm.Load()
	defer l663Norm.Store(n0)
	m, s, _ := l663Conn()
	l663Norm.Store(1 << 20)
	hold := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.l663HoldLocked(s, time.Now())
	}
	h0 := l663Stat.held.Load()
	if hold() || l663Stat.held.Load() != h0 || m.l663N != 0 {
		t.Fatal("held with no sign of a cut")
	}
	l668Until.Store(ctrlNow() + int64(time.Minute))
	if !hold() || l663Stat.held.Load() != h0+1 {
		t.Fatal("not held in a cut")
	}
	l668Until.Store(0)
	l668On.Store(false)
	if !hold() {
		t.Fatal("HS2_L668_SIGN=0 is not l666")
	}
}

// نجات زود: بی نشانهٔ قطع هرگز، هر چند لینک‌های خود اتصال ساکت باشند؛ با آن همیشه.
func TestL668MarkOnlyCut(t *testing.T) {
	setL668(t)
	m := &mConn{iran: true, h3: true, subs: []*msub{{}, {}}}
	old := l502SickHook.Load()
	h := func(*msub, int64) (bool, bool) { return true, true }
	l502SickHook.Store(&h)
	t.Cleanup(func() { l502SickHook.Store(old) })
	mark := func() bool { return hasL666(m.l666MarkAvoid(nil)) }
	if mark() {
		t.Fatal("marked with no sign of a cut")
	}
	l668Until.Store(ctrlNow() + int64(time.Minute))
	if !mark() {
		t.Fatal("no mark in a cut")
	}
	l668Until.Store(0)
	l668On.Store(false)
	if !mark() {
		t.Fatal("HS2_L668_SIGN=0 is not l666")
	}
}

// l668CutNow: قطعی که یک نگاه l668Pass می‌بیند.
func l668CutNow() {
	var ls []*mcLink
	now := ctrlNow()
	for i := 0; i < l668Min; i++ {
		l := newMCLink(capMConn)
		l668Marks(l, now, time.Second)
		ls = append(ls, l)
	}
	mcManager(ls...).l668Pass(now, func(Link) (tcpStat, bool) { return tcpStat{unacked: 1, backoff: 1}, true })
}

// l672: در شبکهٔ سالم نجات و عادی هر دو در همان صف بی کلید می‌مانند و هیچ شمارنده‌ای تکان نمی‌خورد، هر چند لینک‌های
// اتصال ساکت باشند؛ با آمدن نشانه همان منتظران بی ورود دوباره نجات را از نوبت جدا و عادی را با رها کردن صف می‌برند.
func TestL672QueueOnlyInCut(t *testing.T) {
	setL668(t)
	l663Dark(true)
	full := *b457PickCap.Load()
	full <- struct{}{}
	type cnt struct{ lane, held, yield, peak, norm int64 }
	get := func() cnt {
		s := &l663Stat
		return cnt{s.lane.Load(), s.held.Load(), s.yield.Load(), s.peak.Load(), l663Norm.Load()}
	}
	c0, w0 := get(), b457PickStat.waited.Load()
	rm, _, re := l663Conn()
	defer rm.l663Rescue()()
	resc := l663Take(context.Background(), re)
	l674Keys(t)
	nm := l674Conn(func(bool) {})
	nm.mu.Lock()
	nm.lightOpening = true
	nm.mu.Unlock()
	norm := make(chan struct{})
	go func() { nm.openLight(nil); close(norm) }()
	l663Until(t, "not queued", func() bool { return b457PickStat.waited.Load() >= w0+2 })
	time.Sleep(50 * time.Millisecond)
	tick := func() time.Duration {
		nm.mu.Lock()
		defer nm.mu.Unlock()
		return max(nm.l663TickLocked(nm.subs), nm.b449DarkOpenInnerLocked(nm.subs, time.Now())-b449DarkFast)
	}
	if tick() != 0 || len(resc) != 0 || len(norm) != 0 || get() != c0 {
		t.Fatalf("l663 at work with no sign of a cut: %+v %+v", c0, get())
	}
	l668CutNow()
	if g := l663WaitGot(t, resc, "the sign did not open the lane to a queued rescue"); g.dead {
		t.Fatal("rescue refused")
	} else {
		g.rel()
	}
	l663Until(t, "a queued upgrade did not see the sign", func() bool { return l663Norm.Load() == c0.norm+1 })
	l663Until(t, "no yield", func() bool { tick(); return l663Stat.yield.Load() == c0.yield+1 })
	select {
	case <-norm:
	case <-time.After(5 * time.Second):
		t.Fatal("the dark upgrade stayed queued")
	}
	l663Until(t, "the rescue did not start", func() bool { return l663Stat.lane.Load() == c0.lane+2 && len(l663Lane) == 0 })
	if l663Norm.Load() != c0.norm || len(full) != 1 || len(l663Lane) != 0 {
		t.Fatalf("leak: %+v", get())
	}
	l668Until.Store(ctrlNow() - 1) // پایان نشانه: اتصال بعدی باز در صف بی کلید
	c1 := get()
	ctx, cancel := context.WithCancel(context.Background())
	resc = l663Take(ctx, re)
	time.Sleep(50 * time.Millisecond)
	if len(resc) != 0 || get() != c1 {
		t.Fatal("the lane is open after the sign ended")
	}
	cancel()
	l663WaitGot(t, resc, "ctx end did not free the waiter")
}

// سیل منتظران با نشانه‌های پی‌درپی: هیچ نجاتی نشانه را گم نمی‌کند و هیچ نوبتی نشت نمی‌کند (-race).
func TestL672OnsetRace(t *testing.T) {
	setL668(t)
	l663Dark(false)
	full := *b457PickCap.Load()
	full <- struct{}{}
	n0 := l663Norm.Load()
	for round := 0; round < 20; round++ {
		l668Until.Store(0)
		var cs []chan l663Got
		for i := 0; i < 50; i++ {
			m, _, e := l663Conn()
			m.l663Rescue()
			c := make(chan l663Got, 1)
			go func() { // نوبت همان دم رها می‌شود: دو نوبت برای پنجاه منتظر است
				r, d := b457PickAcquireDG(context.Background(), false, e)
				r()
				c <- l663Got{r, d}
			}()
			cs = append(cs, c)
		}
		l668CutNow()
		for _, c := range cs {
			l663WaitGot(t, c, "a rescue missed the sign")
		}
	}
	if l663Norm.Load() != n0 || len(l663Lane) != 0 || len(full) != 1 {
		t.Fatal("leak")
	}
}
