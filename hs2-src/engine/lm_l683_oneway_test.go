package engine

import (
	"testing"
	"time"
)

// l683Sim: دو مسیر با ۶ لینک که همه بایت در راه دارند؛ مسیر B همیشه سالم است.
type l683Sim struct {
	l664Sim
	sent []uint32
}

func newL683Sim(t *testing.T) *l683Sim {
	l671Keys(t)
	s := &l683Sim{l664Sim: *newL664Sim(), sent: make([]uint32, 12)}
	for range 10 {
		s.step(true, true, true)
	}
	return s
}

// step یک تیک ۱۰۰ms برای مسیر A: تأیید، خواندن، فرستادن. برمی‌گرداند چند لینک A نشان دارد و آیا «واپسین خواندن» کسی عقب رفت.
func (s *l683Sim) step(ack, rd, send bool) (marks int, aged bool) {
	s.now += int64(l671T)
	obs := make([]b399Obs, 12)
	raw := make([]int64, 12)
	for i, m := range s.mtr {
		b := i >= 6
		m.lastWr.Store(s.now)
		if ack || b {
			s.acked[i]++
		}
		if rd || b {
			m.lastRd.Store(s.now)
		}
		if send || b {
			s.sent[i]++
		}
		raw[i], _, _ = m.marks()
		obs[i] = b399Obs{path: map[bool]string{true: "B>k", false: "A>k"}[b], lastRd: raw[i]}
	}
	s.j.apply(obs, s.mtr, s.now, int64(300*time.Millisecond), func(i int) (time.Duration, uint64, uint32, uint32, bool, bool) {
		return 80 * time.Millisecond, s.acked[i], 1, s.sent[i], i < 6 && !ack, true
	})
	for i := range obs {
		aged = aged || obs[i].lastRd != raw[i]
	}
	if s.marked(6, 12) != 0 {
		panic("مسیر سالم نشان خورد")
	}
	return s.marked(0, 6), aged
}

// قطع دوسویه و خارج به ایران (برای ایران یکی‌اند: نه خواندن، نه تأیید): هیچ نشانی و هیچ عقب بردنی؛ کار قاعدهٔ خود b399 است.
func TestL683TwoWay(t *testing.T) {
	s := newL683Sim(t)
	p0, t0 := l664Paths.Load(), l683Two.Load()
	for k := range 100 {
		if n, aged := s.step(false, false, k%5 == 0); n != 0 || aged {
			t.Fatalf("تیک %d قطع دوسویه: %d نشان، عقب %v", k, n, aged)
		}
	}
	if l664Paths.Load() != p0 || l683Two.Load() == t0 {
		t.Fatalf("txstall %d، two %d", l664Paths.Load()-p0, l683Two.Load()-t0)
	}
}

// بازگشت قطع دوسویه: خارج می‌فرستد و لینک‌های ایران در RTO بلند چیزی نفرستاده‌اند: نشان نه. فرستادند و باز تأیید نیامد: ارسال به‌راستی مرده است.
func TestL683ReturnRTO(t *testing.T) {
	s := newL683Sim(t)
	for range 30 {
		s.step(false, false, false)
	}
	for k := range 50 {
		if n, aged := s.step(false, true, false); n != 0 || aged {
			t.Fatalf("تیک %d پس از بازگشت: %d نشان، عقب %v", k, n, aged)
		}
	}
	at := -1
	for k := range 10 {
		if n, _ := s.step(false, true, true); n == 6 {
			at = k
			break
		}
	}
	if at < 0 || at > 5 {
		t.Fatalf("ارسال مرده در تیک %d", at)
	}
}

// قطع ایران به خارج: نشان در نیم ثانیه؛ با ساکت شدن خارج (بی تأیید ایران) و پس از آن خواندن پراکنده می‌ماند؛ با تأیید پاک می‌شود.
func TestL683OneWay(t *testing.T) {
	s := newL683Sim(t)
	at := -1
	for k := range 10 {
		if n, aged := s.step(false, true, true); n == 6 && aged {
			at = k
			break
		}
	}
	if at < 0 || at > 4 {
		t.Fatalf("نشان در تیک %d", at)
	}
	for k := range 100 {
		if n, _ := s.step(false, k%25 == 24, false); n != 6 {
			t.Fatalf("تیک %d: %d نشان", k, n)
		}
	}
	s.step(true, true, true)
	if n, aged := s.step(true, true, true); n != 0 || aged {
		t.Fatalf("پس از بازگشت %d نشان، عقب %v", n, aged)
	}
}

// l683AnyFrom همان را می‌گوید که فهرست کامل l596ResendLocked: تکه‌ای در from یا پس از آن هست یا نه، در هر جای زیراتصال.
func TestL683AnyFrom(t *testing.T) {
	c := func(off uint64) *mchunk { return &mchunk{kind: mRecData, off: off, n: 10} }
	for k, s := range []*msub{{}, {sent: []sentRec{{c: c(10)}, {c: c(30)}}}, {q: []*mchunk{c(30), c(20)}}, {cur: c(30)}, {curMore: []*mchunk{c(5), c(30)}}} {
		for _, from := range []uint64{0, 10, 30, 31} {
			want := false
			for _, x := range subSeqChunks(s) {
				want = want || x.off >= from
			}
			if got := l683AnyFrom(s, from); got != want {
				t.Fatalf("زیراتصال %d از %d: %v، باید %v", k, from, got, want)
			}
		}
	}
}
