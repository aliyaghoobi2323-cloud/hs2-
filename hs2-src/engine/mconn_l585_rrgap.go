package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l585 HS2_L585_RRGAP (default on since rc15p18; Iran only, no wire change).
//
// Lab1 l582 E1: both subs of a call went dark in one tick while a fresh sub
// was being opened. The records rescue was refused (lightOpening) and the
// refusal stamped dcConn.last, "do not retry every tick". That stamp also
// starts darkcallGap, so the switch to the fresh sub, sound within a few
// hundred ms, waited the whole 3 s (three calls silent 3.2 s; in the code
// since 2a0c4baf, also in rc15p16).
//
// With the key a refused rescue has its own stamp (rrNoAt): the rescue is not
// tried again for darkcallGap, as before, but a switch is held only by the last
// real action. A refused try does not use up the one bypass of the gap that a
// dark switch target has (cs194) either.
var l585RRGap atomic.Bool

func init() { l585RRGap.Store(envBoolDefault("HS2_L585_RRGAP", true)) }

var l585Stat struct {
	no atomic.Uint64 // rescues refused without holding the switch
	sw atomic.Uint64 // switches made while the old stamp would have held them
}

func l585LogPart() string {
	return fmt.Sprintf(" | l585 rrgap %v refused %d freed switches %d", l585RRGap.Load(), l585Stat.no.Load(), l585Stat.sw.Load())
}

// l585HeldLocked: a rescue of this connection was refused less than
// darkcallGap ago.
func (d *dcConn) l585HeldLocked(now time.Time) bool {
	return l585RRGap.Load() && !d.rrNoAt.IsZero() && now.Sub(d.rrNoAt) < darkcallGap()
}
