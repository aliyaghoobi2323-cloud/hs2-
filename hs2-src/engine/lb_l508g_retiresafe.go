package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l508g HS2_L508_RETIRESAFE (both ends; default on since rc15p8, =0 off; no wire change): the LB
// rebalance (lb_auto2.go) closes a reverse link as soon as no user sub rides
// it (lbRetirable: users == 0). A sub that just ended — an mConn sub the exit
// closed or removed (stripe narrowing, hedge drop, primary swap) — may still
// have its last bytes in the link's smux queue or TCP send queue / in flight.
// car.Close drops them; the sub is no longer in its mConn, so no sub death is
// seen and no resend happens, and a heavy conn over the resend scope keeps a
// receive gap at Iran until "missing bytes never arrived" resets it ~30 s
// later (lab2 l508d/e/f: K1A, J2A, F1B, P4C, S3C, R1B: a heavy download
// stalls 20-25 s then dies; K1A: exit "retired 1 idle link(s) on
// 192.168.95.5>192.168.95.4" at 22:46:18.675, Iran link 151 down 62 ms later,
// stall from ~22:46:20, Iran "missing bytes never arrived" at 22:46:52).
// With the key a link is retirable only when, besides users == 0, the last
// user sub ended at least retireSafeQuiet ago (HS2_L508_RETIRESAFE_MS,
// default 3000) and its socket has nothing unsent or unacknowledged.
// Without the key the same checks only count "risky" retires (log line).
var (
	retireSafeOn    = envBoolDefault("HS2_L508_RETIRESAFE", true) // rc15p8: on (l508h verdict)
	retireSafeQuiet = time.Duration(hedge3EnvU64("HS2_L508_RETIRESAFE_MS", 3000)) * time.Millisecond
	// l530 HS2_L508_RETIRESAFE_MAX_MS (default 30000; 0 = no bound): an empty
	// link refused only for "inflight" (its socket keeps unsent/unacked bytes:
	// a stuck-but-alive or heavily lossy path, keepalive/control bytes) is
	// closed anyway once it has been empty this long. Its user subs ended long
	// before, so what is still queued is not user data that a resend could
	// lose; without the bound such a link could hold the shrink forever.
	retireSafeMax = time.Duration(hedge3EnvU64("HS2_L508_RETIRESAFE_MAX_MS", 30000)) * time.Millisecond
	// retireSafeEdgeStats: the edge's socket view of a link (a test seam).
	retireSafeEdgeStats = linkTCPStatsOf
)

// retireSafeCapped (l530): an "inflight" refusal on a link empty for emptyFor
// is lifted once the link has been empty for retireSafeMax.
func retireSafeCapped(emptyFor time.Duration) bool {
	return retireSafeMax > 0 && emptyFor >= retireSafeMax
}

var retireSafeStat struct {
	ok    atomic.Uint64 // retires that passed every check
	young atomic.Uint64 // last user sub ended < quiet ago
	inflt atomic.Uint64 // socket had unsent/unacked bytes
	held  atomic.Uint64 // retires refused (key on)
	capd  atomic.Uint64 // l530: inflight refusals lifted by retireSafeMax
	logAt atomic.Int64
}

// retireSafeNoteZero (exitTraffic.done): the link's last user sub ended now.
func retireSafeNoteZero(mtr *linkMeter) { mtr.usersZeroAt.Store(ctrlNow()) }

// retireSafeCheck: why closing this users==0 link now could drop bytes
// ("" if safe). young: the last user sub ended < quiet ago; inflight: the
// socket still has unsent or unacknowledged data.
func retireSafeCheck(mtr *linkMeter, now int64) string {
	if z := mtr.usersZeroAt.Load(); z != 0 && time.Duration(now-z) < retireSafeQuiet {
		return "young"
	}
	if st, ok := tcpStats(mtr.tcp); ok && (st.notsent > 0 || st.unacked > 0) {
		if z := mtr.usersZeroAt.Load(); z != 0 && retireSafeCapped(time.Duration(now-z)) {
			retireSafeStat.capd.Add(1)
			return ""
		}
		return "inflight"
	}
	return ""
}

// lbRetirableSafe is lbRetirable plus, with HS2_L508_RETIRESAFE, the checks
// above; without the key it only counts what the checks would have refused.
func lbRetirableSafe(mtr *linkMeter) bool {
	if !lbRetirable(mtr) {
		return false
	}
	why := retireSafeCheck(mtr, ctrlNow())
	switch why {
	case "":
		retireSafeStat.ok.Add(1)
	case "young":
		retireSafeStat.young.Add(1)
	default:
		retireSafeStat.inflt.Add(1)
	}
	if why != "" && retireSafeOn {
		retireSafeStat.held.Add(1)
	}
	retireSafeLog()
	return why == "" || !retireSafeOn
}

func retireSafeLog() {
	n := monoNano(time.Now())
	at := retireSafeStat.logAt.Load()
	if n-at < int64(10*time.Second) || !retireSafeStat.logAt.CompareAndSwap(at, n) {
		return
	}
	log.Printf("l508g retiresafe (on=%v quiet=%v max=%v): lb retires ok=%d risky young=%d inflight=%d held=%d capped=%d",
		retireSafeOn, retireSafeQuiet, retireSafeMax, retireSafeStat.ok.Load(), retireSafeStat.young.Load(),
		retireSafeStat.inflt.Load(), retireSafeStat.held.Load(), retireSafeStat.capd.Load())
}

// l508h: the same rule for the pool's own close of a retiring link (Iran's
// "reverse link N retired: its connections ended", linkmanager.go): the edge
// closed a link as soon as it had no users and no streams, while the last
// sub's bytes (either way) could still be queued or in flight on it (R1B,
// U2B: a heavy download stalled at that close). With the key the link closes
// only once it has been seen empty for retireSafeQuiet and its socket has
// nothing unsent or unacknowledged; without it the rule only counts.
var retireSafeEdge struct {
	ok, young, inflt, held, capd atomic.Uint64 // capd (l530): inflight holds lifted by retireSafeMax
	logAt                        atomic.Int64
}

// retireSafeEdgeOK (LinkManager retire tick, under m.mu, ml empty).
func retireSafeEdgeOK(ml *managedLink, now time.Time) bool {
	if ml.rsZero.IsZero() {
		ml.rsZero = now
	}
	why := ""
	if now.Sub(ml.rsZero) < retireSafeQuiet {
		why = "young"
	} else if st, ok := retireSafeEdgeStats(ml.link); ok && (st.notsent > 0 || st.unacked > 0) {
		why = "inflight"
		if retireSafeCapped(now.Sub(ml.rsZero)) { // l530: bounded wait
			retireSafeEdge.capd.Add(1)
			why = ""
		}
	}
	if why != "" && retireSafeOn {
		retireSafeEdge.held.Add(1)
		retireSafeEdgeLog()
		return false
	}
	// a close happens now: count what it would have been refused for
	switch why {
	case "":
		retireSafeEdge.ok.Add(1)
	case "young":
		retireSafeEdge.young.Add(1)
	default:
		retireSafeEdge.inflt.Add(1)
	}
	retireSafeEdgeLog()
	return true
}

func retireSafeEdgeLog() {
	n := monoNano(time.Now())
	at := retireSafeEdge.logAt.Load()
	if n-at < int64(10*time.Second) || !retireSafeEdge.logAt.CompareAndSwap(at, n) {
		return
	}
	log.Printf("l508h retiresafe pool (on=%v quiet=%v max=%v): retiring-link closes ok=%d risky young=%d inflight=%d · held ticks=%d capped=%d",
		retireSafeOn, retireSafeQuiet, retireSafeMax, retireSafeEdge.ok.Load(), retireSafeEdge.young.Load(),
		retireSafeEdge.inflt.Load(), retireSafeEdge.held.Load(), retireSafeEdge.capd.Load())
}
