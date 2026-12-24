package engine

import (
	"io"
	"testing"
	"time"
)

// l608Raw: زیراتصال raw آزمون با نیمه‌بستن.
type l608Raw struct{ *tSub }

func (l608Raw) CloseWrite() error { return nil }
func (l608Raw) SetHalfOpen(bool)  {}

// درخواست raw نیمه‌بسته و لینک تاریک. got: درخواست و FIN به خارج رسیده بود و تنها
// پاسخ در راه ماند.
func TestL608HalfClosedDarkRaw(t *testing.T) {
	for _, c := range []struct {
		name    string
		on, got bool
		acked   bool // هسته پس از FIN چیزی شنیده: نجات نه
	}{{name: "off"}, {name: "on", on: true}, {name: "on acked", on: true, acked: true}, {name: "off answer", got: true}, {name: "on answer", on: true, got: true}} {
		t.Run(c.name, func(t *testing.T) {
			l597Keys(t, false, true)
			ho := l608HcRescue.Swap(c.on)
			defer l608HcRescue.Store(ho)
			n, iran, exit := newRescuePair(t)
			for _, m := range []*mConn{iran, exit} {
				m.raw1.rw = l608Raw{m.raw1.rw.(*tSub)}
				m.SetHalfOpen(true)
			}
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			sil := func(s *msub) bool { return s == iran.raw1 }
			alt := func(*msub) bool { return true }
			no := func(*msub) bool { return false }
			l596SilentHook.Store(&sil)
			l597AltHook.Store(&alt)
			l573SilHook.Store(&no)
			ack := func(*msub) time.Duration {
				if c.acked {
					return 50 * time.Millisecond
				}
				return time.Minute
			}
			l608AckHook.Store(&ack)
			defer l608AckHook.Store(nil)
			iran.l597At.Store(0)
			saved := c.on && !c.acked
			drop := func() { n.link(0).iran.drop.Store(true); n.link(0).exit.drop.Store(true) }
			req, resp := randBytes(4000, 981), randBytes(5000, 982)
			if !c.got {
				drop()
			}
			if c.got { // لولهٔ آزمون بی خواننده Write را نگه می‌دارد
				both(t, func() error { return xfer(iran, req, 1000, 0) }, func() error { return readN(exit, req) })
			} else if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if err := iran.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if c.got {
				if !exit.rawHalfFin() {
					t.Fatal("خارج نیمه‌بسته نشد")
				}
				drop()
			}
			done := make(chan error, 2)
			go func() {
				if !c.got {
					if err := readN(exit, req); err != nil {
						done <- err
						return
					}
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
			go func() {
				err := readN(iran, resp)
				if err == nil {
					if k, e := iran.Read(make([]byte, 1)); k != 0 || e != io.EOF {
						t.Errorf("ایران پس از پاسخ: %d %v", k, e)
					}
				}
				done <- err
			}()
			end := time.After(1200 * time.Millisecond)
			if saved {
				end = time.After(5 * time.Second)
			}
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
						t.Fatalf("خاموش: %d زیراتصال", o)
					}
					return
				}
			}
			if !saved {
				t.Fatal("خاموش: پاسخ رسید")
			}
		})
	}
}
