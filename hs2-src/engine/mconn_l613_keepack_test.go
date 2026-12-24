package engine

import (
	"net"
	"testing"
	"time"
)

func l613Key(t *testing.T, on bool) {
	t.Helper()
	o := l613KeepAck.Load()
	t.Cleanup(func() { l613KeepAck.Store(o); l613RdHook.Store(nil); l491SilentHook.Store(nil) })
	l613KeepAck.Store(on)
}

// خط زمانی اجرای D2 در lab3 (crowd 1، سوی خارج): srtt ‏۶۱۴ ms، پاسخ ۱٫۹۶ ثانیه پیش نوشته شد،
// لینک واپسین بار ۱٫۷۹ ثانیه پیش خواند، بایت بی‌پاسخ هست و RTO هنوز نخورده. سپس زیراتصال
// تازه می‌پیوندد: پاسخ باید یک بار روی آن برود. کلید خاموش: جارو آن را دور انداخته است.
func TestL613StrandedReplyOnJoin(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		l599Key(t, true)
		l613Key(t, on)
		m.l480Old = nil
		m.primary.Store(a)
		l596Send(t, m)
		now := time.Now()
		for _, s := range []*msub{a, b} {
			s.sent, s.q, s.qBytes = []sentRec{{c: s.q[0], t: now.Add(-1965 * time.Millisecond), sub: true}}, nil, 0
			s.lastRecv.Store(monoNano(now.Add(-1789 * time.Millisecond)))
		}
		m.keptBytes = 200
		rd := func(*msub) (time.Duration, bool) { return 1789 * time.Millisecond, true }
		l613RdHook.Store(&rd)
		sil := func(x *msub, age time.Duration) bool { d, _ := rd(x); return d > age } // l491 همان لینک را می‌بیند
		l491SilentHook.Store(&sil)
		la := func(*msub) (linkAck, bool) { return linkAck{srtt: 614 * time.Millisecond, unacked: 17}, true }
		m.mu.Lock()
		m.subAgeTrimLookLocked(now, true, la)
		m.mu.Unlock()
		if want := map[bool]int{false: 0, true: 1}[on]; len(a.sent) != want || len(b.sent) != want {
			t.Fatalf("on=%v: kept %d and %d chunks, want %d", on, len(a.sent), len(b.sent), want)
		}
		nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
		nw.dcMtr.lastRd.Store(ctrlNow())
		dark[a], dark[b] = true, true
		m.mu.Lock()
		m.subs = append(m.subs, nw)
		m.l599JoinLocked(nw, ctrlNow())
		m.mu.Unlock()
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if _, _, n := l477Offs(nw); on && n != 100 || !on && n != 0 {
			t.Fatalf("on=%v: %d bytes on the fresh sub", on, n)
		}
	}
}

// هرس لینک سالم فرقی نمی‌کند: لینک همین حالا خوانده، پس تکهٔ کهنه‌تر از سن می‌رود
// با آن‌که هسته بایت بی‌پاسخ دارد؛ لینک بی بایت بی‌پاسخ هم همین‌طور، هر قدر ساکت.
func TestL613HealthyTrim(t *testing.T) {
	for _, c := range []struct {
		rd, age time.Duration
		unacked uint32
		keep    bool
	}{
		{5 * time.Millisecond, 600 * time.Millisecond, 7, false},
		{5 * time.Millisecond, 400 * time.Millisecond, 7, true}, // کف l613Min: یک نگاه دیرتر
		{280 * time.Millisecond, 900 * time.Millisecond, 7, false},
		{5 * time.Second, 5 * time.Second, 0, false},
		{250 * time.Millisecond, 700 * time.Millisecond, 7, true},
	} {
		m, a, _, _ := l596WatchConn(t, true)
		l613Key(t, true)
		l596Send(t, m)
		now := time.Now()
		a.q, a.qBytes = nil, 0
		a.sent = []sentRec{{c: cs223Chunk(m.sendOff-100, 100), t: now.Add(-c.age), sub: true}}
		m.keptBytes = 100
		rd := func(*msub) (time.Duration, bool) { return c.rd, true }
		l613RdHook.Store(&rd)
		sil := func(x *msub, age time.Duration) bool { d, _ := rd(x); return d > age } // l491 همان لینک را می‌بیند
		l491SilentHook.Store(&sil)
		m.mu.Lock()
		m.subAgeTrimLookLocked(now, true, func(*msub) (linkAck, bool) { return linkAck{srtt: 84 * time.Millisecond, unacked: c.unacked}, true })
		m.mu.Unlock()
		if (len(a.sent) == 1) != c.keep {
			t.Fatalf("%+v: kept %d", c, len(a.sent))
		}
	}
}

// l613StuckConn: Write می‌ایستد تا رها شود.
type l613StuckConn struct {
	net.Conn
	in, out chan struct{}
}

func (c *l613StuckConn) Write(p []byte) (int, error) { c.in <- struct{}{}; <-c.out; return len(p), nil }

// نوشتنی که در لینک مرده گیر کرده لینک را خاموش نشان می‌دهد؛ کلید خاموش: بیکار.
// پس از پایان نوشتن و خواندن تازه لینک دوباره سالم است.
func TestL613BlockedWritePending(t *testing.T) {
	o, r := l613WrPend.Load(), rescueOn.Load()
	defer func() { l613WrPend.Store(o); rescueOn.Store(r) }()
	rescueOn.Store(true)
	for _, on := range []bool{false, true} {
		l613WrPend.Store(on)
		sc := &l613StuckConn{in: make(chan struct{}), out: make(chan struct{})}
		mtr := &linkMeter{}
		c := &meteredConn{Conn: sc, m: mtr}
		now := ctrlNow()
		mtr.lastWr.Store(now - int64(20*time.Millisecond))
		mtr.lastRd.Store(now - int64(10*time.Millisecond))
		done := make(chan struct{})
		go func() { c.Write([]byte("x")); close(done) }()
		<-sc.in
		s := &msub{dcMtr: mtr}
		at := ctrlNow() + int64(5*time.Second)
		if got := cs226Silent(s, at); got != on {
			t.Fatalf("on=%v: silent %v", on, got)
		}
		if l596Silent(s, at) != on || l478Silent(s, at) != on || cs228Pending(s, at) != on || linkFresh(mtr, at) == on {
			t.Fatalf("on=%v: a judge disagrees", on)
		}
		if cs226Silent(s, ctrlNow()+int64(100*time.Millisecond)) {
			t.Fatal("a short write is not a silence")
		}
		close(sc.out)
		<-done
		mtr.lastRd.Store(ctrlNow() + 1)
		if mtr.wrStart.Load() != 0 || cs226Silent(s, at) {
			t.Fatalf("on=%v: still silent after the write ended and a read came", on)
		}
	}
}

// سه زیراتصال، دو تا روی لینک مرده: پیامی که سهمش همان دو شد به سومی می‌رود، یک بار.
// پیام تنک؛ جریان پیوسته در فهرست نمی‌رود. کلید خاموش: هرگز.
func TestL613ThirdSub(t *testing.T) {
	o := l613Third.Load()
	defer l613Third.Store(o)
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		l613Third.Store(on)
		m.l480Old = nil
		nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
		nw.dcMtr.lastRd.Store(ctrlNow())
		m.subs = append(m.subs, nw)
		m.callOn = true
		dark[a], dark[b] = true, true
		off := m.sendOff
		c := cs223Chunk(off, 100)
		m.sendOff += 100
		nw.missEnd = m.sendOff
		for _, s := range []*msub{a, b} {
			s.sent, s.q, s.qBytes = []sentRec{{c: c, t: time.Now()}}, nil, 0
		}
		m.mu.Lock()
		now := time.Now()
		m.l613At = now.Add(-50 * time.Millisecond)
		m.l613ThirdLocked(off, 3, now)
		fast := m.l596Reg
		m.l613At = now.Add(-time.Second)
		m.l613ThirdLocked(off, 3, now)
		m.mu.Unlock()
		if fast || m.l596Reg != on {
			t.Fatalf("on=%v: a stream watched %v, a sparse message %v", on, fast, m.l596Reg)
		}
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if lo, hi, n := l477Offs(nw); on && (n != 100 || lo != off || hi != off+100) || !on && n != 0 {
			t.Fatalf("on=%v: %d bytes [%d,%d) on the live sub", on, n, lo, hi)
		}
	}
}
