package engine

import (
	"fmt"
	"sync/atomic"
)

// l80 HS2_L80_MINRTT (default off; both sides, each for its own sending; no
// wire change; with HS2_LINK_CC_REFRESH and BBR only).
//
// BBR keeps its lowest round trip for 10 s. When no sample was as low again
// it goes to PROBE_RTT: at most 4 segments in flight for 200 ms and a round.
// On a link that carries other users' data the small request or answer that
// comes then waits behind them: +30 to +250 ms, with no packet lost. Lab
// (l80, 76 ms, no loss): of the slow uploads of a light probe 22 in 28 stood
// on a link with 4 segments in flight and bytes unsent, in bursts 10 s apart.
//
// hl235 restarts that clock on quiet links (ccIdleTick), us200 on light ones
// only when BBR left STARTUP with a low estimate, and pk236 made those wait
// 8 to 60 s: a light but not quiet link, the kind every new connection is
// put on, still goes through PROBE_RTT every 10 s.
//
// With the key a link that acknowledged under HS2_L80_MINRTT_KB (2048, the
// ccBulkBytes of a transfer) in a tick is re-initialised when l80FreshTicks
// (8 s) passed since the last one, whatever BBR's state. Warm links (an
// estimate of HS2_L80_MINRTT_MBIT, 20, and more) and transfers keep theirs.
// The bars matter. In the lab (170..680 KB a tick a link) most links were left
// alone at 256 KB / 20 Mbit (slow probes 38 -> 31) and at 1024 KB / 20 Mbit
// (101 -> 84); with all of them
// covered (KB=4096, MBIT=10000) 65 -> 2 of 4872, p99 118 -> 81 ms. At 20 Mbit
// the lab's links all counted as warm and the key did nothing (57 against 58):
// read "left alone warm" before judging it. A warm link loses its estimate by
// a re-init, so the next transfer on it ramps anew: that is the price.
//
// Off until it was seen beside downloads on a lossy path: a re-init puts BBR
// in STARTUP, which sends a burst when a transfer starts just then.
var (
	l80MinRTT   = envBoolDefault("HS2_L80_MINRTT", false)
	l80MinRTTKB = uint64(envIntDef("HS2_L80_MINRTT_KB", 2048))
	l80MinRTTBw = uint64(envIntDef("HS2_L80_MINRTT_MBIT", 20)) * 1e6 / 8
)

// l80FreshTicks: 8 s of healthTick, under BBR's 10 s with a tick to spare.
const l80FreshTicks = 4

var l80MinRTTStat struct {
	n, missed  atomic.Uint64 // re-inits; of them too late (found in PROBE_RTT)
	busy, warm atomic.Uint64 // ticks due but left alone: over HS2_L80_MINRTT_KB; estimate over HS2_L80_MINRTT_MBIT
}

// l80MinRTTTick (ccRefreshTick, after the quiet rule); true: re-initialised.
func l80MinRTTTick(st *ccRefreshState, ts tcpStat, prev uint64, readCC func() (ccInfo, bool), reinit func() bool) bool {
	if !l80MinRTT {
		return false
	}
	if st.fresh < l80FreshTicks {
		st.fresh++
	}
	if st.fresh < l80FreshTicks || prev == 0 || ts.bytesAcked < prev {
		return false
	}
	if ts.bytesAcked-prev >= l80MinRTTKB<<10 {
		l80MinRTTStat.busy.Add(1)
		return false
	}
	ci, ok := readCC()
	if !ok || !ci.bbr || ci.gain == 0 {
		return false
	}
	if ci.bwBytes >= l80MinRTTBw {
		l80MinRTTStat.warm.Add(1)
		return false
	}
	if !reinit() {
		ccRefreshStat.fail.Add(1)
		return false
	}
	if ci.gain == ccBBRUnit && ci.cwndGain == ccBBRUnit {
		l80MinRTTStat.missed.Add(1)
	}
	l80MinRTTStat.n.Add(1)
	st.fresh, st.light, st.since = 0, 0, 0
	return true
}

func l80MinRTTLog() string {
	if !l80MinRTT {
		return ""
	}
	return fmt.Sprintf(" · l80 minrtt %d (late %d, left alone busy %d warm %d)", l80MinRTTStat.n.Load(), l80MinRTTStat.missed.Load(),
		l80MinRTTStat.busy.Load(), l80MinRTTStat.warm.Load())
}
