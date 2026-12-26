package engine

import (
	"testing"
	"time"
)

// l661: حالت‌هایی که آزمون‌های l650 نمی‌پوشاندند. هر آزمون روی همان اتصال «آپلود رسیده، اصلی تاریک» است (l650Conn).

// l661Send یک تکهٔ n بایتی می‌فرستد و زیراتصال‌هایی را که آن را گرفتند برمی‌گرداند؛ صف‌ها پس از آن خالی می‌شوند.
func l661Send(t *testing.T, m *mConn, n int) (got []int) {
	t.Helper()
	c := getChunkN(mRecData, mDataHdr+n)
	c.n = n
	m.mu.Lock()
	defer m.mu.Unlock()
	off := m.sendOff
	if err := m.sendLocked(c); err != nil {
		t.Fatal(err)
	}
	if m.sendOff != off+uint64(n) {
		t.Fatalf("offset %d -> %d after %d bytes", off, m.sendOff, n)
	}
	for _, s := range m.subs {
		for _, q := range s.q {
			if q.kind == mRecData {
				got = append(got, s.idx)
			}
		}
		s.q, s.qBytes = nil, 0
	}
	return
}

func l661Only(t *testing.T, what string, got []int, want int) {
	t.Helper()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("%s: chunk on subs %v, want only %d", what, got, want)
	}
}

// پاسخ بزرگ: همهٔ تکه‌ها یک نسخه و پشت سر هم روی زیراتصال زنده؛ بازگشت لینک نخست پاسخ را دوباره جابه‌جا نمی‌کند.
func TestL661BigReplyOneCopy(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	m, a, _ := l650Conn()
	n0 := l650Stat.moves.Load()
	for i := range 40 {
		if i == 20 {
			a.dcMtr.lastRd.Store(ctrlNow())
			a.lastRecv.Store(monoNano(time.Now()))
		}
		l661Only(t, "big reply", l661Send(t, m, 8000), 1)
	}
	if n := l650Stat.moves.Load() - n0; n != 1 {
		t.Fatalf("moves %d, want 1", n)
	}
}

// پاسخی که پیش از تاریک شدن آغاز شده: بایت در راه روی اصلی است، پس میانهٔ پاسخ جابه‌جا نمی‌شود (سوراخ نمی‌سازد).
func TestL661MidReplyStays(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	m, a, _ := l650Conn()
	rd, rc := a.dcMtr.lastRd.Load(), a.lastRecv.Load()
	a.dcMtr.lastRd.Store(ctrlNow())
	a.lastRecv.Store(monoNano(time.Now()))
	l661Only(t, "live primary", l661Send(t, m, 8000), 0)
	a.dcMtr.lastRd.Store(rd)
	a.lastRecv.Store(rc)
	h0 := l650Stat.held.Load()
	l661Only(t, "mid reply", l661Send(t, m, 8000), 0)
	if l650Stat.held.Load() == h0 {
		t.Fatal("not held")
	}
}

// نیمه‌بسته: کاربر پس از آپلود جهت خود را بسته (پایان رسیده) و پاسخ پس از آن می‌آید.
func TestL661HalfClosed(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	m, a, b := l650Conn()
	m.peerFin = true
	m.r.fin, m.r.finOff = true, m.r.next
	if onA, onB := l650Reply(t, m, a, b); onA || !onB {
		t.Fatalf("on the dark primary %v, on the live sub %v", onA, onB)
	}
}

// تک‌زیراتصالی: جایی برای رفتن نیست؛ رفتار امروز، بی شمارش.
func TestL661SingleSub(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	m, a, _ := l650Conn()
	m.subs = []*msub{a}
	l0 := l650Stat.look.Load()
	l661Only(t, "single sub", l661Send(t, m, 32), 0)
	if l650Stat.look.Load() != l0 {
		t.Fatal("a single-sub conn was looked at")
	}
}

// ZDU خارج: فرایند کهنه در حال تخلیه هنوز پاسخ اتصال‌های خودش را می‌فرستد؛ جابه‌جایی بازکردن تازه نیست و باید کار کند.
func TestL661ZDUDrain(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	old := zduDraining.Load()
	zduDraining.Store(true)
	defer zduDraining.Store(old)
	m, a, b := l650Conn()
	if onA, onB := l650Reply(t, m, a, b); onA || !onB {
		t.Fatalf("draining: on the dark primary %v, on the live sub %v", onA, onB)
	}
}

// سه زیراتصال: آن که واپسین داده را گرفته؛ زیراتصال بازنشسته یا مرده هرگز.
func TestL661ThirdSub(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	for _, dead := range []bool{false, true} {
		m, _, b := l650Conn()
		c := &msub{m: m, idx: 2, kick: make(chan struct{}, 1), dcMtr: &linkMeter{}}
		c.lastRecv.Store(b.lastRecv.Load() + 1000)
		c.dcMtr.lastRd.Store(ctrlNow())
		c.dead = dead
		m.subs = append(m.subs, c)
		want := 2
		if dead {
			want = 1
		}
		l661Only(t, "third sub", l661Send(t, m, 32), want)
	}
}

// هزینهٔ حالت سالم برای هر تکه: down = دانلود پرکار روی اصلی که کاربر چیزی نمی‌فرستد (بدترین حالت سالم)، up = آپلود روی اصلی.
func BenchmarkL661Healthy(b *testing.B) {
	for _, c := range []struct {
		name string
		on   bool
		down bool
	}{{"off", false, true}, {"on-down", true, true}, {"on-up", true, false}} {
		b.Run(c.name, func(b *testing.B) {
			old := l650On.Load()
			l650On.Store(c.on)
			defer l650On.Store(old)
			m, a, s := l650Conn()
			if c.down {
				s.lastRecv.Store(a.lastRecv.Load() - 1)
			} else {
				a.lastRecv.Store(monoNano(time.Now().Add(time.Hour)))
			}
			b.ReportAllocs()
			for b.Loop() {
				m.l650ReplyLocked()
			}
		})
	}
}
