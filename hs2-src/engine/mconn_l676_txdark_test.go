package engine

import (
	"testing"
	"time"
)

// l676Conn: خارج، دو زیراتصال روی لینک‌های a و b که همین دم از ایران خوانده‌اند (قطع تنها خارج->ایران) و پاسخ ۱۰۰ بایتی روی هر دو نوشته شده.
func l676Conn(t *testing.T, on bool) (m *mConn, a, b *msub) {
	t.Helper()
	l477Setup(t)
	l477SilForHook.Store(nil) // قاعده‌های راستین سکوت
	l480Keys(t, true, false)
	l596Key(t, true)
	od, ok := darkcallOn.Load(), l676On.Load()
	darkcallOn.Store(true)
	l676On.Store(on)
	holdDarkcallLoop(t)
	m, a, b = l477Conn(false)
	a.sent, b.missEnd = nil, 0
	a.dcMtr, b.dcMtr = &linkMeter{}, &linkMeter{}
	t.Cleanup(func() {
		darkcallOn.Store(od)
		l676On.Store(ok)
		l676Stat.susp.Store(0)
		if m.l596Reg {
			l596Conns.Delete(m)
			l596N.Add(-1)
		}
	})
	l596Send(t, m)
	for _, s := range []*msub{a, b} {
		if len(s.q) != 1 {
			t.Fatalf("sub %d holds %d copies, want 1", s.idx, len(s.q))
		}
		l676Written(s)
		l676Read(s)
	}
	return
}

func l676Written(s *msub) {
	for _, c := range s.q {
		s.sent = append(s.sent, sentRec{c: c, t: time.Now()})
	}
	s.q, s.qBytes = nil, 0
	s.dcMtr.lastWr.Store(ctrlNow())
}

func l676Read(s *msub) { s.dcMtr.lastRd.Store(ctrlNow()) }

func l676Join(m *mConn) *msub {
	nw := &msub{m: m, idx: 2, missEnd: m.sendOff, dcMtr: &linkMeter{}}
	l676Read(nw)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs = append(m.subs, nw)
	m.l477TailResLocked(nw, time.Now(), ctrlNow())
	m.l599JoinLocked(nw, ctrlNow())
	m.l676WatchLocked()
	return nw
}

func l676Dark(ss ...*msub) {
	for _, s := range ss {
		s.dcMtr.lastWr.Store(ctrlNow() - int64(1900*time.Millisecond))
		s.dcMtr.l664At.Store(ctrlNow() - int64(2*time.Second))
	}
}

// ردپای kK1305: زیراتصال تازه پیش از نشان می‌پیوندد، دو لینک کهنه همچنان می‌خوانند. با کلید پاسخ یک بار به زیراتصال زنده می‌رود و اصلی جابه‌جا
// می‌شود؛ پاسخ بعدی تنها روی زنده؛ بی کلید هیچ‌گاه.
func TestL676ReplyLeavesDeadSend(t *testing.T) {
	p32TxKeys(t, false)
	for _, on := range []bool{false, true} {
		m, a, b := l676Conn(t, on)
		if on {
			l676Stat.susp.Store(2)
		}
		nw := l676Join(m)
		if len(nw.q) != 0 || m.l596Reg != on {
			t.Fatalf("key %v: at the join %d chunks, watched %v", on, len(nw.q), m.l596Reg)
		}
		if on {
			l676Dark(a, b)
		}
		for i := 0; i < 4; i++ {
			l676Read(a)
			l676Read(b)
			l676Read(nw)
			l596Tick(time.Now(), ctrlNow())
		}
		if len(a.q)+len(b.q) != 0 {
			t.Fatalf("key %v: the reply went to a dead link again", on)
		}
		lo, hi, n := l477Offs(nw)
		if !on {
			if n != 0 {
				t.Fatalf("key off: %d bytes moved", n)
			}
			continue
		}
		if n != 100 || lo != 30000 || hi != 30100 || m.primary.Load() != nw {
			t.Fatalf("%d bytes [%d,%d), primary moved %v", n, lo, hi, m.primary.Load() == nw)
		}
		// تأیید دیررس نسخهٔ نخست: نشان می‌رود، هیچ بایتی دوباره نمی‌رود
		l676Written(nw)
		a.dcMtr.l664At.Store(0)
		b.dcMtr.l664At.Store(0)
		for i := 0; i < 3; i++ {
			l676Read(nw)
			l596Tick(time.Now(), ctrlNow())
		}
		if len(a.q)+len(b.q)+len(nw.q) != 0 {
			t.Fatal("bytes sent again after the late ACK")
		}
	}
}

// چسب l480: خواندن لینک نشان‌دار پایان چسب نیست؛ پاک شدن نشان هست.
func TestL676StickHolds(t *testing.T) {
	m, a, b := l676Conn(t, true)
	oh := l480Hold
	l480Hold = 0
	t.Cleanup(func() { l480Hold = oh })
	m.mu.Lock()
	defer m.mu.Unlock()
	m.l480ArmLocked(a, b)
	l676Dark(a)
	time.Sleep(time.Millisecond)
	l676Read(a)
	if m.l480SkipSubLocked() != a {
		t.Fatal("stick ended by a read on a link whose sends are dead")
	}
	a.dcMtr.l664At.Store(0)
	if m.l480SkipSubLocked() != nil {
		t.Fatal("stick held after the mark went")
	}
}

func l676Steps(s *l676St, t0 *int64, n int, f func(i int) tcpStat) (marked int) {
	for i := 0; i < n; i++ {
		*t0 += int64(l676Tick)
		s.step(f(i), *t0)
		if s.mark {
			marked++
		}
	}
	return
}

// سند: بیکار، پیشرونده، بی RTO و ایست کوتاه هرگز؛ RTO و ایست آری؛ یک تأیید تنها نشان را برنمی‌دارد.
func TestL676Evidence(t *testing.T) {
	st := func(acked uint64, un uint32, bo uint8) tcpStat {
		return tcpStat{bytesAcked: acked, unacked: un, backoff: bo, rttUs: 80000}
	}
	for _, c := range []struct {
		what string
		f    func(i int) tcpStat
	}{
		{"idle", func(int) tcpStat { return st(5, 0, 0) }},
		{"moving", func(i int) tcpStat { return st(uint64(i), 9, 1) }},
		{"slow ACK, no RTO", func(i int) tcpStat { return st(uint64(i/9), 9, 0) }},
		{"one RTO each 300 ms", func(i int) tcpStat { return st(uint64(i/3), 9, 1) }},
		{"zero window probe", func(int) tcpStat { return st(5, 0, 4) }},
	} {
		s, now := &l676St{}, int64(1)
		if n := l676Steps(s, &now, 40, c.f); n != 0 {
			t.Fatalf("%s: marked in %d ticks", c.what, n)
		}
	}
	s, now := &l676St{}, int64(1)
	if n := l676Steps(s, &now, 10, func(int) tcpStat { return st(5, 9, 2) }); n != 6 {
		t.Fatalf("dead: %d marked ticks of 10, want 6 (from 400 ms)", n)
	}
	if l676Steps(s, &now, 1, func(int) tcpStat { return st(6, 9, 2) }); !s.mark {
		t.Fatal("one late ACK cleared the mark")
	}
	if l676Steps(s, &now, 1, func(int) tcpStat { return st(7, 9, 0) }); s.mark {
		t.Fatal("two ticks of progress did not clear the mark")
	}
}

// تیک دیررس ایست لینک نیست؛ بسته شدن لینک نشان و شمار را برمی‌دارد.
func TestL676PassLateAndClose(t *testing.T) {
	mtr := &linkMeter{}
	s := &l676St{}
	l676Mu.Lock()
	l676Lks[mtr] = s
	l676Mu.Unlock()
	defer func() { l676Mu.Lock(); delete(l676Lks, mtr); l676Mu.Unlock(); l676Stat.susp.Store(0) }()
	rd := func(*linkMeter) (tcpStat, bool) {
		return tcpStat{bytesAcked: 5, unacked: 3, backoff: 1, rttUs: 1000}, true
	}
	now, tick := int64(1), int64(l676Tick)
	l676Pass(now, tick, rd)
	now += int64(3 * time.Second)
	if l676Pass(now, int64(3*time.Second), rd); mtr.l664At.Load() != 0 {
		t.Fatal("a starved loop marked the link")
	}
	n := l676Stat.now.Load()
	for i := 0; i < 5; i++ {
		now += tick
		l676Pass(now, tick, rd)
	}
	if mtr.l664At.Load() == 0 || l676Stat.now.Load() != n+1 || l676Stat.susp.Load() != 1 {
		t.Fatal("a dead link was not marked once")
	}
	l676Mu.Lock()
	l676Set(mtr, s, false)
	l676Mu.Unlock()
	if mtr.l664At.Load() != 0 || l676Stat.now.Load() != n {
		t.Fatal("mark left after the close")
	}
}

// بی RTO (RTO بلند پس از جهش تأخیر): یک ثانیه ایست نشان می‌خواهد، و ۳ برابر srtt اگر بلندتر است.
func TestL676LongRTO(t *testing.T) {
	for _, c := range []struct {
		rtt  uint32
		want int
	}{{80000, 11}, {600000, 3}} {
		s, now := &l676St{}, int64(1)
		if n := l676Steps(s, &now, 21, func(int) tcpStat { return tcpStat{bytesAcked: 5, unacked: 9, rttUs: c.rtt} }); n != c.want {
			t.Fatalf("rtt %d: marked in %d of 21 ticks, want %d", c.rtt, n, c.want)
		}
	}
}

// اتصال تا روشن شدن حکم لینک ایستاده در فهرست می‌ماند؛ لینک سالم نه.
func TestL676WatchWaitsForVerdict(t *testing.T) {
	p32TxKeys(t, false) // l596Calm alone
	m, a, _ := l676Conn(t, true)
	l676Stat.susp.Store(1)
	nw := l676Join(m)
	for _, sus := range []bool{true, false} {
		a.dcMtr.l676Sus.Store(sus)
		for _, s := range m.subs {
			l676Read(s)
		}
		m.l596T = ctrlNow() - int64(2*l596Calm)
		m.mu.Lock()
		on := m.l596VisitLocked(time.Now(), ctrlNow())
		m.mu.Unlock()
		if on != sus {
			t.Fatalf("suspect %v: stays %v", sus, on)
		}
	}
	if len(nw.q) != 0 {
		t.Fatal("moved with no mark")
	}
}

// جاروی سن: لینکی که می‌خواند ولی تأیید نمی‌گیرد سند رسیدن نیست؛ ایران و کلید خاموش مانند پیش.
func TestL676ProofIsAckNotRead(t *testing.T) {
	for _, c := range []struct{ on, iran, old bool }{{true, false, true}, {false, false, false}, {true, true, false}} {
		_, a, _ := l676Conn(t, c.on)
		a.m.iran = c.iran
		a.dcMtr.l676At.Store(ctrlNow() - int64(2*time.Second))
		l676Read(a)
		if d, ok := l613RdAge(a); !ok || (d >= 2*time.Second) != c.old {
			t.Fatalf("%+v: age %v %v", c, d, ok)
		}
		a.m.iran = false
	}
}

// l678: تأییدهای دسته‌ای هر ۲۵۰ms (RTT بلند) هم نشان را برمی‌دارند؛ یک تأیید و سپس ایست نه.
func TestL678MarkClearsOnBunchedAcks(t *testing.T) {
	dead := func(int) tcpStat { return tcpStat{bytesAcked: 5, unacked: 9, backoff: 2, rttUs: 80000} }
	s, now := &l676St{}, int64(1)
	if l676Steps(s, &now, 20, dead); !s.mark {
		t.Fatal("dead link not marked")
	}
	if l676Steps(s, &now, 7, func(i int) tcpStat { return tcpStat{bytesAcked: 6 + uint64(i/3), unacked: 9, rttUs: 250000} }); s.mark {
		t.Fatal("progress every 300 ms left the mark on")
	}
	s, now = &l676St{}, int64(1)
	l676Steps(s, &now, 20, dead)
	for k := uint64(1); k <= 5; k++ {
		if l676Steps(s, &now, 6, func(int) tcpStat { return tcpStat{bytesAcked: 5 + k, unacked: 9, backoff: 2, rttUs: 80000} }); !s.mark {
			t.Fatal("a lone ACK then a stall cleared the mark")
		}
	}
}
