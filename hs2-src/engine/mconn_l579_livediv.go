package engine

import (
	"fmt"
	"sync/atomic"
)

// l579 HS2_L579_LIVEDIV (default off; Iran only, no wire change).
//
// Three of four Iran IPs cut for 18 s (lab3 l575 P3, l579 O3/C3): opens that
// ask for a link heard lately (l480LiveMark) hung for up to 17 s although
// 125 to 130 heard links were in the pool. l517Pick first leaves out the Iran
// IPs of the connection's live subs. When one of them sits on the only IP
// still answering, no heard link is left outside, l480LiveAvoid then drops
// its filter ("with none, the pick is unchanged") and the step succeeds on a
// dark link: OpenStream waits there for the link's writer until the network
// is back or the link dies. l517Pick's last step, which allows that IP again,
// never runs.
//
// With the key l517Pick skips a widened step that leaves no heard link while
// the plain avoid list has one. A second copy on another link of the same
// live IP is worth more than one on a dark link. l576 (OPENMOVE) repairs the
// same open after it hung; this keeps it from hanging.
var l579On atomic.Bool

func init() { l579On.Store(envBoolDefault("HS2_L579_LIVEDIV", false)) }

var l579Skip atomic.Uint64 // widened steps skipped

func l579LogPart() string {
	if !l579On.Load() {
		return ""
	}
	return fmt.Sprintf(" · l579 livediv skipped %d", l579Skip.Load())
}

// l579Heard: an alive pool link outside avoid read something within
// l480LiveFor (l480LiveAvoid's own test).
func (m *LinkManager) l579Heard(avoid []any) bool {
	now, ax := ctrlNow(), newAvoidIndex(avoid)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if l576Heard(ml.mtr, now) && !ax.has(ml.link) && ml.aliveCheap() {
			return true
		}
	}
	return false
}

// l579DarkStep (l517Pick, no locks held): the widened list wide leaves only
// dark links while avoid still has a heard one; avoid asks for heard links.
func (m *LinkManager) l579DarkStep(wide, avoid []any) bool {
	if !l579On.Load() {
		return false
	}
	if _, live := l480TakeLive(avoid); !live || m.l579Heard(wide) || !m.l579Heard(avoid) {
		return false
	}
	l579Skip.Add(1)
	return true
}
