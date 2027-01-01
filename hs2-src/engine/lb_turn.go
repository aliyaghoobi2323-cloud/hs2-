package engine

import "time"

// l689: turning busy links after a path's direction changed (lb_direct.go).
// The exit closes idle links that run the old way (LB.TurnLinks), but a link
// with dozens of users is never idle. The edge places every connection, so it
// does the rest: one link a tick stops taking new connections and its slot is
// replaced (as on a cut path, lb_cutdrain.go), the connections on it stay
// until they end, and it closes when it is empty. Nothing is forced. With
// every path at its default (reverse) wantTurn never reports true and this
// does nothing.

// turnSlackPct: at the exit's ceiling this share of the target may be on its
// way out at a time.
const turnSlackPct = 10

// turnLocked marks at most one serving link whose direction its path no
// longer wants, and unmarks links whose path wants them again. It returns
// what is left serving and the link retired (nil: none). Caller holds m.mu.
func (m *LinkManager) turnLocked(serving []*managedLink, now time.Time, T int) ([]*managedLink, *managedLink) {
	if m.wantTurn == nil && LBUDPWant == nil {
		return serving, nil
	}
	wrong := func(ml *managedLink) bool {
		if ml.mtr == nil {
			return false
		}
		if pathGone(ml.mtr) || !ml.warm && wrongCarrier(ml.mtr) { // lb_tou.go
			return true
		}
		if m.splitTurn != nil && !ml.mtr.udp { // lb_split.go
			if t, known := m.splitTurn(ml.mtr.path, ml.mtr.split); known {
				return t
			}
		}
		return m.wantTurn != nil && !ml.mtr.udp && m.wantTurn(ml.mtr.path, ml.mtr.direct)
	}
	turning := 0
	for _, ml := range m.links {
		if !ml.turn {
			continue
		}
		if !ml.retiring || !wrong(ml) {
			ml.turn = false // an ordinary retiring link again: it may come back
		} else if ml.link.Alive() && !ml.turnPaid {
			turning++
		}
	}
	if len(serving) < max(2, T-turning) {
		return serving, nil // the replacements of the last ones are not up yet
	}
	room := max(0, m.exitCeilingLocked()-m.aliveLocked()) + max(1, T*turnSlackPct/100) - turning - m.cutDrainingLocked()
	if room <= 0 {
		return serving, nil
	}
	at := -1
	for i, ml := range serving {
		if wrong(ml) && !stripeOn(ml) && (at < 0 || ml.open < serving[at].open) {
			at = i
		}
	}
	if at < 0 {
		return serving, nil
	}
	ml := serving[at]
	ml.retiring, ml.retireSince, ml.pressed, ml.turn = true, now, false, true
	return append(serving[:at], serving[at+1:]...), ml
}

// turningLocked counts the live links retired by turnLocked: their slots are
// replaced. Caller holds m.mu.
func (m *LinkManager) turningLocked() int {
	n := 0
	for _, ml := range m.links {
		if ml.turn && !ml.turnPaid && ml.retiring && !ml.cutDrain && ml.link.Alive() && !ml.zduOld {
			n++
		}
	}
	return n
}
