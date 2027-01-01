package engine

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// l500 PINGSIL (HS2_L500_PINGSIL, default on since rc15p5 with DARKLIVE, =0 off; no wire change; edge = Iran).
// Lab2 l498b (FAULT=ip, one Iran IP blackholed 35 s): the dialing side (Kharej)
// read the dead IP's paths silent and cut them together at +7.8 s in every run,
// but the edge's own judge cut them at +9.8 s or +21.8 s: the edge reads no
// silence of its own (its readings of the paths a fresh dialing-side report
// covers are dropped each tick, lb_auto2.go steerTickLocked), so it waits for
// the next advert exchange (lbAdvertEvery 15 s) to bring the report's raw loss.
// HS2_L498_DARKLIVE moved opens off the dead links: fewer new links / kicks,
// and the exchange came one period later in most B runs (+12 s).
// With the key on, the edge counts its own control-ping silence as evidence:
// a path all of whose links (with a control channel that answered before)
// have a control ping unanswered for >= HS2_L500_PINGSIL_MS and read nothing
// since that ping was sent, while >= 2 other paths still answer pings, is cut
// at once. Traffic volume does not matter (every link pings every
// controlInterval). A healthy idle link answers its ping in one RTT; a busy
// healthy link reads (data, window updates) — neither qualifies. A fault on
// some links of a path (FAULT=links) leaves its other links answering: no cut.
var l500PingSil atomic.Bool

var l500PingSilAfter = 1500 * time.Millisecond

func init() {
	// rc15p5: default on, but only together with HS2_L498_DARKLIVE (l500:
	// the pair cut call stalls > 3 s and ip-fault cut time, light no worse);
	// PINGSIL alone hurt light (probe p999 +59 ms *): roll both back together.
	l500PingSil.Store(envBoolDefault("HS2_L500_PINGSIL", true))
	if v := envIntDefault("HS2_L500_PINGSIL_MS", 1500); v >= 300 {
		l500PingSilAfter = time.Duration(v) * time.Millisecond
	}
}

var l500Stat struct {
	ticks atomic.Uint64 // ticks with at least one ping-silent path
	cuts  atomic.Uint64 // paths cut by this rule
	ipCut atomic.Uint64 // IPs every path of which was cut by it in one tick
}

// l500LinkState classifies one link: 1 silent, 2 answers, 0 unknown.
func l500LinkState(mtr *linkMeter, after time.Duration) int {
	if mtr == nil || !mtr.peerSeen.Load() {
		return 0
	}
	w := mtr.ctrlWait.Load()
	if w == 0 {
		// nothing waits: it answers when its last answered ping is recent
		if a := mtr.ctrlAnsweredSent.Load(); a != 0 && time.Duration(ctrlNow()-a) <= 2*controlInterval+after {
			return 2
		}
		return 0
	}
	age := time.Duration(ctrlNow() - w)
	if age < after {
		return 2
	}
	if rescueOn.Load() {
		if mtr.lastRd.Load() >= w {
			return 0 // it read since the ping was sent: alive, its ping only queued
		}
	} else if age < 2*after {
		return 0 // no read stamp: ask for twice the wait
	}
	return 1
}

// l500PingSilLocked returns the paths to cut (path -> reason) and the IP
// lines to log. Caller holds m.mu.
func (m *LinkManager) l500PingSilLocked(alive map[string]bool) (map[string]string, []string) {
	if !l500PingSil.Load() {
		return nil, nil
	}
	per := map[string][3]int{} // path -> {silent, answering, unknown} links
	for _, ml := range m.links {
		p := mlPath(ml)
		if p == "" || !ml.link.Alive() || m.fellOld(p, ml) {
			continue
		}
		c := per[p]
		switch l500LinkState(ml.mtr, l500PingSilAfter) {
		case 1:
			c[0]++
		case 2:
			c[1]++
		default:
			c[2]++
		}
		per[p] = c
	}
	return l500Judge(per, alive)
}

// l500Judge: per path {silent, answering, unknown} link counts -> the paths
// to cut and the IP lines (an IP all of whose known paths are cut).
func l500Judge(per map[string][3]int, alive map[string]bool) (map[string]string, []string) {
	var silent []string
	answering := 0
	for p, c := range per {
		if c[1] > 0 {
			answering++
		}
		if c[0] >= 2 && c[1] == 0 { // idle links (no ping due: HS2_QUIET_IDLE pings them every ~9..15 s) do not count
			silent = append(silent, p)
		}
	}
	if len(silent) == 0 {
		return nil, nil
	}
	if answering < 2 {
		return nil, nil // nothing to compare with: our own side or the whole border
	}
	sort.Strings(silent)
	out := map[string]string{}
	for _, p := range silent {
		if alive != nil && !alive[p] {
			continue
		}
		c := per[p]
		out[p] = fmt.Sprintf("ping-silent: %d link(s) with a control ping unanswered >= %s and nothing read since, none answering (%d idle), while %d paths answer (HS2_L500_PINGSIL)", c[0], fmtDur(l500PingSilAfter), c[2], answering)
	}
	// IP lines: an IP every known path of which is ping-silent.
	var lines []string
	for s := 0; s < 2; s++ {
		ips := map[string][2]int{} // ip -> {paths, silent paths}
		for p := range per {
			l, re := pathIPs(p)
			ip := l
			if s == 1 {
				ip = re
			}
			v := ips[ip]
			v[0]++
			if out[p] != "" {
				v[1]++
			}
			ips[ip] = v
		}
		for ip, v := range ips {
			if v[1] > 0 && v[1] == v[0] && len(ips) >= 2 {
				lines = append(lines, fmt.Sprintf("%d|%s", s, ip))
			}
		}
	}
	sort.Strings(lines)
	return out, lines
}

// l500CutLocked applies the rule's cuts to the judge (like forceCut, logged as
// the edge's own verdict). Caller holds m.mu.
func (j *q2Judge) l500Cut(cuts map[string]string, ipLines []string, now time.Time) {
	if len(cuts) == 0 {
		return
	}
	l500Stat.ticks.Add(1)
	names := [2]string{j.localN, j.remN}
	for _, l := range ipLines {
		s, ip, _ := strings.Cut(l, "|")
		side := 0
		if s == "1" {
			side = 1
		}
		// the same words as ipVerdicts' line ("<side> IP x ... cut together")
		fresh := false
		for k := range cuts {
			if q := j.p[k]; q != nil && !q.cut {
				if a, b := pathIPs(k); side == 0 && a == ip || side == 1 && b == ip {
					fresh = true
				}
			}
		}
		if fresh {
			l500Stat.ipCut.Add(1)
			j.log("lb auto2: %s IP %s ping-silent on every %s IP (HS2_L500_PINGSIL) — its paths are cut together", names[side], ip, names[1-side])
		}
	}
	keys := make([]string, 0, len(cuts))
	for k := range cuts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := 0
	for _, k := range keys {
		q := j.path(k)
		if q.cut {
			continue
		}
		q.cut, q.cutAt, q.okSince, q.have = true, now, time.Time{}, true
		if q.lastRead.IsZero() {
			q.lastRead = now
		}
		q.cutWhy = cuts[k]
		rampNoteCut(q, now) // HS2_LB_REC_RAMP (lb_ramp178.go)
		if !q.uncutAt.IsZero() && now.Sub(q.uncutAt) < lb2FlapWin && q.hold > 0 {
			q.hold = min(2*q.hold, lb2HoldMax)
		} else {
			q.hold = lb2Hold
		}
		l500Stat.cuts.Add(1)
		n++
		j.log("lb auto2: path %s cut (%s); recovery after %s", k, cuts[k], fmtDur(recoverHold(q)))
	}
	if n > 0 {
		j.targets()
	}
}
