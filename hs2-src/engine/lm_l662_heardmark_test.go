package engine

import (
	"context"
	"testing"
	"time"
)

func setL662(t *testing.T, heard, first bool) {
	setL655(t, true)
	old := l662Heard.Load()
	l662Heard.Store(heard)
	l627First.Store(first)
	t.Cleanup(func() { l662Heard.Store(old) })
}

// HS2_L662_HEARDMARK: لینکی که خواندن و تأییدش با هم ایستاده نشان نمی‌گیرد؛ با نخستین خواندن پس از بازگشت می‌گیرد،
// و با خاموشی دوباره از دست می‌دهد. بی کلید هر دو نشان می‌گیرند.
func TestL662HeardMark(t *testing.T) {
	for _, on := range []bool{false, true} {
		setL662(t, on, false)
		a := newL576Link("10.0.0.1")
		lm, _ := l576Pool(a, a)
		if len(lm.links) == 0 {
			lm.links = append(lm.links, &managedLink{link: a, id: 1, mtr: a.mtr})
		}
		sts := map[*managedLink]*l655St{}
		now := ctrlNow()
		read := func(Link) (tcpStat, bool) { return tcpStat{unacked: 9, rtoUs: 22e6, bytesAcked: 5}, true }
		pass := func(d time.Duration, hear bool) {
			for e := now + int64(d); now < e; {
				now += int64(l655Tick)
				if hear {
					a.mtr.lastRd.Store(now)
				}
				lm.l655Pass(sts, now, read)
			}
		}
		a.mtr.lastRd.Store(now + int64(l655Tick) + int64(100*time.Millisecond)) // واپسین بسته‌های پیش از قطع
		pass(3*time.Second, false)
		if l655Stuck(a.mtr) != !on {
			t.Fatalf("کلید %v، لینک خاموش: نشان %v", on, l655Stuck(a.mtr))
		}
		pass(l655Tick, true)
		if !l655Stuck(a.mtr) {
			t.Fatalf("کلید %v: لینک شنوای یخ‌زده نشان ندارد", on)
		}
		pass(3*time.Second, false)
		if l655Stuck(a.mtr) != !on {
			t.Fatalf("کلید %v، دوباره خاموش: نشان %v", on, l655Stuck(a.mtr))
		}
		lm.links = nil
		pass(l655Tick, false)
	}
}

// با HEARDMARK و بی FIRSTWAIT گشایش نخست از لینک تنها خاموش جابه‌جا نمی‌شود و از لینک نشان‌دار می‌شود.
func TestL662FirstOnlyMarked(t *testing.T) {
	setL576(t, false)
	setLite(t, true)
	setL662(t, true, false)
	dark, live := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
	dark.syn, dark.gate = true, make(chan struct{})
	l576Hear(t, live.mtr)
	dark.mtr.lastRd.Store(ctrlNow()) // تا انتخاب شنیده می‌شود، سپس خاموش
	lm, add := l576Pool(dark, live)
	e := &mconnEdge{ctx: context.Background(), lm: lm, port: 2090, id: 662}
	ch := l576Go(e, nil)
	mWaitFor(t, "گشایش", time.Second, func() bool { return dark.opens.Load() == 1 })
	add()
	select {
	case <-ch:
		t.Fatal("از لینک تنها خاموش جابه‌جا شد")
	case <-time.After(1500 * time.Millisecond):
	}
	dark.mtr.l655Tx.Store(true)
	select {
	case r := <-ch:
		if r.err != nil || live.opens.Load() != 1 {
			t.Fatalf("نتیجه: %v، گشایش روی زنده %d", r.err, live.opens.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("از لینک نشان‌دار جابه‌جا نشد")
	}
}
