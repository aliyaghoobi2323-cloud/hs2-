package engine

import (
	"testing"
	"time"
)

func p32AckKey(t *testing.T, on bool) {
	t.Helper()
	o := p32AckProof.Load()
	t.Cleanup(func() { p32AckProof.Store(o) })
	p32AckProof.Store(on)
}

// قطع یک‌سویه: درخواست ۱٫۵ ثانیه پیش روی دو لینک رفت، هر دو همین حالا خوانده‌اند ولی تأییدی نیامده. جارو نباید
// هرسش کند و زیراتصال تازه باید آن را یک بار بگیرد. کلید خاموش: هرس و گیر.
func TestP32OneWayRequestOnJoin(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		l599Key(t, true)
		l613Key(t, true)
		p32AckKey(t, on)
		m.l480Old = nil
		m.primary.Store(a)
		l596Send(t, m)
		now, nowc := time.Now(), ctrlNow()
		for _, s := range []*msub{a, b} {
			s.sent, s.q, s.qBytes = []sentRec{{c: s.q[0], t: now.Add(-1500 * time.Millisecond), sub: true}}, nil, 0
			s.lastRecv.Store(monoNano(now))
			s.dcMtr.lastRd.Store(nowc)
			s.dcMtr.p32Ack = p32AckMark{acked: 1000, look: nowc - int64(20*time.Millisecond), at: nowc - int64(1600*time.Millisecond)}
		}
		m.keptBytes = 200
		held := p32AckHeldN.Load()
		m.mu.Lock()
		m.subAgeTrimLookLocked(now, true, func(*msub) (linkAck, bool) {
			return linkAck{srtt: 85 * time.Millisecond, acked: 1000, unacked: 17}, true
		})
		m.mu.Unlock()
		if want := map[bool]int{false: 0, true: 1}[on]; len(a.sent) != want || len(b.sent) != want {
			t.Fatalf("on=%v: %d و %d تکه ماند، باید %d", on, len(a.sent), len(b.sent), want)
		}
		if got := p32AckHeldN.Load() - held; on && got != 2 || !on && got != 0 {
			t.Fatalf("on=%v: شمارنده %d", on, got)
		}
		nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
		nw.dcMtr.lastRd.Store(ctrlNow())
		dark[a], dark[b] = true, true
		m.mu.Lock()
		m.subs = append(m.subs, nw)
		m.l599JoinLocked(nw, ctrlNow())
		m.mu.Unlock()
		for i := 0; i < 3; i++ {
			l596Tick(time.Now(), ctrlNow())
		}
		if _, _, n := l477Offs(nw); on && n != 100 || !on && n != 0 {
			t.Fatalf("on=%v: %d بایت روی زیراتصال تازه", on, n)
		}
	}
}

// تأیید تازه، یا هیچ بایت بی‌پاسخ: هرس همان است که بود.
func TestP32HealthyTrim(t *testing.T) {
	for _, la := range []linkAck{{srtt: 85 * time.Millisecond, acked: 1001, unacked: 17}, {srtt: 85 * time.Millisecond, acked: 1000}} {
		m, _, a, _ := l596WatchConn(t, true)
		l613Key(t, true)
		p32AckKey(t, true)
		l596Send(t, m)
		now, nowc := time.Now(), ctrlNow()
		a.sent, a.q, a.qBytes = []sentRec{{c: a.q[0], t: now.Add(-1500 * time.Millisecond), sub: true}}, nil, 0
		a.lastRecv.Store(monoNano(now))
		a.dcMtr.lastRd.Store(nowc)
		a.dcMtr.p32Ack = p32AckMark{acked: 1000, look: nowc - int64(20*time.Millisecond), at: nowc - int64(1600*time.Millisecond)}
		m.keptBytes = 100
		m.mu.Lock()
		m.subAgeTrimLookLocked(now, true, func(*msub) (linkAck, bool) { return la, true })
		m.mu.Unlock()
		if len(a.sent) != 0 {
			t.Errorf("%+v: تکهٔ رسیده ماند", la)
		}
	}
}

// پیشرفتی که میان دو نگاه دیده شد سند تا نگاه نخست است؛ نگاه نخست سابقه ندارد.
func TestP32AckMark(t *testing.T) {
	var k p32AckMark
	ms := int64(time.Millisecond)
	for i, c := range []struct {
		acked   uint64
		unacked uint32
		at      int64
		want    time.Duration
	}{{10, 3, 5000, 0}, {10, 3, 6000, 1000}, {20, 3, 7000, 1000}, {20, 3, 8000, 2000}, {20, 0, 9000, 0}, {20, 2, 9500, 500}, {30, 2, 9600, 100}} {
		if d := k.note(linkAck{acked: c.acked, unacked: c.unacked}, c.at*ms); d != c.want*time.Millisecond {
			t.Errorf("نگاه %d: %v، باید %v", i, d, c.want*time.Millisecond)
		}
	}
}
