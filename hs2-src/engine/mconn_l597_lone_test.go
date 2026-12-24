package engine

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

func l597Keys(t *testing.T, dead, lone bool) {
	t.Helper()
	od, ol, oh, o7 := l597Dead.Load(), l597Lone.Load(), l597Hold, l587On.Load()
	l597Dead.Store(dead)
	l597Lone.Store(lone)
	l587On.Store(false)
	o1, o2, o3 := stripeResend.Load(), mconnSubResend.Load(), keepStallOn.Load() // پیش‌فرض تولید
	stripeResend.Store(true)
	mconnSubResend.Store(true)
	keepStallOn.Store(true)
	t.Cleanup(func() {
		stripeResend.Store(o1)
		mconnSubResend.Store(o2)
		keepStallOn.Store(o3)
		for end := time.Now().Add(time.Second); l597Holds.Load() != 0 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond) // l597RawExit پس از پایان اتصال
		}
		l597Dead.Store(od)
		l597Lone.Store(ol)
		l587On.Store(o7)
		l597Hold = oh
		l596SilentHook.Store(nil)
		l597AltHook.Store(nil)
		l573SilHook.Store(nil)
		if n := l597Holds.Load(); n != 0 {
			t.Errorf("شمار انتظارهای خارج %d ماند", n)
			l597Holds.Store(0)
		}
	})
}

// l597Strip: مانند اتصالی که زیراتصال نخستش records (hedge) بود: نه rscCap، نه حلقه.
func l597Strip(ms ...*mConn) {
	for _, m := range ms {
		m.mu.Lock()
		m.rscCap = false
		m.rkMu.Lock()
		m.rrReleaseLocked()
		m.rk.on, m.rkInit, m.rkEnd = false, false, 0
		m.rkMu.Unlock()
		if _, ok := rrConns.LoadAndDelete(m); ok {
			rrStat.conns.Add(-1)
		}
		m.mu.Unlock()
	}
}

func l597Seq(fs ...func() error) func() error {
	return func() error {
		for _, f := range fs {
			if err := f(); err != nil {
				return err
			}
		}
		return nil
	}
}

// l597Go: req و resp که در راه بودند و سپس بایت‌های تازه، هر کدام یک بار و به ترتیب.
func l597Go(t *testing.T, iran, exit *mConn, req, resp []byte) {
	t.Helper()
	a, b := randBytes(20000, 973), randBytes(30000, 974)
	both(t,
		l597Seq(func() error { return readN(exit, req) }, func() error { return readN(exit, a) }),
		l597Seq(func() error { return readN(iran, resp) }, func() error { return readN(iran, b) }),
		func() error { return xfer(iran, a, 2000, 0) },
		func() error { return xfer(exit, b, 2000, 0) },
	)
	if rstEnded(iran) || rstEnded(exit) {
		t.Fatalf("پایان یافت: ایران %v خارج %v", iran.err, exit.err)
	}
	noExtra(t, iran, exit)
	closeAndWait(t, iran, exit)
}

// مرگ همهٔ زیراتصال‌های اتصالی بی‌حلقه: خاموش پایان، روشن ادامه (بیکار و با بایت در راه).
func TestL597RecordsLinkDead(t *testing.T) {
	for _, c := range []struct {
		name       string
		on         bool
		req, resp  int
		oldExit    bool // خارج بی کلید ولی بی مرگ لینک خودش
		wantSurviv bool
	}{
		{name: "off idle"},
		{name: "on idle", on: true, wantSurviv: true},
		{name: "on in flight", on: true, req: 20000, resp: 30000, wantSurviv: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rstBigRing(t)
			setRst(t, true, true)
			l597Keys(t, c.on, false)
			n, iran, exit := newRstPair(t)
			l597Strip(iran, exit)
			req, resp := randBytes(c.req, 971), randBytes(c.resp, 972)
			rstKillAll(t, n, iran, exit, req, resp)
			if !c.wantSurviv {
				mWaitFor(t, "پایان", 2*time.Second, func() bool { return rstEnded(iran) && rstEnded(exit) })
				return
			}
			l597Go(t, iran, exit, req, resp)
		})
	}
}

// لینک تنها در خارج مرده و ایران بی‌خبر است: مهلت rr156 می‌گذرد؛ زیراتصال ساده‌ای که
// سپس می‌رسد اتصال را ادامه می‌دهد و بایت‌های در راه هر دو سو می‌رسند.
func TestL597ExitDiesFirst(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			rstBigRing(t)
			setRst(t, true, true)
			rstShortGrace(t, 300*time.Millisecond)
			l597Hold = 25 * time.Second // rstShortGrace آن را هم کوتاه می‌کند
			l597Keys(t, on, false)
			n, iran, exit := newRstPair(t)
			l597Strip(iran, exit)
			n.mu.Lock()
			for _, l := range n.links {
				l.iran.drop.Store(true)
				l.exit.drop.Store(true)
			}
			n.mu.Unlock()
			req, resp := randBytes(5000, 975), randBytes(6000, 976)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if _, err := exit.Write(resp); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Millisecond)
			exit.mu.Lock()
			ss := append([]*msub(nil), exit.subs...)
			exit.mu.Unlock()
			for _, s := range ss {
				exit.subGone(s, errors.New("read: connection timed out"))
			}
			time.Sleep(600 * time.Millisecond)
			if rstEnded(exit) == on {
				t.Fatalf("کلید %v، خارج پایان یافته: %v (%v) | %s", on, rstEnded(exit), exit.err, l597State1(exit))
			}
			if !on {
				return
			}
			asked := l597Stat.joinAsk.Load()
			iran.openLight(nil)
			if l597Stat.joinAsk.Load() == asked {
				t.Fatal("خارج نپرسید")
			}
			time.Sleep(50 * time.Millisecond)
			for _, l := range n.links[:2] { // سرانجام لینک‌ها در ایران هم می‌میرند
				l.iran.Close()
			}
			l597Go(t, iran, exit, req, resp)
		})
	}
}

// هیچ پیوستنی نمی‌آید: انتظار خارج کران دارد و شمارنده برمی‌گردد.
func TestL597HoldEnds(t *testing.T) {
	setRst(t, true, true)
	rstShortGrace(t, 200*time.Millisecond)
	l597Keys(t, true, false)
	l597Hold = 500 * time.Millisecond
	n, iran, exit := newRstPair(t)
	l597Strip(iran, exit)
	n.fail.Store(true)
	rstKillAll(t, n, iran, exit, nil, nil)
	mWaitFor(t, "پایان هر دو سو", 4*time.Second, func() bool { return rstEnded(iran) && rstEnded(exit) })
}

// لینک اتصال raw که پیش‌تر داده گرفته می‌میرد.
func TestL597RawLinkDead(t *testing.T) {
	for _, c := range []struct {
		name          string
		on, exitFirst bool
		req, resp     int
	}{
		{name: "off"},
		{name: "on idle", on: true},
		{name: "on in flight", on: true, req: 3000, resp: 4000},
		{name: "on exit first", on: true, exitFirst: true, req: 3000, resp: 4000},
	} {
		t.Run(c.name, func(t *testing.T) {
			l597Keys(t, c.on, false)
			n, iran, exit := newRescuePair(t)
			a, b := randBytes(300, 1), randBytes(500, 2)
			both(t,
				func() error { return xfer(iran, a, 1000, 0) },
				func() error { return readN(exit, a) },
				func() error { return xfer(exit, b, 1000, 0) },
				func() error { return readN(iran, b) },
			)
			req, resp := randBytes(c.req, 977), randBytes(c.resp, 978)
			done := make(chan error, 2)
			go func() { done <- readN(exit, req) }()
			go func() { done <- readN(iran, resp) }()
			if !c.on { // خوانندهٔ منتظر، تا مرگ دیده شود
				go exit.Read(make([]byte, 1))
				go iran.Read(make([]byte, 1))
			}
			l := n.link(0)
			l.iran.drop.Store(true)
			l.exit.drop.Store(true)
			l.iran.cut.Store(true) // مرگ لینک، نه FIN: آزمون پیشین اینجا زیر race سرخ می‌شد
			l.exit.cut.Store(true)
			if c.req > 0 {
				if _, err := iran.Write(req); err != nil {
					t.Fatal(err)
				}
				if _, err := exit.Write(resp); err != nil {
					t.Fatal(err)
				}
			}
			l.exit.Close()
			l.iran.Close()
			if !c.on {
				mWaitFor(t, "پایان", 2*time.Second, func() bool { return rstEnded(iran) || rstEnded(exit) })
				return
			}
			if c.req == 0 {
				<-done
				<-done
			}
			x, y := randBytes(20000, 979), randBytes(9000, 980)
			rd := []func() error{func() error { return readN(exit, x) }, func() error { return readN(iran, y) }}
			if c.req > 0 {
				rd = []func() error{
					l597Seq(func() error { return <-done }, func() error { return <-done }, rd[0]),
					func() error { time.Sleep(700 * time.Millisecond); return readN(iran, y) },
				}
			}
			both(t, rd[0], rd[1],
				func() error { return xfer(iran, x, 2000, 0) },
				func() error { return xfer(exit, y, 2000, 0) },
			)
			noExtra(t, iran, exit)
			closeAndWait(t, iran, exit)
		})
	}
}

// پیام روی تنها زیراتصال و لینک تاریک: خاموش نمی‌رسد، روشن زیر یک ثانیه و یک بار؛
// لینکی که خوانده می‌شود یا نبودن نشانی شنیده‌شدهٔ دیگر چیزی باز نمی‌کند.
func TestL597LoneDarkRaw(t *testing.T) {
	for _, c := range []struct {
		name             string
		on, silent, alt  bool
		opens, delivered bool
	}{
		{name: "off", silent: true, alt: true},
		{name: "on", on: true, silent: true, alt: true, opens: true, delivered: true},
		{name: "on no alt", on: true, silent: true},
		{name: "on live", on: true, alt: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			l597Keys(t, false, c.on)
			n, iran, exit := newRescuePair(t)
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			sil := func(s *msub) bool { return c.silent && s == iran.raw1 }
			alt := func(*msub) bool { return c.alt }
			no := func(*msub) bool { return false }
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&alt)
			l573SilHook.Store(&no) // تنها نگاه پس از پیام، نه rawTick
			iran.l597At.Store(0)
			l0 := n.link(0)
			l0.iran.drop.Store(true)
			l0.exit.drop.Store(true)
			req := randBytes(100, 981)
			got := make(chan error, 1)
			go func() { got <- readN(exit, req) }()
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-got:
				if err != nil || !c.delivered {
					t.Fatalf("رسید (%v)، انتظار %v", err, c.delivered)
				}
				noExtra(t, iran, exit)
			case <-time.After(900 * time.Millisecond):
				if c.delivered {
					t.Fatal("پیام نرسید")
				}
			}
			if o := n.count(planeLight) > 1; o != c.opens {
				t.Fatalf("باز کردن %v، انتظار %v", o, c.opens)
			}
		})
	}
}

// همان برای اتصال records با یک زیراتصال: زیراتصال دوم و بازفرستی.
func TestL597LoneDarkRecords(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			l597Keys(t, false, on)
			n, iran, exit := newRstPair(t)
			var one *msub
			iran.mu.Lock()
			one = iran.subs[0]
			two := append([]*msub(nil), iran.subs[1:]...)
			iran.lightRetryAt = time.Now().Add(time.Hour) // هیچ راه دیگری چیزی باز نکند
			iran.mu.Unlock()
			for _, s := range two {
				s.rw.Close()
			}
			mWaitFor(t, "یک زیراتصال", 2*time.Second, func() bool { return rstLive(iran) == 1 })
			sil := func(s *msub) bool { return s == one }
			alt := func(*msub) bool { return true }
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&alt)
			iran.mu.Lock()
			iran.lightRetryAt = time.Time{}
			if !on {
				iran.lightRetryAt = time.Now().Add(time.Hour)
			}
			iran.mu.Unlock()
			iran.l597At.Store(0)
			o0 := l597Stat.rec.Load()
			l := n.link(one.key.(int))
			l.iran.drop.Store(true)
			// l596 تماس‌ها را رد می‌کند (callOn): بی آن هم بایت‌ها باید برسند
			old := l596On.Swap(false)
			defer l596On.Store(old)
			msg := randBytes(100, 982)
			if _, err := iran.Write(msg); err != nil {
				t.Fatal(err)
			}
			rd := make(chan []byte, 1)
			go func() {
				b := make([]byte, len(msg))
				n, _ := io.ReadFull(exit, b)
				rd <- b[:n]
			}()
			var in []byte
			select {
			case in = <-rd:
			case <-time.After(1200 * time.Millisecond):
			}
			if got := l597Stat.rec.Load() - o0; (got == 1) != on {
				t.Fatalf("زیراتصال تازه %d، کلید %v", got, on)
			}
			if bytes.Equal(in, msg) != on {
				t.Fatalf("پیام در خارج %d از %d بایت، کلید %v", len(in), len(msg), on)
			}
		})
	}
}

// موج پیوستن: نرخ سخت، صف کران‌دار، و پر بودن صف گفته می‌شود.
func TestL597SlotSpread(t *testing.T) {
	l597Next.Store(0)
	defer l597Next.Store(0)
	per := int(l573PerSec(l597PerSec))
	hist := map[int]int{}
	full := 0
	for i := 0; i < 12*per; i++ {
		d := l597Slot()
		if d < 0 {
			full++
			continue
		}
		if d > l597Spread {
			t.Fatalf("نوبت %v", d)
		}
		hist[int(d/time.Second)]++
	}
	for s, n := range hist {
		if n > per+per/10 {
			t.Fatalf("ثانیهٔ %d: %d پیوستن، سقف %d", s, n, per)
		}
	}
	if full < per || full > 3*per {
		t.Fatalf("رد شده %d از %d", full, 12*per)
	}
}

// خود Write روی لینک تاریک گیر کرده (بافر سوکت پر): بایت‌ها نه در حلقه‌اند نه
// فرستاده؛ پیام باز هم از راه دیگر می‌رسد، یک بار.
func TestL597RawWriteBlocked(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			l597Keys(t, false, on)
			n, iran, exit := newRescuePair(t)
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			sil := func(s *msub) bool { return s == iran.raw1 }
			alt := func(*msub) bool { return true }
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&alt)
			iran.l597At.Store(0)
			iran.ring.last.Store(monoNano(time.Now().Add(-time.Minute))) // بیکار بوده
			l0 := n.link(0)
			req := randBytes(100, 983)
			got := make(chan error, 1)
			go func() { got <- readN(exit, req) }()
			g := make(chan struct{})
			l0.iran.gate.Store(&g)
			defer l0.iran.Close()
			go iran.Write(req)
			// مهلت نوشتن (cutRaw) Write گیرکرده را رها می‌کند (smux er94)؛ بایت‌ها گم شده‌اند
			go func() {
				for i := 0; i < 400 && !iran.rscCut.Load(); i++ {
					time.Sleep(5 * time.Millisecond)
				}
				l0.iran.drop.Store(true)
				if iran.rscCut.Load() {
					close(g)
				}
			}()
			select {
			case err := <-got:
				if err != nil || !on {
					t.Fatalf("رسید (%v)، کلید %v", err, on)
				}
				noExtra(t, iran, exit)
			case <-time.After(1500 * time.Millisecond):
				if on {
					t.Fatal("پیام نرسید")
				}
			}
		})
	}
}

// RESCUE اتصال کهنه هرگز نقش ۴ نیست: خارجی که اتصال را نمی‌شناسد (بازآغازی) آن را
// اتصال تازه می‌گرفت و درخواست بار دوم به مقصد می‌رسید. اتصال نو هنوز نقش ۴ می‌گیرد.
func TestL597OldConnNeverFresh(t *testing.T) {
	for _, old := range []bool{false, true} {
		withL573(t, false, func(*msub) bool { return false })
		l597Keys(t, true, false)
		n, iran := l573Conn(t, 5971)
		if old {
			iran.mu.Lock()
			iran.rawBorn = iran.rawBorn.Add(-l587Age - time.Second)
			iran.mu.Unlock()
		}
		if _, err := iran.Write(randBytes(300, 1)); err != nil {
			t.Fatal(err)
		}
		go iran.Read(make([]byte, 1))
		iran.raw1.rw.(*tSub).Close()
		mWaitFor(t, "RESCUE", 3*time.Second, func() bool { return iran.rscCut.Load() })
		if _, f := n.count(); (f == 0) != old {
			t.Fatalf("کهنه %v: %d بار نقش ۴", old, f)
		}
	}
}
