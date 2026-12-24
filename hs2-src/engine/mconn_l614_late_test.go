package engine

import (
	"bytes"
	"testing"
	"time"
)

var l614TestLate time.Duration // آزمون‌های l611: صفر، حلقهٔ بی‌درنگ

func setL614Late(t *testing.T, d time.Duration) {
	t.Helper()
	on, old := l614LateOn.Load(), l614Late
	l614LateOn.Store(d > 0)
	l614Late = d
	t.Cleanup(func() { l614LateOn.Store(on); l614Late = old })
}

// همان سناریوی قطع l543 با حلقهٔ دیرساخته: بایت‌ها کامل و درست می‌رسند.
func TestL614LateCovered(t *testing.T) {
	l614TestLate = 5 * time.Millisecond
	defer func() { l614TestLate = 0 }()
	w := l614Stat.whole.Load()
	r := l611Scenario(t, true)
	if !r.arrived || r.err != nil || r.kWant == 0 {
		t.Fatalf("حلقهٔ دیرساخته باید می‌رساند: %+v", r)
	}
	if l614Stat.whole.Load() == w {
		t.Fatal("حلقه یک‌جا ساخته نشد")
	}
}

// مرز: پیش از مهلت حلقه نیست؛ پس از آن بایت‌های پیشین رد می‌شوند و بایت‌های داخل
// حلقه همان‌هایی‌اند که نوشته شدند.
func TestL614LateBoundary(t *testing.T) {
	setL614Late(t, 40*time.Millisecond)
	setRRRingCap(t, 32<<10)
	setDarkcall(t)
	setRRRingCap(t, 32<<10)
	setL543(t, true)
	oR, oC, o6 := rescueOn.Load(), rescueRecOn.Load(), l611On.Load()
	rescueOn.Store(true)
	rescueRecOn.Store(true)
	l611On.Store(true)
	t.Cleanup(func() { rescueOn.Store(oR); rescueRecOn.Store(oC); l611On.Store(o6) })
	infl := uint32(1 << 20)
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return infl, 0, true })
	m := &mConn{id: 7, lite: true, mode: planeLight, sendOff: subResendScope + 1}
	m.subs = []*msub{{m: m}}
	base := m.sendOff
	data := randBytes(3<<20, 614)
	n := 0
	write := func(k int) {
		m.mu.Lock()
		m.sendOff += uint64(k)
		m.l611KeepLocked()
		m.rrKeepLocked(data[n : n+k])
		m.mu.Unlock()
		n += k
	}
	for i := 0; i < 20; i++ {
		write(16 << 10)
	}
	if m.rscCap || m.rk.buf != nil {
		t.Fatal("پیش از مهلت حلقه ساخته شد")
	}
	time.Sleep(110 * time.Millisecond) // مهلت و فاصلهٔ l543Every
	start := n
	write(16 << 10)
	if !m.rscCap || len(m.rk.buf) != m.rk.kWant || m.rk.kWant < 1<<20 {
		t.Fatalf("یک‌جا نبود: cap %v buf %d want %d", m.rscCap, len(m.rk.buf), m.rk.kWant)
	}
	for i := 0; i < 30; i++ {
		write(16 << 10)
	}
	m.rkMu.Lock()
	defer m.rkMu.Unlock()
	if _, ok := m.rrRangeLocked(base+uint64(start)-1, m.sendOff); ok {
		t.Fatal("بایت بی‌نسخه پذیرفته شد")
	}
	got, ok := m.rrRangeLocked(base+uint64(start), m.sendOff)
	if !ok || !bytes.Equal(got, data[start:n]) {
		t.Fatalf("دادهٔ حلقه نادرست: ok %v len %d", ok, len(got))
	}
	// رشد اندک نیاز حلقه را از نو نمی‌سازد؛ رشد بزرگ دست‌کم یک‌ونیم برابر است
	r, w := &m.rk, m.rk.kWant
	if x := r.l614WantFor(w-w/8, w+64<<10); x != w {
		t.Fatalf("رشد بی‌جا: %d به %d", w, x)
	}
	if x := r.l614WantFor(w, l543WantFor(w)); x < w+w/2 {
		t.Fatalf("رشد پله‌ای: %d به %d", w, x)
	}
	m.rk.release()
}

func l614RstRun(t *testing.T, on bool, sent uint64, age time.Duration) time.Duration {
	t.Helper()
	setRRRingCap(t, 512<<10)
	setRst(t, true, true)
	rstShortGrace(t, 200*time.Millisecond)
	old := l614RstOn.Load()
	l614RstOn.Store(on)
	h := func(*msub) (uint32, time.Duration, bool) { return 10, age, true }
	l612AckHook.Store(&h)
	o9 := l619On.Load()
	l619On.Store(false) // هوک ACK کهنه برای همهٔ زیراتصال‌هاست؛ UPHOLD ارتقای آماده‌سازی را نگه می‌داشت
	t.Cleanup(func() { l614RstOn.Store(old); l619On.Store(o9); l612AckHook.Store(nil) })
	_, _, exit := newRstPair(t)
	exit.mu.Lock()
	s := exit.primary.Load()
	oldOff := exit.sendOff
	exit.rstSub = s
	if !exit.rstBeginLocked() {
		exit.mu.Unlock()
		t.Fatal("پرسش آغاز نشد")
	}
	if sent > 0 {
		exit.sendOff = sent
	}
	t0 := time.Now()
	exit.mu.Unlock()
	for !rstEnded(exit) && time.Since(t0) < 1200*time.Millisecond {
		time.Sleep(10 * time.Millisecond)
	}
	d := time.Since(t0)
	exit.mu.Lock()
	exit.sendOff = oldOff
	exit.mu.Unlock()
	return d
}

// دانلود سنگین با لینک زنده بیش از مهلت می‌ماند؛ بی کلید، سبک، یا لینک بی ACK نه.
func TestL614RstWait(t *testing.T) {
	big := subResendScope + 1<<20
	for _, c := range []struct {
		name string
		on   bool
		sent uint64
		age  time.Duration
		long bool
	}{
		{"سنگین زنده", true, big, 50 * time.Millisecond, true},
		{"خاموش", false, big, 50 * time.Millisecond, false},
		{"سبک", true, 0, 50 * time.Millisecond, false},
		{"لینک مرده", true, big, 2 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := l614RstRun(t, c.on, c.sent, c.age)
			if long := d > 600*time.Millisecond; long != c.long {
				t.Fatalf("پایان پس از %v", d)
			}
		})
	}
}
