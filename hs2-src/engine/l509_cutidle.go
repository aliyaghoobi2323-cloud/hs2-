package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l509 HS2_L509_CUTIDLE_S (edge = Iran; seconds, rc15p7 default 30, 0 = off; no wire change).
//
// Prod tunnel 1, 2026-12-03: every one of the 3 IP cuts (203.0.113.60)
// was followed within 1-3 s by "closed N connection(s) idle on retiring
// links" (5, 7, 3: the only such lines in 4 h) and by 1, 4, 1 "every sub
// died" (no fresh target, lost +4 at 18:40 UTC). The cut drain
// (lb_cutdrain.go) retires a cut path's links and, on its first tick,
// reclaims their connections idle for drain_idle (310 s): a live idle socket
// (SSH, push channel, long-poll, IM keepalive) is reset although it moved
// nothing over the lossy path. At 18:40 the Iran side's cut (taken from the
// Kharej verdict, "as the dialing side judged") lasted 12 s: the path was
// clean again before those users would have sent a byte.
//
// With the key, the idle reclaim on a cut-drained link waits until the link
// has been cut-drained for this long; the forced reclaim after cutDrainForce
// (60 s, idle and trickling, a few links a tick) is unchanged, so a long cut
// still empties its links, and a cut that is lifted first leaves the idle
// connections alone (the links are ordinary retiring links again, kept by
// HS2_RETIRE_KEEP_IDLE).
var l509CutIdle atomic.Int64 // nanoseconds; 0 = off

var l509Stat struct {
	held atomic.Uint64 // idle reclaims of a cut-drained link put off by the grace
}

func init() {
	if s := envIntDefZero("HS2_L509_CUTIDLE_S", 30); s > 0 && s <= 600 { // rc15p7: default 30 s (=0 off)
		l509CutIdle.Store(int64(time.Duration(s) * time.Second))
	}
}

// l509CutIdleHold: the idle reclaim of ml (cut-drained, not forced) waits.
func l509CutIdleHold(cutDrain, force bool, since time.Duration) bool {
	g := time.Duration(l509CutIdle.Load())
	if g <= 0 || !cutDrain || force || since >= g {
		return false
	}
	l509Stat.held.Add(1)
	return true
}

func l509CutIdleLine() string {
	if l509CutIdle.Load() <= 0 {
		return ""
	}
	return fmt.Sprintf(" · l509 cutidle %v held %d", time.Duration(l509CutIdle.Load()), l509Stat.held.Load())
}
