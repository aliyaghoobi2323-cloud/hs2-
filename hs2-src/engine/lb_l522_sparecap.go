package engine

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// l522 HS2_L522_SPARECAP (default on since rc15p10, PCT 25 (l534); exit side, reverse, with
// HS2_B331_SPAREPATH).
//
// Production 2026-12-09 (rc15p7, tunnel 1 kharej): 226 "lb sparepath" spare
// dials in 5.25 h (43/h, 10/h before), 51 of them followed 10 s later by
// "exit slot N lost (retired by the lb rebalance ...) — not redialed, pool
// above target". A close storm at 16:01 grew the links 144 -> 210; ~50 links
// the edge held retiring kept their exit slots up to an hour, so the pool
// stayed above the edge's target. addSparePast dials past the slot cap by
// design (up to 2·target+8), the exit's rebalance then retires an idle link
// and retireIfOver never redials it: one dial and one close per round.
//
// With the key on, addSparePast starts no spare while the pool's slots (live
// links + links the edge holds retiring + pending dials, legacy ZDU slots
// excluded) are above the edge's target plus HS2_L522_SPARECAP_PCT percent of
// it (default 25 since rc15p10, l534; 0 = the target itself; 0-100). Path balance then waits for the
// retiring links to end (or the ordinary rebalance spares within their cap).
//
// The same log, per 10 min: every one of the 226 dials came with the pool
// above the target (mean +44, max +152); 18:20-19:50 UTC the dials (10-34
// per 10 min, ~ the "exit link up" count) carried the pool from 176 to 225
// links against a target of 133-166.
var l522SpareCap atomic.Bool
var l522SpareCapPct atomic.Int32

func init() {
	l522SpareCap.Store(envBoolDefault("HS2_L522_SPARECAP", true)) // rc15p10 (l534): on; =0 restores rc15p9
	l522SpareCapPct.Store(int32(max(0, min(100, envIntDefZero("HS2_L522_SPARECAP_PCT", 25)))))
}

var l522Stat struct {
	capped atomic.Uint64 // past-cap spares refused: pool above target
}

// l522SpareCapLocked (p.mu held): the key refuses a past-cap spare now.
func (p *exitPool) l522SpareCapLocked(cur int) bool {
	if !l522SpareCap.Load() || cur <= p.want+p.want*int(l522SpareCapPct.Load())/100 {
		return false
	}
	l522Stat.capped.Add(1)
	return true
}

func l522LogPart() string {
	if !l522SpareCap.Load() {
		return ""
	}
	return fmt.Sprintf(" · l522 sparecap pct %d refused %d", l522SpareCapPct.Load(), l522Stat.capped.Load())
}

// l522 nocand census (log only, both keys off/on): a call's dark/txDark
// primary that found no candidate, by why each other live sub was passed
// over (counted once per nocand, by the "best" reason among the subs: the
// one that came closest to qualifying). Production 2026-12-09: +233 and
// +157 darkcall nocand per full Iran-IP outage (rc15p6: +3 for three).
var l522NC struct {
	alone   atomic.Uint64 // no other live sub at all
	dark    atomic.Uint64 // others dark / txDark / not ok
	sameTc  atomic.Uint64 // others on the primary's link
	samePth atomic.Uint64 // others on the primary's path
	lowKey  atomic.Uint64 // lite: others on a lowered path
	unheard atomic.Uint64 // others heard nothing for darkcallAfter
	unacked atomic.Uint64 // others with unacked data, no ack for darkcallAfter
	sameIP  atomic.Uint64 // of the nocand: every live sub shares the primary's Iran IP
}

// l522NoCandWhy (m.mu held): reason rank of sub s as a candidate for p
// (higher = closer to qualifying).
func l522NoCandWhy(p *msub, live []*msub, lite bool, now time.Time, nowc int64) {
	best := 0
	same := true
	for _, s := range live {
		if s == p {
			continue
		}
		if pi, si := dcIranIP(p.dc.path), dcIranIP(s.dc.path); pi == "" || pi != si {
			same = false
		}
		r := 1
		switch {
		case !s.dc.ok || s.dc.isDark || s.dc.txDark:
			r = 1
		case s.dc.tc == p.dc.tc:
			r = 2
		case s.dc.path != "" && s.dc.path == p.dc.path && !l512LiveSamePath(s, now, nowc):
			r = 3
		case lite && rescueLowKey(s.key):
			r = 4
		case s.dc.lastRd == 0 || time.Duration(nowc-s.dc.lastRd) >= darkcallAfter():
			r = 5
		default:
			r = 6
		}
		best = max(best, r)
	}
	if same {
		l522NC.sameIP.Add(1)
	}
	switch best {
	case 0:
		l522NC.alone.Add(1)
	case 1:
		l522NC.dark.Add(1)
	case 2:
		l522NC.sameTc.Add(1)
	case 3:
		l522NC.samePth.Add(1)
	case 4:
		l522NC.lowKey.Add(1)
	case 5:
		l522NC.unheard.Add(1)
	default:
		l522NC.unacked.Add(1)
	}
}

// dcIranIP: the Iran (local) IP of a darkcall path "iranIP>kharejIP" ("" unknown).
func dcIranIP(path string) string {
	if i := strings.IndexByte(path, '>'); i > 0 {
		return path[:i]
	}
	return ""
}

func l522NCLogPart() string {
	return fmt.Sprintf(" · l522 nocand alone %d dark %d sametc %d samepath %d lowkey %d unheard %d unacked %d sameip %d",
		l522NC.alone.Load(), l522NC.dark.Load(), l522NC.sameTc.Load(), l522NC.samePth.Load(), l522NC.lowKey.Load(),
		l522NC.unheard.Load(), l522NC.unacked.Load(), l522NC.sameIP.Load())
}
