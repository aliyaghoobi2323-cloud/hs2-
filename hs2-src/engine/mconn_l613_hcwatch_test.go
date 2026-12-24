package engine

import (
	"io"
	"testing"
	"time"
)

// درخواست raw که هنگام قطع نیمه‌بسته شد: ACKهای در راه ۲۰۰ میلی‌ثانیه پس از FIN هم رسیدند و لینک تنها پس از
// ۱٫۷ ثانیه «خاموش» شمرده می‌شود. slow: لینک سالم و مقصد کند (ACK می‌آید): نجات نه.
func TestL613HalfClosedLateAck(t *testing.T) {
	for _, c := range []struct {
		name     string
		on, slow bool
	}{{name: "off"}, {name: "on", on: true}, {name: "on slow target", on: true, slow: true}} {
		t.Run(c.name, func(t *testing.T) {
			l597Keys(t, false, true)
			ho, wo := l608HcRescue.Swap(true), l613HcWatch.Swap(c.on)
			defer func() { l608HcRescue.Store(ho); l613HcWatch.Store(wo) }()
			n, iran, exit := newRescuePair(t)
			for _, m := range []*mConn{iran, exit} {
				m.raw1.rw = l608Raw{m.raw1.rw.(*tSub)}
				m.SetHalfOpen(true)
			}
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			t0 := time.Now()
			sil := func(s *msub) bool { return s == iran.raw1 && time.Since(t0) > 1700*time.Millisecond }
			alt := func(*msub) bool { return true }
			no := func(*msub) bool { return false }
			ack := func(*msub) time.Duration {
				if c.slow {
					return 50 * time.Millisecond
				}
				return max(0, time.Since(t0)-200*time.Millisecond)
			}
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&alt)
			l573SilHook.Store(&no)
			l608AckHook.Store(&ack)
			defer l608AckHook.Store(nil)
			iran.l597At.Store(0)
			n.link(0).iran.drop.Store(true)
			n.link(0).exit.drop.Store(true)
			req, resp := randBytes(4000, 981), randBytes(5000, 982)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if err := iran.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 2)
			go func() {
				if err := readN(exit, req); err != nil {
					done <- err
					return
				}
				if k, err := exit.Read(make([]byte, 1)); k != 0 || err != io.EOF {
					t.Errorf("خارج پس از درخواست: %d %v", k, err)
				}
				if err := xfer(exit, resp, 1000, 0); err != nil {
					done <- err
					return
				}
				done <- exit.CloseWrite()
			}()
			go func() { done <- readN(iran, resp) }()
			saved := c.on && !c.slow
			end := time.After(3 * time.Second)
			for i := 0; i < 2; i++ {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-end:
					if saved {
						t.Fatal("پاسخ نرسید")
					}
					if o := n.count(planeLight); o != 1 {
						t.Fatalf("%d زیراتصال", o)
					}
					return
				}
			}
			if !saved {
				t.Fatal("بی رفع پاسخ رسید")
			}
		})
	}
}
