package engine

import (
	"io"
	"testing"
	"time"
)

func p31Keys(t *testing.T) {
	t.Helper()
	oc, oa, os := p31LiveCap.Load(), p31AckDead.Load(), b449DarkSilent
	t.Cleanup(func() {
		p31LiveCap.Store(oc)
		p31AckDead.Store(oa)
		b449DarkSilent = os
		p31DeadHook.Store(nil)
		p31TgtHook.Store(nil)
	})
}

// LIVECAP: پنج زیراتصال مرده جلوی نجات را نمی‌گیرند؛ یک لینک زنده می‌گیرد؛ سقف اتصال، سقف سکوت و فاصله برقرارند.
func TestP31LiveCap(t *testing.T) {
	p31Keys(t)
	setLite(t, true)
	r, w := io.Pipe()
	first := true
	m, err := newMConnIran(6400, func(mPlane, []any) (mSub, any, error) {
		if !first {
			return nil, nil, errMConnNoLink
		}
		first = false
		return l606Hole{r, w}, 1, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, m)
	base := time.Now()
	subs := func(n int) (l []*msub) {
		for i := range n {
			s := &msub{m: m, idx: i, key: 100 + i}
			s.lastRecv.Store(monoNano(base.Add(-2 * time.Second)))
			l = append(l, s)
		}
		return
	}
	var alive *msub
	b449DarkSilent = func(s *msub) bool { return s != alive }
	look := func(live []*msub, now time.Time, fresh bool) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.lightOpening, m.stOpening, m.lightRetryAt = false, false, time.Time{}
		if fresh {
			m.b449DarkRx, m.p31State, m.l478N = 0, p31State{}, 0
		}
		m.b449DarkOpenInnerLocked(live, now)
		o := m.lightOpening
		m.lightOpening = false
		return o
	}
	five := subs(5)
	p31LiveCap.Store(false)
	if look(five, base, true) {
		t.Fatal("کلید خاموش: با ۵ زیراتصال باز شد")
	}
	p31LiveCap.Store(true)
	alive = five[3]
	if look(five, base, true) {
		t.Fatal("با یک لینک زنده باز شد")
	}
	alive = nil
	if !look(five, base, true) {
		t.Fatal("۵ زیراتصال مرده: باز نشد")
	}
	if look(five, base.Add(p31OpenGap/2), false) {
		t.Fatal("فاصلهٔ باز کردن نگه داشته نشد")
	}
	n := 1
	for i := 1; i <= 6; i++ {
		if look(five, base.Add(time.Duration(i)*p31OpenGap), false) {
			n++
		}
	}
	if n != p31MaxOpens {
		t.Fatalf("در یک سکوت %d باز شد، سقف %d", n, p31MaxOpens)
	}
	if look(subs(p31MaxLive), base, true) {
		t.Fatal("از سقف کل زیراتصال گذشت")
	}
	if !look(subs(p31MaxLive-1), base, true) {
		t.Fatal("زیر سقف کل باز نشد")
	}
	// تا ۳ زیراتصال راه کهنه است
	c0 := p31Stat.opens.Load()
	if !look(subs(2), base, true) || p31Stat.opens.Load() != c0 {
		t.Fatal("راه کهنه با ۲ زیراتصال دست خورد")
	}
}

// ACKDEAD: نویسندهٔ نواری با زیراتصال اصلی مرده و زیراتصال دیگر زنده ولی سرد؛ بی کلید می‌ایستد، با کلید هر بایت یک بار و به ترتیب می‌رسد.
func TestP31AckDeadStripeWriter(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			p31Keys(t)
			p31AckDead.Store(on)
			setB449(t, true)
			setB449Keep(t)
			setCloseHS(t, true)
			_, iran, exit := newLitePair(t)
			hello := randBytes(300, 91)
			both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
			mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			exit.mu.Lock()
			p := exit.primary.Load()
			var b *msub
			for _, s := range exit.subs {
				if s != p {
					b = s
				}
			}
			exit.dupOff, exit.dupStart, exit.dupBytes = true, time.Now(), 1<<20
			exit.stN, b.stripe = 1, true
			b.lastPush = time.Time{}
			b.lastRecv.Store(monoNano(time.Now().Add(-time.Hour)))
			exit.mu.Unlock()
			release := p.rw.(*tSub).hold()
			t.Cleanup(release)
			t0 := time.Now()
			dead := func(s *msub) time.Duration {
				if d := time.Since(t0); s == p && d >= 600*time.Millisecond {
					return d
				}
				return 0
			}
			p31DeadHook.Store(&dead)
			tgt := func(x *msub) bool { return x == b }
			p31TgtHook.Store(&tgt)
			m0 := p31Stat.moves.Load()
			data, trailer := randBytes(3<<20, 92), randBytes(5000, 93)
			go func() {
				if xfer(exit, data, 32<<10, 0) == nil {
					xfer(exit, trailer, 5000, 0)
				}
			}()
			err := b449Read(iran, data, trailer, 6*time.Second)
			if moved := p31Stat.moves.Load() - m0; on && (err != nil || moved != 1) {
				t.Fatalf("err=%v moves=%d", err, moved)
			} else if !on && (err == nil || moved != 0) {
				t.Fatalf("بی کلید: err=%v moves=%d؛ آزمون ایست را نمی‌سازد", err, moved)
			}
			release()
		})
	}
}

// ACKDEAD: بی نشان مرگ یا بی هدف زنده هیچ زیراتصالی پایان نمی‌یابد؛ بی صف خلع سلاح می‌شود؛ تماس و اتصال بی تکهٔ نگه‌داشته کنار می‌مانند.
func TestP31AckDeadGuards(t *testing.T) {
	p31Keys(t)
	l477Setup(t)
	p31AckDead.Store(true)
	age, live := time.Duration(0), true
	m, a, b := l477Conn(false)
	dead := func(s *msub) time.Duration {
		if s == a {
			return age
		}
		return 0
	}
	p31DeadHook.Store(&dead)
	tgt := func(*msub) bool { return live }
	p31TgtHook.Store(&tgt)
	m.stN = 1
	m.kick = make(chan struct{}, 1)
	a.push(cs223Chunk(30000, 1000))
	arm := func() (time.Duration, *msub, *msub) {
		m.p31Arm = false
		m.p31ArmLocked()
		return m.p31TickLocked(time.Now())
	}
	if d, x, _ := arm(); d == 0 || x != nil {
		t.Fatal("لینک بی نشان: ", d, x)
	}
	age, live = 2*time.Second, false
	n0 := p31Stat.noTgt.Load()
	if d, x, _ := arm(); d == 0 || x != nil || p31Stat.noTgt.Load() != n0+1 {
		t.Fatal("بی هدف پایان یافت")
	}
	live, m.stN = true, 0
	oldKeep := mconnSubResend.Load()
	mconnSubResend.Store(false)
	if _, x, _ := arm(); x != nil {
		t.Fatal("اتصال بی تکهٔ نگه‌داشته پایان یافت")
	}
	mconnSubResend.Store(oldKeep)
	m.stN = 1
	if _, x, alt := arm(); x != a || alt != b || m.prefPrimary != b || !a.b449Kill {
		t.Fatal("لینک مرده با هدف زنده رها نشد")
	}
	if m.resendTargetLocked() != b || m.p31Tgt != nil {
		t.Fatal("هدف بازفرست")
	}
	if _, x, _ := m.p31TickLocked(time.Now()); x != nil {
		t.Fatal("یک زیراتصال دو بار")
	}
	for _, c := range a.q {
		c.unref()
	}
	a.q, a.qBytes = nil, 0
	if d, _, _ := m.p31TickLocked(time.Now()); d != 0 || m.p31Arm {
		t.Fatal("بی صف خلع سلاح نشد")
	}
}

// سن مرگ به RTO بسته نیست: کف ۱٫۵ ثانیه و ۴ برابر srtt.
func TestP31Age(t *testing.T) {
	s := int64(time.Second)
	for _, c := range []struct {
		at, now int64
		rtt     time.Duration
		want    bool
	}{
		{0, 100 * s, 0, false},
		{10 * s, 11 * s, 80 * time.Millisecond, false},
		{10 * s, 12 * s, 80 * time.Millisecond, true},
		{10 * s, 12 * s, 600 * time.Millisecond, false},
		{10 * s, 13 * s, 600 * time.Millisecond, true},
	} {
		if got := p31Age(c.at, c.now, c.rtt) > 0; got != c.want {
			t.Fatalf("%+v: %v", c, got)
		}
	}
}
