package engine

import (
	"testing"
	"time"
)

func l607Setup(t *testing.T, on bool) map[*msub][2]bool {
	o, q := l607On.Load(), l607NotSent
	st := l604Setup(t, true)
	l607On.Store(on)
	l607All.n.Store(0)
	t.Cleanup(func() { l607On.Store(o); l607NotSent = q })
	return st
}

// l607Drain: نویسندهٔ b صفش را می‌نویسد؛ بازه‌های نوشته، به ترتیب.
func l607Drain(b *msub) (out [][2]uint64) {
	for _, c := range b.q {
		out = append(out, [2]uint64{c.off, c.off + uint64(c.n)})
		b.qBytes -= c.qsize()
		c.unref()
	}
	b.q = nil
	return
}

// ۲ مگابایت روی زیراتصال تاریک: خاموش یک‌جا، روشن تکه‌های حداکثر l607Piece، هر
// بایت درست یک بار و به ترتیب؛ تکهٔ تازه تا وقتی پیشین در صف است نمی‌آید.
func TestL607Pieces(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l607Setup(t, on)
		m, a, b := l604Conn(st)
		l604Write(m, a, 1400) // ۲۰۰۰ تکهٔ ۱۰۰۰ بایتی
		now, next, most, visits := time.Now(), uint64(0), 0, 0
		for next < 2000000 && visits < 100 {
			visits++
			l607All.n.Store(0) // پنجرهٔ تازه
			m.l595VisitLocked(now, 0)
			_, _, n := l477Offs(b)
			most = max(most, n)
			m.l595VisitLocked(now, 0)
			if _, _, n2 := l477Offs(b); n2 != n {
				t.Fatalf("on=%v: %d B more while the piece is queued", on, n2-n)
			}
			for _, r := range l607Drain(b) {
				if r[0] != next {
					t.Fatalf("on=%v: got %d, want %d", on, r[0], next)
				}
				next = r[1]
			}
		}
		if next != 2000000 || on && (most > l607Piece || visits < 8) || !on && visits != 1 {
			t.Fatalf("on=%v: to %d in %d visits, largest %d", on, next, visits, most)
		}
		l595Release(m)
	}
}

// دادهٔ تازهٔ خود اتصال در صف مقصد جلوی تکهٔ بعدی را نمی‌گیرد (وگرنه حفره می‌ماند).
func TestL607NewDataNoStarve(t *testing.T) {
	st := l607Setup(t, true)
	m, _, b := l604Conn(st)
	m.l595VisitLocked(time.Now(), 0)
	l607Drain(b)
	c := cs223Chunk(m.sendOff, 1000)
	m.sendOff += 1000
	b.q, b.qBytes = append(b.q, c), b.qBytes+c.qsize()
	l607All.n.Store(0)
	m.l595VisitLocked(time.Now(), 0)
	if b.q[0].off == c.off {
		t.Fatal("the next piece waits behind new data")
	}
	l595Release(m)
}

// لینک پر: صبر، ولی نه بیش از l607HoldMax؛ بودجهٔ کل: صبر.
func TestL607HoldAndBudget(t *testing.T) {
	st := l607Setup(t, true)
	m, _, b := l604Conn(st)
	l607NotSent = func(*msub) int { return l607Queued + 1 }
	now := time.Now()
	m.l595VisitLocked(now, 0)
	m.l595VisitLocked(now.Add(l607HoldMax/2), 0)
	if len(b.q) != 0 {
		t.Fatal("sent on a full link")
	}
	l607All.win.Store(monoNano(now.Add(l607HoldMax)) / l607Win)
	l607All.n.Store(l607Proc)
	m.l595VisitLocked(now.Add(l607HoldMax), 0)
	if len(b.q) != 0 {
		t.Fatal("sent over the process budget")
	}
	l607All.n.Store(0)
	m.l595VisitLocked(now.Add(l607HoldMax), 0)
	if len(b.q) == 0 {
		t.Fatal("held for ever")
	}
	l595Release(m)
	var lb l607Bucket
	if lb.room(5, 10) != 10 {
		t.Fatal("room")
	}
	lb.n.Add(8)
	if lb.room(6, 10) != 2 || lb.room(6+l607Win, 10) != 10 {
		t.Fatal("window")
	}
}

// ایران (بارگذاری l595) همان می‌ماند.
func TestL607UploadUnchanged(t *testing.T) {
	st := l607Setup(t, true)
	m, a, b := l595Conn()
	st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
	m.l595VisitLocked(time.Now(), 0)
	if _, _, n := l477Offs(b); n != 600000 {
		t.Fatalf("upload gave %d B", n)
	}
	l595Release(m)
}
