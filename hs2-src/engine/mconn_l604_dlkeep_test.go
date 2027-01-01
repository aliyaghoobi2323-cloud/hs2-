package engine

import (
	"errors"
	"testing"
	"time"
)

func l604Setup(t *testing.T, on bool) map[*msub][2]bool {
	st := l595Setup(t, true)
	o := l604On.Load()
	l604On.Store(on)
	p := l607On.Load()
	l607On.Store(false) // l607 آهنگ: آزمون‌های خودش روشنش می‌کنند
	t.Cleanup(func() { l604On.Store(o); l607On.Store(p) })
	return st
}

// l604Conn: دانلودی ۶۰۰ کیلوبایتی در خارج؛ a اصلی و نویسنده، b زندهٔ بی نسخه. m.mu
// تا l595Release گرفته می‌ماند.
func l604Conn(st map[*msub][2]bool) (*mConn, *msub, *msub) {
	m := &mConn{lite: true, mode: planeLight}
	m.mu.Lock()
	a, b := &msub{m: m, idx: 0}, &msub{m: m, idx: 1, missEnd: 1 << 40}
	m.subs = []*msub{a, b}
	m.primary.Store(a)
	l604Write(m, a, 600)
	st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
	return m, a, b
}

func l604Write(m *mConn, s *msub, k int) {
	now := time.Now()
	for i := 0; i < k; i++ {
		c := cs223Chunk(m.sendOff, 1000)
		m.sendOff += 1000
		if m.stripeKeepOnLocked(s) {
			m.keepSentLocked(s, now, c)
		}
	}
}

// شکست آزمایشگاه O4/49736: خارج پس از ۲۵۶ کیلوبایت چیزی نگه نمی‌داشت.
func TestL604DarkDownload(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l604Setup(t, on)
		k0 := l595Stat.kept.Load()
		m, a, b := l604Conn(st)
		m.l595VisitLocked(time.Now(), 0)
		lo, hi, n := l477Offs(b)
		if on && (lo != 0 || hi != 600000 || n != 600000 || m.primary.Load() != b) {
			t.Fatalf("on: live sub got [%d,%d) %d B", lo, hi, n)
		}
		if !on && (n != 0 || a.sent[len(a.sent)-1].c.off > 256<<10) {
			t.Fatalf("off: %d B moved", n)
		}
		if on {
			m.l595VisitLocked(time.Now(), 0)
			if _, _, n2 := l477Offs(b); n2 != n {
				t.Fatal("resent twice")
			}
		}
		l595Release(m)
		if k := l595Stat.kept.Load(); k != k0 {
			t.Fatalf("kept gauge leaks %d", k-k0)
		}
	}
}

// شکست O4/49754: بایت‌های پیش از آغاز راه‌راه بی نسخه می‌ماند.
func TestL604StripeStart(t *testing.T) {
	st := l604Setup(t, true)
	m, a, b := l604Conn(st)
	m.stN = 2
	l604Write(m, a, 100)
	m.l595VisitLocked(time.Now(), 0)
	if lo, hi, n := l477Offs(b); lo != 0 || hi != 700000 || n != 700000 {
		t.Fatalf("live sub got [%d,%d) %d B", lo, hi, n)
	}
	l595Release(m)
}

func TestL604KeepBounds(t *testing.T) {
	st := l604Setup(t, true)
	m, a, b := l604Conn(st)
	m.callLikeAt = time.Now()
	m.l595VisitLocked(time.Now(), 0)
	if len(b.q) != 0 {
		t.Fatal("a call moved")
	}
	m.callLikeAt = time.Time{}
	l604Write(m, a, 10000)
	if m.keptBytes > l604ConnMax || a.subGapT.IsZero() {
		t.Fatalf("kept %d, gap %v", m.keptBytes, a.subGapT)
	}
	l595Max.Store(1)
	if m.stripeKeepOnLocked(a) {
		t.Fatal("kept over the process budget")
	}
	l595Release(m)
}

// شکست O3/49624: ایران با همهٔ راه‌راه‌ها تاریک زیراتصال تازه باز نمی‌کرد.
func TestL604OpenAllDark(t *testing.T) {
	st := l604Setup(t, true)
	asked := make(chan struct{}, 16)
	mk := func() (*mConn, []*msub) {
		m := &mConn{lite: true, iran: true, mode: planeLight, stN: 3}
		m.open = func(mPlane, []any) (mSub, any, error) {
			asked <- struct{}{}
			return nil, nil, errors.New("test")
		}
		for i := 0; i < 3; i++ {
			s := &msub{m: m, idx: i}
			m.subs = append(m.subs, s)
			st[s] = [2]bool{true, false}
		}
		return m, m.subs
	}
	got := func() bool {
		select {
		case <-asked:
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}
	tick := func(m *mConn, at time.Time) {
		m.mu.Lock()
		m.l604TickLocked(m.subs, at)
		m.mu.Unlock()
	}
	t0 := time.Now()
	m, _ := mk()
	m.r.next = 1 << 20
	tick(m, t0)
	if got() {
		t.Fatal("opened at the first dark look")
	}
	tick(m, t0.Add(300*time.Millisecond))
	if !got() {
		t.Fatal("no open with every link dark")
	}
	tick(m, t0.Add(400*time.Millisecond))
	if got() {
		t.Fatal("second open within the gap")
	}
	n := 1
	for i := 2; i < 12; i++ {
		tick(m, t0.Add(time.Duration(i)*1100*time.Millisecond))
		if got() {
			n++
		}
	}
	if n != l604Tries {
		t.Fatalf("%d opens in one darkness, want %d", n, l604Tries)
	}
	m, subs := mk() // یک لینک زنده
	m.r.next = 1 << 20
	st[subs[1]] = [2]bool{false, true}
	tick(m, t0)
	tick(m, t0.Add(time.Second))
	if got() {
		t.Fatal("opened beside a live link")
	}
	m, _ = mk() // بیکار
	m.r.next = 5000
	tick(m, t0)
	tick(m, t0.Add(time.Second))
	if got() {
		t.Fatal("opened for an idle conn")
	}
	l604On.Store(false)
	m, _ = mk()
	m.r.next = 1 << 20
	tick(m, t0)
	tick(m, t0.Add(time.Second))
	if got() {
		t.Fatal("opened with the key off")
	}
}

// شکست B27/35688: حلقهٔ خام ۱۲۸ کیلوبایتی بایت‌های در راه را نداشت؛ RESCUE بی‌پوشش بود.
func TestL604RawRescue(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			l597Keys(t, false, true)
			ok, o5 := l604On.Load(), l543On.Load()
			l604On.Store(on)
			o9 := l109On.Swap(false) // آن هم همین بایت‌ها را نگه می‌دارد
			l543On.Store(true)
			om := *darkcallMarksP.Load()
			t.Cleanup(func() { l109On.Store(o9); l604On.Store(ok); l543On.Store(o5); darkcallMarksSet(om) })
			n, iran, exit := newRescuePair(t)
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			b := randBytes(40000, 2)
			both(t, func() error { return xfer(exit, b, 8000, 0) }, func() error { return readN(iran, b) })
			darkcallMarksSet(func(s *msub) (uint32, uint32, bool) {
				return 1600000, 0, true // پنجرهٔ ۴ مگابایتی را کاربر کند پر کرده
			})
			time.Sleep(l543Every + 10*time.Millisecond) // نمونهٔ بعدی
			l0 := n.link(0)
			l0.exit.drop.Store(true)
			l0.iran.drop.Store(true)
			big := randBytes(1500000, 3) // در راه روی لینک تاریک، گم می‌شود
			if err := xfer(exit, big, 16000, 0); err != nil {
				t.Fatal(err)
			}
			got := make(chan error, 1)
			go func() { got <- readN(iran, big) }()
			rescueNow(t, iran)
			select {
			case err := <-got:
				if on != (err == nil) {
					t.Fatalf("on=%v: %v", on, err)
				}
				if on {
					noExtra(t, iran, exit)
				}
			case <-time.After(3 * time.Second):
				if on {
					t.Fatal("بایت‌ها نرسید")
				}
			}
		})
	}
}

// شکست B26/44688: روی لینک تاریک RESCUE، نه ارتقا؛ تنها برای دانلود فعال.
func TestL604RawTick(t *testing.T) {
	for _, c := range []struct{ on, down, dark, want bool }{
		{true, true, true, true}, {false, true, true, false}, {true, false, true, false}, {true, true, false, false},
	} {
		l597Keys(t, false, true)
		ok := l604On.Load()
		l604On.Store(c.on)
		_, iran, _ := newRescuePair(t)
		sil := func(*msub) bool { return c.dark }
		l596SilentHook.Store(&sil)
		iran.mu.Lock()
		if c.down {
			iran.l604Act = time.Now()
		}
		r, _ := iran.l604RawTickLocked(time.Now())
		iran.mu.Unlock()
		l604On.Store(ok)
		if r != c.want {
			t.Fatalf("%+v: rescue %v", c, r)
		}
	}
}

// شکست B26/44684: زیراتصال زنده «همه رسیده» دیده می‌شد و تکه‌های اصلی رد می‌شدند.
func TestL604NoFalseDelivered(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l604Setup(t, on)
		m, a, b := l604Conn(st)
		b.missEnd = 0
		cs := m.cs223SkipDelivered(subSeqChunks(a), b)
		if on != (len(cs) == 600) {
			t.Fatalf("on=%v: %d chunks left", on, len(cs))
		}
		l595Release(m)
	}
}

func TestL604QuietBounds(t *testing.T) {
	mtr := &linkMeter{}
	s := &msub{dcMtr: mtr}
	base := int64(time.Hour)
	mtr.lastRd.Store(base)
	mtr.lastWr.Store(base + 1)
	mtr.pendSince.Store(base + 1)
	for d, want := range map[time.Duration]bool{50 * time.Millisecond: false, 200 * time.Millisecond: true, 2 * time.Second: true, 4 * time.Second: false} {
		if got := l604Quiet(s, base+int64(d)); got != want {
			t.Fatalf("%v: %v", d, got)
		}
	}
	mtr.pendSince.Store(0)
	if l604Quiet(s, base+int64(time.Second)) {
		t.Fatal("بی نوشتهٔ در راه")
	}
}
