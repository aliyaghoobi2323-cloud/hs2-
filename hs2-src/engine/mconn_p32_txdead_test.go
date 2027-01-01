package engine

import (
	"testing"
	"time"
)

func p32TxKeys(t *testing.T, on bool) {
	t.Helper()
	a, b := p32TxDeadOn.Load(), p32JoinWatch.Load()
	t.Cleanup(func() { p32TxDeadOn.Store(a); p32JoinWatch.Store(b) })
	p32TxDeadOn.Store(on)
	p32JoinWatch.Store(on)
}

// حکم: یک ثانیه بی پیشرفت تأیید با بایت بی‌پاسخ؛ تأیید تازه، لینک بیکار، سند کهنه یا کلید خاموش برش می‌دارد.
func TestP32TxDeadMark(t *testing.T) {
	p32TxKeys(t, true)
	mtr := &linkMeter{}
	m := &mConn{lite: true}
	s := &msub{m: m, dcMtr: mtr}
	ms := int64(time.Millisecond)
	if d := 3100*ms - ctrlNow(); d > 0 {
		time.Sleep(time.Duration(d)) // ctrlNow از آغاز پردازه است؛ base باید مثبت باشد (آزمون تنها، نه پس از دیگران)
	}
	now := ctrlNow()
	base := now - 3000*ms
	la := linkAck{srtt: 85 * time.Millisecond, acked: 10, unacked: 3}
	mtr.p32Ack.note(la, base)
	mtr.p32Ack.note(la, base+900*ms)
	if mtr.p32TxDead() != 0 {
		t.Fatal("پیش از یک ثانیه تاریک شد")
	}
	mtr.p32Ack.note(la, now)
	mtr.lastRd.Store(now)
	mtr.lastWr.Store(now - 5*ms)
	if d := mtr.p32TxDead(); d != base {
		t.Fatalf("حکم %d، باید %d", d, base)
	}
	if rd, _, ps := s.p32Marks(mtr); rd != base || ps != base+1 {
		t.Fatalf("marks %d %d", rd-base, ps-base)
	}
	if !p32StickHold(s, mtr) {
		t.Fatal("stick روی لینک مرده نماند")
	}
	if rd, _, _ := mtr.marks(); rd != now {
		t.Fatal("حکم به گزینش لینک و اتصال‌های دیگر رسید")
	}
	for _, f := range []func(bool){func(b bool) { m.heavy = b }, func(b bool) { m.wantBulk = b }, func(b bool) { m.stN = map[bool]int{true: 2}[b] }} {
		f(true)
		if rd, _, _ := s.p32Marks(mtr); rd != now || p32StickHold(s, mtr) || s.p32TxDead(mtr) != 0 {
			t.Fatal("حکم به اتصال سنگین رسید")
		}
		f(false)
	}
	p32TxDeadOn.Store(false)
	if rd, _, _ := s.p32Marks(mtr); rd != now || p32StickHold(s, mtr) {
		t.Fatal("کلید خاموش اثر دارد")
	}
	p32TxDeadOn.Store(true)
	mtr.p32Ack.deadLook.Store(now - int64(p32DeadFresh) - ms)
	if mtr.p32TxDead() != 0 {
		t.Fatal("سند کهنه ماند")
	}
	la.acked++
	mtr.p32Ack.note(la, now+ms)
	if mtr.p32Ack.dead.Load() != 0 {
		// پیشرفت میان دو نگاه به نگاه پیشین نسبت داده می‌شود
		t.Fatal("پس از تأیید تاریک ماند")
	}
	// لینک سالمی که میان دو نگاه ۱٫۱ ثانیه‌ای پیش می‌رود هرگز تاریک نیست
	ok := &linkMeter{}
	for i := range int64(5) {
		ok.p32Ack.note(linkAck{srtt: 85 * time.Millisecond, acked: uint64(i), unacked: 3}, base+i*1100*ms)
		if ok.p32Ack.dead.Load() != 0 {
			t.Fatalf("نگاه %d: لینک در پیشرفت تاریک شد", i)
		}
	}
	slow := &linkMeter{}
	la = linkAck{srtt: 500 * time.Millisecond, acked: 1, unacked: 1}
	slow.p32Ack.note(la, base)
	slow.p32Ack.note(la, base+1400*ms)
	if slow.p32Ack.dead.Load() != 0 {
		t.Fatal("لینک کند پیش از 3*srtt تاریک شد")
	}
}

// ارتقا به دو زیراتصال در لحظهٔ قطع: پیام روی زیراتصال یگانه در راه است و لینکش همین حالا خوانده. پس از حکم
// بی تأیید بودن، پیام یک بار روی زیراتصال تازه می‌رود. کلید خاموش: هرگز.
func TestP32JoinInFlight(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, _ := l596WatchConn(t, true)
		l599Key(t, true)
		p32TxKeys(t, on)
		m.l480Old = nil
		m.primary.Store(a)
		l596Send(t, m)
		a.sent, a.q, a.qBytes = []sentRec{{c: a.q[0], t: time.Now(), sub: true}}, nil, 0
		b.q, b.qBytes = nil, 0
		now := ctrlNow()
		a.dcMtr.lastRd.Store(now)
		nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
		nw.dcMtr.lastRd.Store(now)
		m.mu.Lock()
		m.subs = []*msub{a, nw}
		m.l596Reg = false
		m.l599JoinLocked(nw, now)
		m.mu.Unlock()
		if m.l596Reg != on {
			t.Fatalf("on=%v: پاییده %v", on, m.l596Reg)
		}
		l596SilentHook.Store(nil)
		ms := int64(time.Millisecond)
		a.dcMtr.lastWr.Store(now)
		m.l596T = now - 1900*ms
		l596Tick(time.Now(), ctrlNow())
		if len(nw.q) != 0 || m.l596Reg != on {
			t.Fatalf("on=%v: پیش از حکم %d تکه، پاییده %v", on, len(nw.q), m.l596Reg)
		}
		a.dcMtr.p32Ack.dead.Store(now - 2000*ms)
		a.dcMtr.p32Ack.deadLook.Store(now)
		for range 3 {
			a.dcMtr.lastRd.Store(ctrlNow()) // خارج همچنان می‌فرستد
			l596Tick(time.Now(), ctrlNow())
		}
		if _, _, n := l477Offs(nw); on && n != 100 || !on && n != 0 {
			t.Fatalf("on=%v: %d بایت روی زیراتصال تازه", on, n)
		}
	}
}
