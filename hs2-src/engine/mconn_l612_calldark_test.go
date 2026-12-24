package engine

import (
	"errors"
	"testing"
	"time"
)

func setL612(t *testing.T, on bool) {
	t.Helper()
	old := l612On.Load()
	l612On.Store(on)
	t.Cleanup(func() { l612On.Store(old) })
}

// l612Conn: تماس ایران با دو زیراتصال که sil پیش واپسین بایت را گرفتند؛ opened
// باز کردن‌ها را می‌شمارد (خود باز کردن خطا می‌دهد).
func l612Conn(sil time.Duration, now time.Time) (*mConn, chan []any) {
	m, _ := l574Conn(true, 2, sil, now)
	opened := make(chan []any, 8)
	m.open = func(_ mPlane, avoid []any) (mSub, any, error) {
		opened <- avoid
		return nil, nil, errors.New("test")
	}
	return m, opened
}

func l612Acks(t *testing.T, f func(*msub) (uint32, time.Duration, bool)) {
	t.Helper()
	l612AckHook.Store(&f)
	t.Cleanup(func() { l612AckHook.Store(nil) })
}

// هر دو لینک 400 میلی‌ثانیه خاموش: با کلید زیراتصال تازه باز می‌شود، بی کلید نه (b449 تا
// ۱ ثانیه صبر می‌کند). لینکی که ACK می‌گیرد یا بایت بی‌پاسخ ندارد، سکوت کوتاه، خارج و
// اتصال غیرتماس: هیچ.
func TestL612OpensEarly(t *testing.T) {
	cs223Keys(t)
	holdDarkcallLoop(t)
	now := time.Now()
	ms := time.Millisecond
	dark := func(*msub) (uint32, time.Duration, bool) { return 5, 400 * ms, true }
	for _, c := range []struct {
		name string
		on   bool
		sil  time.Duration
		ack  func(*msub) (uint32, time.Duration, bool)
		prep func(*mConn)
		want bool
	}{
		{"off", false, 400 * ms, dark, nil, false},
		{"on", true, 400 * ms, dark, nil, true},
		{"short silence", true, 300 * ms, dark, nil, false},
		{"one link acks", true, 400 * ms, func(s *msub) (uint32, time.Duration, bool) {
			return 5, time.Duration(s.idx) * 400 * ms, true
		}, nil, false},
		{"paused: nothing in flight", true, 400 * ms, func(*msub) (uint32, time.Duration, bool) { return 0, 400 * ms, true }, nil, false},
		{"unknown socket", true, 400 * ms, func(*msub) (uint32, time.Duration, bool) { return 0, 0, false }, nil, false},
		{"Kharej", true, 400 * ms, dark, func(m *mConn) { m.iran = false }, false},
		{"not a call", true, 400 * ms, dark, func(m *mConn) { m.callLikeAt = time.Time{} }, false},
		{"open pending", true, 400 * ms, dark, func(m *mConn) { m.lightOpening = true }, false},
	} {
		setL612(t, c.on)
		l612Acks(t, c.ack)
		m, opened := l612Conn(c.sil, now)
		if c.prep != nil {
			c.prep(m)
		}
		m.mu.Lock()
		m.darkcallLiteLocked(now, ctrlNow(), false)
		m.mu.Unlock()
		got := false
		select {
		case <-opened:
			got = true
		case <-time.After(100 * ms):
		}
		if got != c.want {
			t.Errorf("%s: opened %v, want %v", c.name, got, c.want)
		}
	}
}

// در یک سکوت حداکثر دو باز کردن، دومی تنها وقتی تازه‌وارد هم خاموش است؛ سکوت تازه از نو.
func TestL612Bounds(t *testing.T) {
	cs223Keys(t)
	holdDarkcallLoop(t)
	setL612(t, true)
	l612Acks(t, func(*msub) (uint32, time.Duration, bool) { return 5, time.Second, true })
	now := time.Now()
	m, opened := l612Conn(400*time.Millisecond, now)
	try := func(at time.Time) int {
		m.mu.Lock()
		m.lightOpening, m.lightRetryAt = false, time.Time{}
		m.l612DarkLocked(m.subs, at)
		o := m.lightOpening
		m.mu.Unlock()
		if !o {
			return 0
		}
		<-opened
		for { // منتظر پایان گوروتین باز کردن
			m.mu.Lock()
			o = m.lightOpening
			m.mu.Unlock()
			if !o {
				return 1
			}
			time.Sleep(time.Millisecond)
		}
	}
	if try(now) != 1 {
		t.Fatal("no first open")
	}
	m.mu.Lock()
	nw := m.addSubLocked(nil, nil, false)
	if len(nw.q) != 2 {
		t.Errorf("joining sub got %d stranded chunks, want 2", len(nw.q))
	}
	m.mu.Unlock()
	if try(now.Add(200*time.Millisecond)) != 0 {
		t.Error("second open while the joined sub is fresh")
	}
	at := time.Now().Add(400 * time.Millisecond)
	if try(at) != 1 || try(at) != 0 {
		t.Error("want exactly one more open once the joined sub is silent too")
	}
	if !m.l612Third(3) || m.l612Third(5) {
		t.Error("b449's dark open must stay possible after ours, bounded")
	}
	m.mu.Lock()
	nw.lastRecv.Store(monoNano(at))
	m.mu.Unlock()
	if try(at.Add(400*time.Millisecond)) != 1 {
		t.Error("a new silence must open again")
	}
	// سقف سراسری
	old := l612Rate
	l612Rate = 0
	defer func() { l612Rate = old }()
	late := at.Add(1500 * time.Millisecond)
	for l612Take(late) { // اتصال‌های آزمون‌های دیگر سقف را بالا می‌برند
	}
	n := l612Stat.held.Load()
	m.mu.Lock()
	nw.lastRecv.Store(monoNano(at.Add(time.Second)))
	m.lightRetryAt = time.Time{}
	m.l612DarkLocked(m.subs, late)
	m.mu.Unlock()
	if l612Stat.held.Load() != n+1 {
		t.Error("the process-wide rate did not hold the open")
	}
}

// پیوستن در ایران: بی کلید تازه‌وارد هیچ نمی‌گیرد، با کلید تکه‌های هر زیراتصال ساکت؛ در خارج
// آستانهٔ rc15f با کلید ۲۵۰ میلی‌ثانیه است.
func TestL612JoinResend(t *testing.T) {
	cs223Keys(t)
	now := time.Now()
	for _, c := range []struct {
		name     string
		on, iran bool
		sil      time.Duration
		want     int
	}{
		{"iran off", false, true, 450 * time.Millisecond, 0},
		{"iran on", true, true, 450 * time.Millisecond, 2},
		{"iran on, heard", true, true, 100 * time.Millisecond, 0},
		{"kharej off, 300 ms", false, false, 300 * time.Millisecond, 0},
		{"kharej on, 300 ms", true, false, 300 * time.Millisecond, 2},
	} {
		setL612(t, c.on)
		l574Silent(t, func(*msub) bool { return false })
		m, _ := l574Conn(c.iran, 2, c.sil, now)
		m.mu.Lock()
		n := len(m.addSubLocked(nil, nil, false).q)
		m.mu.Unlock()
		if n != c.want {
			t.Errorf("%s: %d chunks, want %d", c.name, n, c.want)
		}
	}
}

// سه زیراتصال، دو تا خاموش: بی کلید هر سومین تکه تنها روی دو خاموش می‌ماند؛ با کلید هر
// تکه روی زنده هم هست. اگر هیچ‌کدام شنیده نشده، نوبت پیشین می‌ماند.
func TestL612PairHasLiveSub(t *testing.T) {
	cs223Keys(t)
	old := mconnCall.Load()
	mconnCall.Store(true)
	t.Cleanup(func() { mconnCall.Store(old) })
	for _, c := range []struct {
		on, live bool
		want     int
	}{{false, true, 4}, {true, true, 6}, {true, false, 4}} {
		setL612(t, c.on)
		m, subs := l574Conn(true, 3, time.Second, time.Now())
		if c.live {
			subs[2].lastRecv.Store(monoNano(time.Now()))
		}
		m.mu.Lock()
		for i := 0; i < 6; i++ {
			if ok, _ := m.callPairLocked(cs223Chunk(0, 160)); !ok {
				t.Fatal("no pair")
			}
		}
		n := len(subs[2].q)
		m.mu.Unlock()
		if n != c.want {
			t.Errorf("on=%v live=%v: %d of 6 chunks on the live sub, want %d", c.on, c.live, n, c.want)
		}
	}
}
