package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// لینک کند ولی شنوا: تکهٔ مانده یک بار و تنها یک بار به مسیر دیگر می‌رود؛ کلید خاموش، تکهٔ تازه، پاسخ رسیده، هدف هم‌مسیر، تماس: هرگز.
func TestP55SlowPair(t *testing.T) {
	old := p55On.Load()
	t.Cleanup(func() { p55On.Store(old) })
	for _, c := range []struct {
		name string
		on   bool
		cur  bool // نویسنده ایستاده؛ وگرنه نوشته و بی پاسخ
		mod  func(m *mConn, a, b *msub)
		want int
	}{
		{"خاموش", false, true, nil, 0},
		{"ایستاده", true, true, nil, 100},
		{"نوشته و بی پاسخ", true, false, nil, 100},
		{"ایستاده، همتا چیزی گفته", true, true, func(m *mConn, a, b *msub) { a.lastRecv.Store(monoNano(time.Now())) }, 100},
		{"نوشته، همتا پاسخ داده", true, false, func(m *mConn, a, b *msub) { a.lastRecv.Store(monoNano(time.Now())) }, 0},
		{"تازه", true, true, func(m *mConn, a, b *msub) { b.lastPush = time.Now() }, 0},
		{"هم‌مسیر", true, true, func(m *mConn, a, b *msub) { a.dcMtr.path = b.dcMtr.path }, 0},
		{"هدف کهنه", true, true, func(m *mConn, a, b *msub) { a.dcMtr.lastRd.Store(ctrlNow() - int64(6*time.Second)) }, 0},
		{"هدف صف دارد", true, true, func(m *mConn, a, b *msub) { a.cur = cs223Chunk(1, 1) }, 0},
		{"تماس", true, true, func(m *mConn, a, b *msub) { m.callOn = true }, 0},
	} {
		m, a, b, _ := l596WatchConn(t, true)
		p55On.Store(c.on)
		a.dcMtr.path, b.dcMtr.path = "k>v4", "k>v6"
		l596Send(t, m)
		if len(b.q) != 1 {
			t.Fatalf("%s: %d تکه", c.name, len(b.q))
		}
		if x := b.q[0]; c.cur {
			b.cur, b.q = x, nil
		} else {
			b.sent, b.q = []sentRec{{c: x, t: time.Now()}}, nil
		}
		a.dcMtr.lastRd.Store(ctrlNow())
		a.lastRecv.Store(0)
		b.lastRecv.Store(0)
		b.lastPush = time.Now().Add(-1100 * time.Millisecond)
		if c.mod != nil {
			c.mod(m, a, b)
		}
		for i := 0; i < 3; i++ {
			m.mu.Lock()
			m.p55SlowLocked(b, time.Now(), ctrlNow())
			m.mu.Unlock()
		}
		if _, _, n := l477Offs(a); n != c.want {
			t.Fatalf("%s: %d بایت، نه %d", c.name, n, c.want)
		}
		m.callOn = false
	}
}

func TestP55LoneSlow(t *testing.T) {
	old := p55On.Load()
	t.Cleanup(func() { p55On.Store(old) })
	_, _, b, _ := l596WatchConn(t, true)
	now := ctrlNow()
	at := now - int64(300*time.Millisecond)
	for _, c := range []struct {
		on   bool
		rtt  uint64
		recv time.Duration
		want bool
	}{{true, 5_000_000, time.Second, true}, {false, 5_000_000, time.Second, false}, {true, 90_000, time.Second, false}, {true, 5_000_000, 100 * time.Millisecond, false}} {
		p55On.Store(c.on)
		b.dcMtr.rttMicros.Store(c.rtt)
		b.lastRecv.Store(monoNano(time.Now().Add(-c.recv)))
		if p55LoneSlow(b, at, now) != c.want {
			t.Fatalf("%+v", c)
		}
	}
}

// سقف کل: وقتی همه کندند، بایت اضافه از نرخ و انبار بیشتر نمی‌شود؛ پیام کوچک پس از بند آمدن تکه‌های بزرگ هنوز می‌رود؛ پس از رد، همان بایت بعداً می‌رود.
func TestP55Cap(t *testing.T) {
	var k p55Bucket
	t0, sum, small := time.Now(), 0, 0
	for i := 0; i < 10000; i++ { // ۱۰ ثانیه، تقاضا ۱۶ برابر نرخ
		now := t0.Add(time.Duration(i) * time.Millisecond)
		if k.take(8<<10, 0, now) {
			sum += 8 << 10
		}
		if i%10 == 0 && k.take(160, 0, now) {
			small++
		}
	}
	if sum > p55Rate*(10+p55Burst) || sum < p55Rate*9 {
		t.Fatalf("بزرگ %d", sum)
	}
	if small != 1000 {
		t.Fatalf("پیام کوچک %d از ۱۰۰۰", small)
	}
	var k2 p55Bucket
	if !k2.take(3*p55Rate/2, 0, t0) || !k2.take(3*60000*p55PerConn/2, 60000, t0.Add(time.Minute)) {
		t.Fatal("انبار پر باید بپذیرد")
	}

	old := p55On.Load()
	t.Cleanup(func() { p55On.Store(old); p55B.at = time.Time{} })
	p55On.Store(true)
	m, a, b, _ := l596WatchConn(t, true)
	a.dcMtr.path, b.dcMtr.path = "k>v4", "k>v6"
	l596Send(t, m)
	b.cur, b.q = b.q[0], nil
	a.dcMtr.lastRd.Store(ctrlNow())
	b.lastPush = time.Now().Add(-1100 * time.Millisecond)
	now, end := time.Now(), b.l596End
	p55B.at, p55B.left = now, 0
	m.mu.Lock()
	m.p55SlowLocked(b, now, ctrlNow())
	m.mu.Unlock()
	if _, _, n := l477Offs(a); n != 0 || b.l596End != end {
		t.Fatalf("انبار خالی: %d بایت، پایان %d", n, b.l596End)
	}
	m.mu.Lock()
	m.p55SlowLocked(b, now.Add(100*time.Millisecond), ctrlNow())
	m.mu.Unlock()
	if _, _, n := l477Offs(a); n != 100 {
		t.Fatalf("پس از پر شدن: %d بایت، نه ۱۰۰", n)
	}
}

// مرحلهٔ ۵۸: rtt ذخیره‌شده کهنه است ولی پینگی بی پاسخ مانده؛ و نگاه تکرار می‌شود تا پاسخ برسد یا کلید خاموش باشد.
func TestP58LonePending(t *testing.T) {
	old := p55On.Load()
	t.Cleanup(func() { p55On.Store(old) })
	_, _, b, _ := l596WatchConn(t, true)
	b.dcMtr.rttMicros.Store(168_000)
	for i, c := range []struct {
		on         bool
		wait, recv time.Duration // سن پینگ بی پاسخ (صفر: نیست)؛ سن واپسین خواندن
		slow, open bool
	}{
		{true, 1200 * time.Millisecond, 2 * time.Second, true, true},
		{true, 600 * time.Millisecond, 2 * time.Second, false, true},
		{true, 0, 2 * time.Second, false, true},
		{true, 1200 * time.Millisecond, 100 * time.Millisecond, false, false},
		{false, 1200 * time.Millisecond, 2 * time.Second, false, false},
	} {
		p55On.Store(c.on)
		now := ctrlNow()
		at := now - int64(500*time.Millisecond)
		w := int64(0)
		if c.wait != 0 {
			w = now - int64(c.wait)
		}
		b.dcMtr.ctrlWait.Store(w)
		b.lastRecv.Store(monoNano(time.Now().Add(-c.recv)))
		if s, o := p55LoneSlow(b, at, now), p55LoneOpen(b, at, now); s != c.slow || o != c.open {
			t.Fatalf("%d: کند %v باز %v", i, s, o)
		}
	}
}

// همان نگاه l597: لینک شنیده می‌شود و rtt کهنه است؛ با آمدن rtt تازه زیراتصال دوم خواسته می‌شود. کلید خاموش: یک نگاه و پایان.
func TestP58LoneLooksAgain(t *testing.T) {
	old, on, alt := p55On.Load(), l597Lone.Load(), l597AltHook.Load()
	t.Cleanup(func() { p55On.Store(old); l597Lone.Store(on); l597AltHook.Store(alt) })
	for _, key := range []bool{true, false} {
		m, a, b, _ := l596WatchConn(t, true)
		p55On.Store(key)
		m.mu.Lock()
		m.subs = []*msub{b}
		m.mu.Unlock()
		_ = a
		var asked atomic.Int32
		h := func(*msub) bool { asked.Add(1); return false } // تا همین‌جا: جانشینی نیست
		l597AltHook.Store(&h)
		b.dcMtr.rttMicros.Store(168_000)
		b.lastRecv.Store(monoNano(time.Now().Add(-2 * time.Second)))
		at := ctrlNow()
		b.dcMtr.lastRd.Store(at + int64(time.Millisecond)) // لینک پس از پیام شنیده شد
		m.l597Look(at, 0)
		time.Sleep(250 * time.Millisecond)
		if asked.Load() != 0 {
			t.Fatal("با rtt کهنه نجات خواست")
		}
		b.dcMtr.rttMicros.Store(1_683_000)
		time.Sleep(300 * time.Millisecond)
		if got := asked.Load() > 0; got != key {
			t.Fatalf("کلید %v: نگاه دوباره %v", key, got)
		}
		b.lastRecv.Store(monoNano(time.Now())) // پاسخ رسید
		time.Sleep(150 * time.Millisecond)
		n := asked.Load()
		time.Sleep(300 * time.Millisecond)
		if asked.Load() != n {
			t.Fatal("پس از پاسخ هنوز نگاه می‌کند")
		}
	}
}
