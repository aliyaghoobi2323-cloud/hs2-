package engine

import (
	"math/rand"
	"testing"
	"time"
)

// l683Fresh: آنچه l596ResendLocked بی بیرون‌روی زودهنگام برای b می‌ساخت.
func l683Fresh(m *mConn, s, b *msub, from uint64, now time.Time) (n int) {
	for _, c := range m.cs223SkipDelivered(fx212SkipHeld(b270SeqChunks(s, now), b), b) {
		if c.off >= from {
			n++
		}
	}
	return
}

// بیرون‌روی زودهنگام هیچ تکه‌ای را جا نمی‌گذارد: هرگاه صافی‌های l596ResendLocked چیزی برای فرستادن بدهند l683AnyFrom درست است.
// هر جای زیراتصال (sent، q، cur، curMore) جدا، داده و FIN بی‌طول؛ درست در from هم.
func TestL683AnyFromEachPlace(t *testing.T) {
	now := time.Now()
	for _, kind := range []byte{mRecData, mRecFin} {
		for place := range 4 {
			m, _, b := l477Conn(true)
			s := &msub{m: m, idx: 2}
			c := cs223Chunk(500, 100)
			if c.kind = kind; kind == mRecFin {
				c.n = 0
			}
			switch place {
			case 0:
				s.sent = []sentRec{{c: c, t: now}}
			case 1:
				s.q = []*mchunk{c}
			case 2:
				s.cur = c
			case 3:
				s.curMore = []*mchunk{c}
			}
			for _, from := range []uint64{0, 500, 501} {
				want := from <= 500
				if n := l683Fresh(m, s, b, from, now); (n > 0) != want {
					t.Fatalf("گونه %d جا %d از %d: فهرست کامل %d تکه", kind, place, from, n)
				}
				if got := l683AnyFrom(s, from); got != want {
					t.Fatalf("گونه %d جا %d از %d: %v", kind, place, from, got)
				}
			}
		}
	}
}

// همان با هزاران حالت تصادفی: تکه‌های مشترک با b، رسیده به b، کهنه‌تر از b270Recent، FIN و رکوردهای بی‌ترتیب (seq نیستند).
func TestL683AnyFromRandom(t *testing.T) {
	rng, now := rand.New(rand.NewSource(683)), time.Now()
	yes, no := 0, 0
	for k := range 20000 {
		m, _, b := l477Conn(k%2 == 0)
		s := &msub{m: m, idx: 2}
		b.missEnd = uint64(rng.Intn(12)) * 100
		off := uint64(0)
		for range rng.Intn(6) {
			c := cs223Chunk(off, 100)
			off += 100
			switch rng.Intn(8) {
			case 0:
				c.kind, c.n = mRecFin, 0
			case 1:
				c.kind = mRecRst
			}
			seq := c.seq()
			switch p := rng.Intn(4); {
			case p == 0 && seq:
				s.sent = append(s.sent, sentRec{c: c, t: now.Add(-time.Duration(rng.Intn(2)) * 2 * b270Recent)})
			case p == 2 && s.cur == nil:
				s.cur = c
			case p == 3:
				s.curMore = append(s.curMore, c)
			default:
				s.q = append(s.q, c)
			}
			if seq && rng.Intn(4) == 0 {
				b.q = append(b.q, c)
			}
		}
		from := uint64(rng.Intn(7)) * 100
		any := l683AnyFrom(s, from)
		if n := l683Fresh(m, s, b, from, now); n > 0 && !any {
			t.Fatalf("حالت %d: %d تکه از %d جا می‌ماند", k, n, from)
		} else if n > 0 {
			yes++
		} else if !any {
			no++
		}
	}
	if yes < 1000 || no < 1000 {
		t.Fatalf("حالت‌ها کم‌اند: %d با تکه، %d بیرون‌روی", yes, no)
	}
}
