package engine

import (
	"io"
	"testing"
	"time"
)

// نیمه‌بستن raw هنگام باز شدن زیراتصال: خاموش رد می‌شود (رله کامل می‌بست)، روشن پس
// از پایان باز شدن انجام می‌شود، چه raw مانده باشد چه records شده باشد، و پاسخ می‌رسد.
func TestL597HalfCloseWaitsOpening(t *testing.T) {
	for _, c := range []struct {
		name        string
		on, upgrade bool
	}{{"off", false, false}, {"on raw", true, false}, {"on records", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			o := l597Hc.Swap(c.on)
			defer l597Hc.Store(o)
			df := mconnDeadlineFix.Swap(true) // پیش‌فرض تولید؛ بی آن ارتقا زیراتصال نخست را می‌کشد
			defer mconnDeadlineFix.Store(df)
			setLite(t, true)
			resetLiteBudget()
			n := &l597Net{raw: true, exit: newMConnExitRaw(59790)}
			iran, err := newMConnIran(59790, n.open)
			if err != nil {
				t.Fatal(err)
			}
			exit := n.exit
			closeAtEnd(t, iran, exit)
			mWaitFor(t, "زیراتصال خارج", 5*time.Second, func() bool { return liveSubs(exit) == 1 })
			iran.SetHalfOpen(true)
			exit.SetHalfOpen(true)
			req, resp := randBytes(3000, 11), randBytes(5000, 12)
			if err := xfer(iran, req, 1000, 0); err != nil {
				t.Fatal(err)
			}
			if err := readN(exit, req); err != nil {
				t.Fatal(err)
			}
			iran.mu.Lock()
			if iran.rawTimer != nil {
				iran.rawTimer.Stop()
			}
			iran.lightOpening = true
			iran.mu.Unlock()
			done := make(chan error, 1)
			go func() { done <- iran.CloseWrite() }()
			if !c.on {
				if err := <-done; err == nil {
					t.Fatal("CloseWrite هنگام باز شدن پذیرفته شد")
				}
				return
			}
			select {
			case err := <-done:
				t.Fatalf("CloseWrite منتظر نماند: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if c.upgrade {
				go iran.upgradeRaw([]any{iran.raw1.key})
			} else {
				iran.mu.Lock()
				iran.lightOpening = false
				iran.mu.Unlock()
			}
			if err := <-done; err != nil {
				t.Fatalf("CloseWrite: %v", err)
			}
			if n, err := exit.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatalf("خارج: n=%d err=%v، انتظار EOF", n, err)
			}
			go xfer(exit, resp, 1000, 0)
			if err := readN(iran, resp); err != nil {
				t.Fatalf("پاسخ: %v", err)
			}
		})
	}
}
