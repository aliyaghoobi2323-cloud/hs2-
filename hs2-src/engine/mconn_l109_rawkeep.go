package engine

import (
	"fmt"
	"sync/atomic"
)

// l109 HS2_L109_RAWKEEP (the exit alone, no wire change; default on, =0 off):
// the raw ring of a download holds all that Iran has not read yet.
//
// A download starts raw on one link. When the direction Kharej -> Iran of that
// link's path is cut, Iran sends RESCUE(Bi, Ri) 2 to 3 s later and the exit
// resends [Ri, Bk) from its ring. The ring held the last 128 KB, but 256 KB to
// 1.6 MB were under way: the answer was NAK ("read the rest on the first
// link"), and the connection ended with that dead link 20 s after the cut. Lab
// p109, 225 downloads born within 0.5 s before to 1.7 s after the cut: 10 to 18
// NAKs in each run and as many broken downloads, the same in rc15p38.
//
// l604 (HS2_L604_DLKEEP, off) sizes the ring too, but looks every 50 ms: the
// first window goes out in less, and what left the ring is gone. Here the ring
// looks at the moment a write would push unread bytes out, and only then, so
// a connection with less than rescueRingCap under way costs one comparison. The
// bytes over rescueRingCap are charged to l543Max, up to half of it, and
// l604ConnMax bounds each connection, as in l604; with that spent the ring stays
// as it was.
var l109On atomic.Bool

func init() { l109On.Store(envBoolDefault("HS2_L109_RAWKEEP", true)) }

var l109Stat struct{ grown, refused atomic.Uint64 }

func l109LogPart() string {
	return fmt.Sprintf(" · l109 rawkeep %v grown %d refused %d", l109On.Load(), l109Stat.grown.Load(), l109Stat.refused.Load())
}

// l109Grow makes room for n more bytes at once (m.wmu held). add grows a ring
// by one step per write, to rescueRingCap first, and would drop what does not
// fit meanwhile.
func (r *rescueRing) l109Grow(n int) {
	size := max(len(r.buf), rescueRingCap())
	for size < r.n+n && size < r.capB() {
		size = min(2*size, r.capB())
	}
	if !r.on || len(r.buf) < rescueRingCap() && !r.l109Base() || size <= len(r.buf) {
		return
	}
	// at most half of the budget: the long downloads (l543) need it too
	if l543Stat.mem.Load()+int64(size-len(r.buf)) > l543Max.Load()/2 || !l543Take(size-len(r.buf)) {
		l109Stat.refused.Add(1)
		return
	}
	l109Stat.grown.Add(1)
	r.kB += size - len(r.buf)
	r.l109Move(size)
}

// l109Base: the first rescueRingCap bytes, from the rings' own budget.
func (r *rescueRing) l109Base() bool {
	if !rescueMemTake(rescueRingCap() - len(r.buf)) {
		return false // add finds the same and turns the ring off
	}
	r.l109Move(rescueRingCap())
	return true
}

func (r *rescueRing) l109Move(size int) {
	nb := rpGet(size)
	k := r.copyOut(nb)
	rpPut(r.buf)
	r.buf, r.head, r.n = nb, 0, k
}
