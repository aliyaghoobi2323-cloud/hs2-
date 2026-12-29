package engine

import (
	"slices"
	"testing"
	"time"
)

func l671Keys(t *testing.T) {
	old := l664Mark.Load()
	l664Mark.Store(true)
	t.Cleanup(func() { l664Mark.Store(old) })
}

func (s *l664Sim) marked(from, to int) (n int) {
	for _, m := range s.mtr[from:to] {
		if m.l664At.Load() != 0 {
			n++
		}
	}
	return
}

// l671Step: یک تیک با وضع دلخواه هر لینک: ack[i] تأیید گرفت؛ همه می‌خوانند و می‌نویسند.
func (s *l664Sim) l671Step(d time.Duration, ack func(i int) bool, idle ...int) []b399Obs {
	s.now += int64(d)
	obs := make([]b399Obs, len(s.mtr))
	for i, m := range s.mtr {
		m.lastWr.Store(s.now)
		m.lastRd.Store(s.now)
		if ack(i) {
			s.acked[i]++
		}
		rd, _, _ := m.marks()
		obs[i] = b399Obs{path: map[bool]string{true: "A>k", false: "B>k"}[i < 6], lastRd: rd}
	}
	s.j.apply(obs, s.mtr, s.now, int64(300*time.Millisecond), func(i int) (time.Duration, uint64, uint32, uint32, bool, bool) {
		if slices.Contains(idle, i) && !ack(i) {
			return 80 * time.Millisecond, s.acked[i], 0, 0, false, true
		}
		return 80 * time.Millisecond, s.acked[i], 1, 0, !ack(i), true
	})
	return obs
}

const l671T = 100 * time.Millisecond

// پروسه ۸۰۰ms ایستاد و هیچ لینکی در این میان تأیید نگرفت: هیچ مسیری نشان نمی‌خورد و عقب برده نمی‌شود.
func TestL671LateTick(t *testing.T) {
	l671Keys(t)
	s := newL664Sim()
	all, none := func(int) bool { return true }, func(int) bool { return false }
	for range 10 {
		s.l671Step(l671T, all)
	}
	n0 := l671Late.Load()
	for i, o := range s.l671Step(800*time.Millisecond, none) {
		if o.lastRd != s.now {
			t.Fatalf("لینک %d پس از تیک دیررس عقب برده شد", i)
		}
	}
	if n := s.marked(0, 12); n != 0 || l671Late.Load() != n0+1 {
		t.Fatalf("نشان %d، late %d", n, l671Late.Load()-n0)
	}
}

// هیچ مسیری تأیید نمی‌گیرد: نشان تازه نمی‌نشیند؛ نشان مسیری که از پیش مرده می‌ماند.
func TestL671MarkNeedsHealthy(t *testing.T) {
	l671Keys(t)
	s := newL664Sim()
	for range 10 {
		s.l671Step(l671T, func(int) bool { return true })
	}
	for range 10 {
		s.l671Step(l671T, func(i int) bool { return i >= 6 })
	}
	if a, b := s.marked(0, 6), s.marked(6, 12); a != 6 || b != 0 {
		t.Fatalf("قطع مسیر A: نشان A %d، B %d", a, b)
	}
	for range 10 {
		s.l671Step(l671T, func(int) bool { return false })
	}
	if a, b := s.marked(0, 6), s.marked(6, 12); a != 6 || b != 0 {
		t.Fatalf("بی مسیر سالم: نشان A %d، B %d", a, b)
	}
}

// مسیر برگشت، دو لینک هنوز در RTO بلندند و دیگران هر ۵۰۰ms یک نوشتهٔ تأییدشده دارند و میانش بیکارند: مسیر دوباره نشان نمی‌خورد. قطع تازه همچنان دیده می‌شود.
func TestL671Zombie(t *testing.T) {
	l671Keys(t)
	s := newL664Sim()
	for range 10 {
		s.l671Step(l671T, func(int) bool { return true })
	}
	for range 40 {
		s.l671Step(l671T, func(i int) bool { return i >= 6 })
	}
	if n := s.marked(0, 6); n != 6 {
		t.Fatalf("قطع: %d نشان", n)
	}
	for k := range 40 {
		s.l671Step(l671T, func(i int) bool { return i >= 6 || i >= 2 && k%5 == 0 }, 2, 3, 4, 5)
		if n := s.marked(0, 6); n != 0 {
			t.Fatalf("تیک %d پس از بازگشت: %d نشان", k, n)
		}
	}
	for range 6 {
		s.l671Step(l671T, func(i int) bool { return i >= 6 })
	}
	if n := s.marked(0, 6); n != 6 {
		t.Fatalf("قطع دوم: %d نشان", n)
	}
}
