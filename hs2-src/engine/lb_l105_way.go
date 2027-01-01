package engine

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// l105: a path whose TCP links are to run another way from now on gets them at
// once, beside the links that stand or are busy.
//
//   - dir=auto that left a dead direction (lb_dirfast.go): the decision took 6
//     to 8 s, the first link of the new direction came 23 s after the cut. The
//     dead links held the places of the pool until smux gave them up. The
//     change now goes through PathTurned and FallFill, as in an emergency of a
//     closed carrier (lb_fallfill.go).
//   - dir=split set on a running path: only an idle link was replaced, one
//     every 2 s, so a busy path ran for a minute and more on links a filter
//     can kill. Kharej now dials the path's share of split links beside them,
//     and Iran gives each old link no new connection once a split one is there
//     in its place. Nothing is closed: an old link ends with its users.
//
// HS2_L105_TURNFILL=0 (each side for itself): as before. No wire change.
var l105Fill = os.Getenv("HS2_L105_TURNFILL") != "0"

// TurnFillOn reports whether this is on (cmd/hs2).
func TurnFillOn() bool { return l105Fill && l95FallFill }

const (
	l105Silent = 3 * time.Second // Iran: nothing came over any link of the old way for this long
	l105All    = 4               // with so many split links no old one takes a new connection
)

// linkWay is how a plain link runs.
func linkWay(m *linkMeter) string {
	switch {
	case m.split:
		return DirSplit
	case m.direct:
		return DirDirect
	}
	return DirReverse
}

// ---- Kharej ------------------------------------------------------------------------

// PathTurned is DirTurned for any way: reverse, direct or split.
func (b *LB) PathTurned(name, way string) (old int) {
	b.mu.Lock()
	if b.turnedDir == nil {
		b.turnedDir = map[string]string{}
	}
	b.turnedDir[name] = way
	delete(b.fallN, name)
	b.afreshLocked(name)
	old = b.otherWayLocked(name, way)
	delete(b.minAsk, name) // asks for the old direction
	b.mu.Unlock()
	b.fillMin() // its first link now, whatever the pool is over its target
	return
}

func (b *LB) otherWayLocked(name, way string) (n int) {
	for k, h := range b.hooks {
		if i, ok := b.held[k]; ok && h.mtr != nil && !h.mtr.udp && linkWay(h.mtr) != way && b.paths[i].Name() == name {
			n++
		}
	}
	return
}

// OtherWay counts the path's plain links that do not run this way; udp: its
// new links go in a carrier, where the way has no part.
func (b *LB) OtherWay(name, way string) (n int, udp bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.otherWayLocked(name, way), b.carrier[name]
}

// Turning is the way PathTurned set for the path ("": none).
func (b *LB) Turning(name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.turnedDir[name]
}

// TurnOver ends PathTurned: no link of the old way is left, or the path is to
// run in it again (afresh: what was measured since goes).
func (b *LB) TurnOver(name string, afresh bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.turnedDir[name]; !ok {
		return
	}
	delete(b.turnedDir, name)
	delete(b.fallN, name)
	if afresh {
		b.afreshLocked(name)
	}
}

// ---- Iran --------------------------------------------------------------------------

// turnParked: "iranIP>exitIP" of dir=auto and dir=split targets: when Iran last
// parked for them (fallParked: of an emergency).
var turnParked sync.Map

func parkedLately(s *sync.Map, path string, now time.Time) bool {
	at, ok := s.Load(path)
	return ok && now.Sub(at.(time.Time)) < 5*time.Second
}

// fallPath: the path's links of a new way take the place of the others: in an
// emergency, or on an auto or split path whose old links are dead (not one was
// heard for l105Silent, and what was sent on one is unanswered as long).
// Caller holds m.mu.
func (m *LinkManager) fallPathLocked(path string, now time.Time) bool {
	if parkedLately(&fallParked, path, now) {
		return true
	}
	if !l105Fill || !parkedLately(&turnParked, path, now) {
		return false
	}
	if m.steer != nil && m.steer.carrier[path] == tcpFell {
		return true // until the links of the new way are gone
	}
	waits, c := false, ctrlNow()
	for _, x := range m.links {
		if x.mtr == nil || x.mtr.udp || x.mtr.dirLeft.Load() || linkWay(x.mtr) != DirReverse || mlPath(x) != path || !x.link.Alive() {
			continue
		}
		if r := x.mtr.lastRd.Load(); r == 0 || c-r < int64(l105Silent) {
			return false
		}
		if p := x.mtr.pendSince.Load(); p != 0 && c-p >= int64(l105Silent) {
			waits = true
		}
	}
	return waits
}

// oldSplitLocked: ml is a plain link of a path whose links are to be split, and
// Kharej makes split ones there. Caller holds m.mu.
func (m *LinkManager) oldSplitLocked(ml *managedLink) bool {
	if m.splitTurn == nil || ml.mtr == nil || ml.mtr.udp || ml.mtr.split {
		return false
	}
	t, known := m.splitTurn(ml.mtr.path, false)
	return known && t
}

// splitOffLocked: a link that carries part of a download's stripe is not
// retired; it gets no new connection either once l105All split links are there.
// Caller holds m.mu, after the cut paths were marked.
func (m *LinkManager) splitOffLocked(byPath map[string][]*managedLink) {
	if !l105Fill || m.splitTurn == nil {
		return
	}
	for p, ls := range byPath {
		own := 0
		for _, ml := range ls {
			if ml.mtr != nil && ml.mtr.split && ml.serving() && !ml.steer.off && !ml.mtr.halfDead.Load() {
				own++
			}
		}
		if own < l105All || m.steer.repCut[p] {
			continue
		}
		for _, ml := range ls {
			if m.oldSplitLocked(ml) {
				ml.steer.off = true
			}
		}
	}
}

// splitPairLocked gives the old links of a path on split no new connection,
// one for each split link that serves there, all of them from l105All on.
// Their slots are not asked for again: the replacements are here. It returns
// what is left serving, and how many were retired. Caller holds m.mu.
func (m *LinkManager) splitPairLocked(serving []*managedLink, now time.Time) ([]*managedLink, int) {
	if !l105Fill || m.splitTurn == nil {
		return serving, 0
	}
	own := map[string]int{}
	for _, ml := range serving {
		if ml.mtr != nil && ml.mtr.split && !ml.mtr.halfDead.Load() {
			own[ml.mtr.path]++
		}
	}
	for _, ml := range m.links { // their places are taken
		if !ml.turnPaid {
			continue
		}
		if !ml.retiring || !m.oldSplitLocked(ml) { // the path is not on split any more
			ml.turnPaid = false
			ml.mtr.dirLeft.Store(false)
		} else if ml.link.Alive() && own[ml.mtr.path] < l105All {
			own[ml.mtr.path]--
		}
	}
	if len(own) == 0 {
		return serving, 0
	}
	n := 0
	kept := serving[:0]
	for _, ml := range serving { // the oldest first
		if len(serving)-n > 2 && ml.mtr != nil && own[ml.mtr.path] > 0 && !stripeOn(ml) && m.oldSplitLocked(ml) {
			if own[ml.mtr.path] < l105All {
				own[ml.mtr.path]--
			}
			ml.retiring, ml.retireSince, ml.pressed, ml.turn, ml.turnPaid = true, now, false, true, true
			ml.mtr.dirLeft.Store(true) // what it does says nothing of the split ones
			n++
			continue
		}
		kept = append(kept, ml)
	}
	return kept, n
}

// turnArrival: ml is a split link of a path that still has old ones to take the
// place of. Caller holds m.mu.
func (m *LinkManager) turnArrival(ml *managedLink, path string) bool {
	if !l105Fill || m.splitTurn == nil || ml.mtr == nil || !ml.mtr.split {
		return false
	}
	own, stand := 0, 0
	for _, x := range m.links {
		if x == ml || mlPath(x) != path || x.mtr == nil || x.mtr.udp || !x.link.Alive() {
			continue
		}
		if x.mtr.split {
			if x.serving() {
				own++
			}
		} else if t, known := m.splitTurn(path, false); known && t {
			stand++
		}
	}
	return own < stand
}

// wayPathLocked is mlPath for the rescue from a silent path: the links of a way
// the path has left stand or fall by themselves. What kills them (a filter on
// one way) leaves the others well, and beside links that answer they were not
// taken for dead: their users waited 10 s, some ended. Caller holds m.mu.
func (m *LinkManager) wayPathLocked(ml *managedLink) string {
	p := mlPath(ml)
	if l105Fill && ml.mtr != nil && p != "" && (ml.mtr.dirLeft.Load() || m.oldSplitLocked(ml)) {
		return p + "|left"
	}
	return p
}

func splitNoteLine(n int) string {
	return fmt.Sprintf("lb split: %d link(s) take no new connections, split ones are there in their place (their users stay until they end)", n)
}
