package engine

import (
	"fmt"
	"sync/atomic"
)

// l557 HS2_L557_DIVSKIP (default on since rc15p13, `=0` off; Iran side; no wire change).
//
// lab1 4k storm, 500 links (l555/l557): a routine light pick held its
// HS2_B457_PICKCAP slot 1.4-5 ms (0.15 ms with ~50 links), so the cap
// served only ~500 picks/s. The l557 CPU profile of the storm put the whole
// pick in l517Pick: with CALLDIV every extra light sub runs up to three
// full placements, first on the avoid list widened by every link sharing
// the Kharej IP (both) of a live sub, then the Iran IP, then today's list.
// With one Kharej IP (the lab, and a pool with one exit address) the
// widened list holds every link: the first placement (and with one Iran IP
// the second) must fail, and a failing placement is the dearest kind
// (every tier, the b340 skip-cut pass and its fallback, over 500 links
// with a 500-entry avoid set, plus the l480 / l501 avoid scans).
//
// With the key, l517Pick checks under the same m.mu hold as the widening
// (by counting: the widening added every link of the pool)
// whether a widened list covers every link of the pool; a covered list
// cannot place (every placement branch leaves out the avoid list), so that
// placement is skipped. The chosen link is the one the old order would
// pick: a skipped placement could only have returned "no link".
var l557DivSkip atomic.Bool

func init() { l557DivSkip.Store(envBoolDefault("HS2_L557_DIVSKIP", true)) }

var l557Stat struct {
	both atomic.Uint64 // widened (both IPs) list covered the pool: placement skipped
	iran atomic.Uint64 // widened (Iran IP) list covered the pool: placement skipped
}

func l557LogPart() string {
	if !l557DivSkip.Load() {
		return ""
	}
	return fmt.Sprintf(" · l557 divskip both %d iran %d", l557Stat.both.Load(), l557Stat.iran.Load())
}
