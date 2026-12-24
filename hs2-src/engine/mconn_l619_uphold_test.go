package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func setL619(t *testing.T, on bool, ack func(*msub) (uint32, time.Duration, bool)) {
	t.Helper()
	old := l619On.Load()
	l619On.Store(on)
	l612AckHook.Store(&ack)
	t.Cleanup(func() { l619On.Store(old); l612AckHook.Store(nil) })
}

// قطع، پرسش و پاسخ روی لینک مرده، و ارتقا پیش از آن‌که لینک خاموش شمرده شود: بی کلید هیچ‌کدام
// نمی‌رسد (عیب چهارم l613)؛ با کلید ارتقا عقب می‌افتد و RESCUE هر دو را یک بار و به ترتیب می‌رساند.
func TestL619CutBeforeUpgrade(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			l597Keys(t, false, true)
			n, iran, exit := newRescuePair(t)
			a, b := randBytes(300, 1), randBytes(500, 2)
			both(t,
				func() error { return xfer(iran, a, 1000, 0) },
				func() error { return readN(exit, a) },
				func() error { return xfer(exit, b, 1000, 0) },
				func() error { return readN(iran, b) },
			)
			var cut atomic.Int64
			since := func() time.Duration {
				if c := cut.Load(); c != 0 {
					return time.Duration(monoNano(time.Now()) - c)
				}
				return 0
			}
			sil := func(s *msub) bool { return s == iran.raw1 && since() > 700*time.Millisecond }
			yes, no := func(*msub) bool { return true }, func(*msub) bool { return false }
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&yes)
			l573SilHook.Store(&no)
			setL619(t, on, func(s *msub) (uint32, time.Duration, bool) {
				if s != iran.raw1 {
					return 0, 0, true
				}
				return 4, since(), true
			})
			h0 := l619Stat.held.Load()
			l0 := n.link(0)
			l0.iran.drop.Store(true)
			l0.exit.drop.Store(true)
			cut.Store(monoNano(time.Now()))
			req, resp := randBytes(100, 6191), randBytes(200, 6192)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if _, err := exit.Write(resp); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			iran.mu.Lock()
			iran.l597At.Store(monoNano(time.Now()) + int64(time.Hour)) // تنها rawTick، نه نگاه پس از پیام
			iran.lightOpening = true
			iran.mu.Unlock()
			iran.upgradeRaw(nil)
			got := make(chan error, 2)
			go func() { got <- readN(exit, req) }()
			go func() { got <- readN(iran, resp) }()
			end := time.After(2500 * time.Millisecond)
			for i := 0; i < 2; i++ {
				select {
				case err := <-got:
					if !on || err != nil {
						t.Fatalf("رسید، کلید %v: %v", on, err)
					}
				case <-end:
					if on {
						t.Fatal("نرسید")
					}
					return
				}
			}
			if l619Stat.held.Load() == h0 {
				t.Fatal("ارتقا عقب نیفتاد")
			}
			l597Go(t, iran, exit, nil, nil)
		})
	}
}

// لینک زنده: ACK تازه یا نبودن بایت بی‌پاسخ ارتقا را نگه نمی‌دارد؛ ACK دیر همان‌قدر، نه بیشتر؛
// و اتصالی که ACK نمی‌گیرد ولی خاموش هم شمرده نمی‌شود پس از l619Max ارتقا می‌یابد.
func TestL619Live(t *testing.T) {
	for _, c := range []struct {
		name string
		ack  func(time.Duration) (uint32, time.Duration, bool)
		max  time.Duration
		held bool
	}{
		{"fresh", func(time.Duration) (uint32, time.Duration, bool) { return 9, 3 * time.Millisecond, true }, 20 * time.Millisecond, false},
		{"idle", func(time.Duration) (uint32, time.Duration, bool) { return 0, time.Minute, true }, 20 * time.Millisecond, false},
		{"unknown", func(time.Duration) (uint32, time.Duration, bool) { return 0, 0, false }, 20 * time.Millisecond, false},
		{"late", func(d time.Duration) (uint32, time.Duration, bool) {
			if d > 60*time.Millisecond {
				return 1, d - 60*time.Millisecond, true
			}
			return 1, d + 80*time.Millisecond, true
		}, 120 * time.Millisecond, false},
		{"none", func(d time.Duration) (uint32, time.Duration, bool) { return 1, d + time.Second, true }, time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, iran, _ := newRescuePair(t)
			t0 := time.Now()
			setL619(t, true, func(*msub) (uint32, time.Duration, bool) { return c.ack(time.Since(t0)) })
			iran.mu.Lock()
			iran.lightOpening = true
			iran.mu.Unlock()
			held := iran.l619Hold()
			if d := time.Since(t0); held != c.held || d > c.max {
				t.Fatalf("held %v پس از %v", held, d)
			}
			if c.held {
				iran.mu.Lock()
				iran.l619At = time.Now().Add(-l619Max)
				iran.mu.Unlock()
				if iran.l619Hold() {
					t.Fatal("پس از l619Max هنوز نگه داشته")
				}
			}
		})
	}
}

// نیمه‌بسته‌ای که در میان انتظار آمد: پس از ACK هم دیگر ارتقایی نیست (hc183).
func TestL619HalfClosed(t *testing.T) {
	_, iran, _ := newRescuePair(t)
	t0 := time.Now()
	setL619(t, true, func(*msub) (uint32, time.Duration, bool) {
		if d := time.Since(t0); d > 60*time.Millisecond {
			return 1, 0, true
		}
		return 1, 100 * time.Millisecond, true
	})
	iran.mu.Lock()
	iran.lightOpening = true
	iran.mu.Unlock()
	time.AfterFunc(20*time.Millisecond, func() { iran.mu.Lock(); iran.peerFin = true; iran.mu.Unlock() })
	held := iran.l619Hold()
	iran.mu.Lock()
	defer iran.mu.Unlock()
	if !held || iran.lightOpening {
		t.Fatalf("held %v lightOpening %v", held, iran.lightOpening)
	}
	iran.peerFin = false
}
