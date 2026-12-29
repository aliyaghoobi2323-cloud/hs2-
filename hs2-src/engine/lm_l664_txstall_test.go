package engine

import (
	"testing"
	"time"
)

// l664Sim: دو مسیر با ۶ لینک؛ هر تیک ۱۰۰ms. fwd: ایران به خارج روی A کار می‌کند؛ rx: ایران روی A می‌خواند.
type l664Sim struct {
	now     int64
	mtr     []*linkMeter
	acked   []uint64
	backoff []uint8
	j       l664Judge
	prev    map[string]time.Time
	calls   int
	rto     bool // هسته RTO را نشان می‌دهد؛ نه: تنها کهنگی بیش از srtt+X
}

func newL664Sim() *l664Sim {
	s := &l664Sim{now: int64(100 * time.Second), prev: map[string]time.Time{}}
	for range 12 {
		s.mtr = append(s.mtr, &linkMeter{})
	}
	s.acked, s.backoff = make([]uint64, 12), make([]uint8, 12)
	return s
}

func (s *l664Sim) tick(key, fwd, rx, write bool) bool {
	s.now += int64(100 * time.Millisecond)
	obs := make([]b399Obs, 12)
	for i, m := range s.mtr {
		up, down := i >= 6 || fwd, i >= 6 || rx
		if write || i >= 6 {
			m.lastWr.Store(s.now)
		}
		if up {
			s.acked[i] += 100
			s.backoff[i] = 0
		} else {
			s.backoff[i] = 2
		}
		if down {
			m.lastRd.Store(s.now)
			m.pendSince.Store(s.now)
		}
		obs[i] = b399Obs{path: map[bool]string{true: "A>k", false: "B>k"}[i < 6], lastRd: m.lastRd.Load(), pendSn: m.pendSince.Load()}
	}
	if key {
		s.j.apply(obs, s.mtr, s.now, int64(300*time.Millisecond), func(i int) (time.Duration, uint64, uint32, uint32, bool, bool) {
			s.calls++
			return 80 * time.Millisecond, s.acked[i], 1, 0, s.backoff[i] > 0 && s.rto, true
		})
	}
	st, _ := b399Judge(obs, s.now, int64(300*time.Millisecond), s.prev, 0, nil)
	clear(s.prev)
	for p := range st {
		s.prev[p] = time.Time{}
	}
	_, a := st["A>k"]
	if _, b := st["B>k"]; b {
		panic("the healthy path was marked")
	}
	return a
}

// قطع ایران به خارج، خارج همچنان می‌فرستد: بی کلید هرگز نشان نمی‌خورد، با کلید در نیم ثانیه؛ تا بازگشت می‌ماند حتی بی نوشتهٔ تازه؛ با نخستین تأیید پاک می‌شود.
func TestL664TxStall(t *testing.T) {
	for _, c := range [][2]bool{{false, true}, {true, true}, {true, false}} {
		key := c[0]
		s := newL664Sim()
		s.rto = c[1]
		for range 10 {
			if s.tick(key, true, true, true) {
				t.Fatal("marked while healthy")
			}
		}
		at := -1
		for i := range 100 {
			m := s.tick(key, false, true, i < 20)
			if m && at < 0 {
				at = i
			}
			if at >= 0 && !m {
				t.Fatalf("key %v: cleared at tick %d of the cut", key, i)
			}
		}
		if !key {
			if at >= 0 {
				t.Fatal("key off: marked")
			}
			continue
		}
		if at < 0 || at > 5 {
			t.Fatalf("marked at tick %d", at)
		}
		s.tick(key, true, true, true)
		if s.tick(key, true, true, true) {
			t.Fatal("still marked after the return")
		}
	}
}

// سالم: یک لینک تنها در backoff (باقی تأیید می‌گیرند) سند نیست؛ مسیر بی نوشته خوانده نمی‌شود؛ شمار خواندن سقف دارد.
func TestL664TxOneLink(t *testing.T) {
	s := newL664Sim()
	for range 30 {
		s.tick(true, true, true, true)
	}
	obs := []b399Obs{{path: "A>k", lastRd: s.now}, {path: "A>k", lastRd: s.now}, {path: "A>k", lastRd: s.now}}
	ack := uint64(0)
	for range 20 {
		s.now += int64(100 * time.Millisecond)
		ack++
		for i := range obs {
			obs[i].lastRd = s.now
			s.mtr[i].lastWr.Store(s.now)
		}
		s.j.apply(obs, s.mtr, s.now, int64(300*time.Millisecond), func(i int) (time.Duration, uint64, uint32, uint32, bool, bool) {
			if i == 0 {
				return 0, ack, 1, 0, false, true
			}
			return 0, 7, 1, 0, true, true // دو لینک مانده در backoff
		})
		for i, o := range obs {
			if o.lastRd != s.now {
				t.Fatalf("link %d of a path with ack progress was aged", i)
			}
		}
	}
	many := make([]*linkMeter, 100)
	mo := make([]b399Obs, 100)
	for i := range many {
		many[i] = &linkMeter{}
		many[i].lastWr.Store(s.now)
		mo[i] = b399Obs{path: "A>k", lastRd: s.now}
	}
	n := 0
	(&l664Judge{}).apply(mo, many, s.now, 1, func(int) (time.Duration, uint64, uint32, uint32, bool, bool) { n++; return 0, 1, 0, 0, false, true })
	if n != l664Per {
		t.Fatalf("%d reads, cap %d", n, l664Per)
	}
	n = 0
	(&l664Judge{}).apply(mo, many, s.now+2*b399Live, 1, func(int) (time.Duration, uint64, uint32, uint32, bool, bool) { n++; return 0, 1, 0, 0, false, true })
	if n != 0 {
		t.Fatalf("%d reads of links that wrote nothing", n)
	}
}

// TXMARK: لینکی که خارج روی آن همچنان می‌فرستد ولی ارسال ایران مرده، برای نگهبان‌های اتصال ساکت است؛ بی کلید نه؛ با بازگشت پاک می‌شود.
func TestL664TxMark(t *testing.T) {
	for _, on := range []bool{false, true} {
		old := l664Mark.Load()
		l664Mark.Store(on)
		t.Cleanup(func() { l664Mark.Store(old) })
		s := newL664Sim()
		s.rto = true
		for range 10 {
			s.tick(true, true, true, true)
		}
		cut := s.now
		for range 30 {
			s.tick(true, false, true, true)
		}
		sub := &msub{dcMtr: s.mtr[0]}
		s.mtr[0].lastRd.Store(s.now - 1) // خواندن همین حالا، سپس یک نوشته
		if got := l596Silent(sub, s.now); got != on {
			t.Fatalf("mark %v: silent %v", on, got)
		}
		if rd, wr, ps := s.mtr[0].marks(); on && (rd > cut || wr <= rd || ps <= rd) {
			t.Fatalf("marks rd %d wr %d ps %d, cut %d", rd, wr, ps, cut)
		}
		if l596Silent(&msub{dcMtr: s.mtr[6]}, s.now) {
			t.Fatal("a link of the healthy path is silent")
		}
		s.tick(true, true, true, true)
		s.tick(true, true, true, true)
		if s.mtr[0].l664At.Load() != 0 {
			t.Fatal("the mark outlived the return")
		}
	}
}
