package engine

import (
	"os"
	"strings"
	"time"
)

// A path that changed its carrier (TCP, UDP, GRE) is a new path: what was
// measured on the former one says nothing about it. Production, 2027-01-01,
// after Iran's restart: a path lossy on TCP was held "unproven" at its floor
// (0.10), with its cuts and a flap penalty of 30 min, after it had gone over to
// a GRE that loses nothing; and a path with two old TCP links (share: 19) got
// no link on its GRE for 8 minutes, the pool being over its target.
//
//   - HS2_L83_TURNFRESH (both sides): the exit's "unproven" mark goes with the
//     carrier. Iran starts its own judge of the path afresh, runs the path test
//     at once, on a link of the carrier in use only, and does not take the word
//     of a report older than the change.
//   - HS2_L83_TURNFILL (exit; Iran keeps such a link): a path that is new or
//     has changed its carrier within turnNew gets two links on it past the
//     spare cap, as HS2_LB_MINPATH, but one by one: the second only once the
//     first has stood turnSecond, the path uncut (stage 34: two links made
//     together went bad together, and broke the connections that had both).
//     Until such a path has its share (and stood so), a slot whose link ended
//     goes to it instead of being given up because the pool is over its target:
//     the pool then shrinks by the paths that have too many. No dial more than
//     links that end, and at most the share and turnExtra more of them.
var (
	l83TurnFresh = os.Getenv("HS2_L83_TURNFRESH") != "0"
	l83TurnFill  = os.Getenv("HS2_L83_TURNFILL") != "0"
)

const (
	turnNew    = 10 * time.Minute
	turnSecond = 5 * time.Second
	turnExtra  = 4
)

// TurnFillMin: so many links a path has on its carrier before one is dialed as
// its warm link on plain TCP (the second of a turned path was one).
func TurnFillMin() int {
	if l83TurnFill {
		return lb2Keep
	}
	return 0
}

// --- exit -------------------------------------------------------------------

// turnFillLocked narrows what short paths lack (shortPathsLocked) to the rule
// above. Caller holds b.mu.
func (b *LB) turnFillLocked(short map[string]int, now time.Time) map[string]int {
	if b.turnAt == nil {
		b.turnAt = map[string]time.Time{}
		for _, p := range b.paths { // the start: the pool's own fill
			b.turnAt[p.Name()] = time.Time{}
		}
	}
	seen := map[string]bool{}
	for j, p := range b.paths {
		k := p.Name()
		seen[k] = !p.Gone
		if _, ok := b.turnAt[k]; !ok && !p.Gone {
			b.turnAt[k] = now // added by a reload
		}
		at := b.turnAt[k]
		if short[k] == 0 {
			continue
		}
		if at.IsZero() || now.Sub(at) > turnNew || b.probing[j] || !b.until[j].IsZero() {
			delete(short, k)
			continue
		}
		if b.ownLinksLocked(j) == 0 {
			short[k] = 1
			continue
		}
		q := b.judgeOfLocked(k)
		if q != nil && q.cut || !b.ownStoodLocked(j, now) {
			delete(short, k)
		}
	}
	for k := range b.turnAt {
		if !seen[k] {
			delete(b.turnAt, k)
			delete(b.turnN, k)
		}
	}
	return short
}

// turnKeep: a slot's link ended. True: the slot dials again, for a turned path
// under its share of want links.
func (b *LB) turnKeep(want int) bool {
	if !l83TurnFill {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.minDial == nil || len(b.turnAt) == 0 || !b.auto2On() {
		return false
	}
	now := b.now()
	eff, w := b.effWeightsLocked(), 0
	for j := range b.paths {
		if b.eligibleLocked(j, now) {
			w += eff[j]
		}
	}
	for j, p := range b.paths {
		k := p.Name()
		at := b.turnAt[k]
		if w == 0 || at.IsZero() || now.Sub(at) > turnNew || !b.eligibleLocked(j, now) || b.probing[j] {
			continue
		}
		share, pend := want*eff[j]/w, 0
		for _, q := range b.minPins {
			if q.path == k && !now.After(q.until) {
				pend++
			}
		}
		q := b.judgeOfLocked(k)
		if q != nil && q.cut || b.ownLinksLocked(j)+pend >= share || b.turnN[k] >= share+turnExtra || !b.ownStoodLocked(j, now) {
			continue
		}
		if b.turnN == nil {
			b.turnN = map[string]int{}
		}
		b.turnN[k]++
		b.minPins = append(b.minPins, sparePin{path: k, until: now.Add(minPathPin), turn: true})
		return true
	}
	return false
}

func (b *LB) judgeOfLocked(k string) *q2Path {
	if b.judge == nil {
		return nil
	}
	return b.judge.p[k]
}

// ownStoodLocked: path j has a live link on its carrier for turnSecond.
func (b *LB) ownStoodLocked(j int, now time.Time) bool {
	ok := false
	for k, i := range b.held {
		if i != j {
			continue
		}
		h, in := b.hooks[k]
		if !in || h.mtr == nil || !b.onCarrierLocked(b.paths[j].Name(), h.mtr) {
			continue
		}
		at, seen := b.turnUp[k]
		if !seen {
			if b.turnUp == nil {
				b.turnUp = map[any]time.Time{}
			}
			b.turnUp[k] = now
		} else if now.Sub(at) >= turnSecond-time.Second {
			ok = true
		}
	}
	for k := range b.turnUp {
		if _, in := b.held[k]; !in {
			delete(b.turnUp, k)
		}
	}
	return ok
}

// turnedLocked: path name goes over another carrier from now on.
func (b *LB) turnedLocked(name string, now time.Time) {
	if l83TurnFresh {
		b.p61.clear(name)
	}
	if l83TurnFill {
		if b.turnAt == nil {
			b.turnAt = map[string]time.Time{}
			for _, p := range b.paths {
				b.turnAt[p.Name()] = time.Time{}
			}
		}
		b.turnAt[name] = now
		delete(b.turnN, name)
	}
}

// --- Iran ------------------------------------------------------------------

// edgeCarrier is what carries path k's new links ("": not known now).
func edgeCarrier(k string) string {
	if LBUDPWant == nil {
		return ""
	}
	udp, known := LBUDPWant(k)
	switch {
	case !known:
		return ""
	case !udp:
		return "tcp"
	case LBCarrierLeft != nil && LBCarrierLeft(k, false):
		return "gre"
	case LBCarrierLeft != nil && LBCarrierLeft(k, true):
		return "udp"
	}
	return "in" // the one carrier it has
}

// turnTickLocked forgets what was known of a path whose carrier changed.
// Caller holds m.mu.
func (m *LinkManager) turnTickLocked(now time.Time) {
	st := m.steer
	if !l83TurnFresh || LBUDPWant == nil || st == nil {
		return
	}
	paths := map[string]bool{}
	for _, ml := range m.links {
		if p := mlPath(ml); p != "" {
			paths[p] = true
		}
	}
	fell := m.fellLocked(st, now) // lb_dirfall.go
	for k := range st.carrier {
		if !paths[k] {
			delete(st.carrier, k)
			delete(st.turned, k)
		}
	}
	for k := range paths {
		c := edgeCarrier(k)
		if c == "" {
			continue
		}
		if c == "tcp" && fell[k] {
			c = tcpFell
		}
		o := st.carrier[k]
		if st.carrier == nil {
			st.carrier, st.turned = map[string]string{}, map[string]time.Time{}
		}
		st.carrier[k] = c
		if o == "" || o == c || !strings.HasPrefix(o, "tcp") && !strings.HasPrefix(c, "tcp") && (o == "in" || c == "in") { // a second carrier came or went beside the one in use
			continue
		}
		st.turned[k] = now
		delete(st.judge.p, k)
		for _, x := range []map[string]uint64{st.dnRt, st.dnSegs, st.upRt, st.upSegs} {
			delete(x, k)
		}
		delete(st.sil, k)
		if st.up != nil {
			st.up.forgetPath(k)
		}
		if st.p61 != nil {
			if p := st.p61.p[k]; p != nil {
				if c == tcpFell { // the tests still waiting on links of the old direction hold all places for 3 to 10 s
					q := &p61Path{sus: p.sus, why: p.why, since: p.since, alive: p.alive}
					p, st.p61.p[k] = q, q
				}
				p.doubt, p.known, p.fails, p.failID, p.provenAt, p.clean = true, false, 0, 0, time.Time{}, false
			}
		}
	}
}

// turnStale: report r was made before path k changed its carrier.
func (st *lbSteerState) turnStale(k string, r *LBReport) bool {
	at, ok := st.turned[k]
	return ok && r != nil && !r.At.After(at)
}

// turnProven: the path test passed clean on the new carrier.
func (st *lbSteerState) turnProven(k string) bool {
	if st.p61 == nil {
		return false
	}
	p := st.p61.p[k]
	return p != nil && !p.sus && p.clean && p.provenAt.After(st.turned[k])
}

// forgetPath drops what the upload judge knows of path k.
func (u *lbUpState) forgetPath(k string) {
	delete(u.judge.p, k)
	for _, x := range []map[string]uint64{u.rt, u.segs} {
		delete(x, k)
	}
	for _, x := range []map[string]time.Time{u.lvAt, u.accFrom, u.clean} {
		delete(x, k)
	}
	for _, x := range []map[string]float64{u.lv, u.applied} {
		delete(x, k)
	}
	delete(u.relapse, k)
}

// ownLinksOf leaves out the links on a carrier their path has left, when there
// is another.
func ownLinksOf(ls []*managedLink) []*managedLink {
	if !l83TurnFresh || LBUDPWant == nil {
		return ls
	}
	var out []*managedLink
	for _, ml := range ls {
		if ml.mtr == nil || !wrongCarrier(ml.mtr) {
			out = append(out, ml)
		}
	}
	return out
}
