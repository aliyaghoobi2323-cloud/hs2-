package engine

import (
	"testing"
	"time"
)

// اصلی (0) قطع شده ولی هنوز DARK نیست، 1 زنده است و 2 نیم‌مرده: تکه‌های 2 باید
// روی 1 بروند. اگر اصلی میانهٔ کار کهنه شد، آنچه به آن داده شده بود به 1 هم می‌رسد.
func TestL608ResendToFreshSub(t *testing.T) {
	for _, c := range []struct {
		name              string
		on, late, noFresh bool
	}{{name: "off"}, {name: "on", on: true}, {name: "off late", late: true}, {name: "on late", on: true, late: true}, {name: "on no fresh", on: true, noFresh: true}} {
		t.Run(c.name, func(t *testing.T) {
			cs223Keys(t)
			setL612(t, false) // l612 هم FRESHTO را روشن می‌کند
			fo := l608FreshTo.Swap(c.on)
			t.Cleanup(func() { l608FreshTo.Store(fo) })
			old := b270TxResOn.Swap(true)
			t.Cleanup(func() { b270TxResOn.Store(old) })
			m := &mConn{lite: true, callLikeAt: time.Now()}
			p := &msub{m: m, idx: 0, missEnd: 1 << 40}
			x := &msub{m: m, idx: 1, missEnd: 1 << 40}
			s := &msub{m: m, idx: 2}
			m.subs = []*msub{p, x, s}
			m.primary.Store(p)
			now, nowc := time.Now(), int64(time.Hour)
			ago := func(b *msub, d time.Duration) { b.dc.ok, b.dc.lastRd = true, nowc-int64(d) }
			ago(p, 700*time.Millisecond)
			ago(x, 20*time.Millisecond)
			if c.noFresh {
				ago(x, 650*time.Millisecond)
			}
			c0, c1 := cs223Chunk(0, 1000), cs223Chunk(1000, 1000)
			s.sent = []sentRec{{c: c0, t: now}}
			s.dc.txDark = true
			if c.late {
				ago(p, 20*time.Millisecond)
				m.b270TxResendLocked(s, now, nowc)
				if len(p.q) != 1 || len(x.q) != 0 {
					t.Fatalf("اصلی زنده: p %d x %d", len(p.q), len(x.q))
				}
				p.q = nil // نوشته شد، روی لینکی که همان دم مرد
				s.sent = append(s.sent, sentRec{c: c1, t: now})
				now = now.Add(b270TxResEvery + time.Millisecond)
				ago(p, 700*time.Millisecond)
			}
			m.b270TxResendLocked(s, now, nowc)
			want := 1
			if c.late && c.on {
				want = 2 // c0 هم، که تنها نزد اصلی مرده بود
			}
			to, no := p, x
			if c.on && !c.noFresh {
				to, no = x, p
			}
			if len(to.q) != want || len(no.q) != 0 {
				t.Fatalf("هدف %d: %d تکه (انتظار %d)، دیگری %d", to.idx, len(to.q), want, len(no.q))
			}
		})
	}
}
