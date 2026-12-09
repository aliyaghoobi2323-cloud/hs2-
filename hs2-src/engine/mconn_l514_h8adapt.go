package engine

import (
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// l514 HS2_L514_H8ADAPT (rc15p8: default on, =0 off; the exit edge; no wire change).
//
// l508g: with HS2_L508_HEDGEFAST (Iran puts a light conn's hedge sub on the
// fastest path when its first sub sits on a slower one) the hedge reaches the
// exit well before the first sub; HEDGE8's fixed 20 ms wait then expires,
// the hedge creates the conn and the primary swaps. HS2_LITE_HEDGE8_MS=40
// fixed that on unequal paths (probe mean -8..13 ms, p99 -33 ms) but on equal
// paths the ~1 % of conns whose first sub is really late waited 40 ms instead
// of 20 (probe p99 98 -> 117 ms).
//
// With the key the exit's hedge wait is adaptive:
//
//	wait = hedge8Wait + max(0, RTT(first-sub path) - RTT(hedge path)), at most h8aMax
//
// RTT is a path's base RTT: the median tcp min_rtt of its links, read at each
// exit LB tick (lb_auto.go; one tick old at most). The exit cannot know the
// first sub's path before it arrives, so it uses the links the first sub can
// ride: the median min_rtt of every link NOT on the hedge sub's path (Iran
// places the hedge on another link than the first sub; with HEDGEFAST on the
// fastest path). Equal paths: the difference is ~0, the wait stays 20 ms.
// Hedge on the fast path, the rest slower: up to 40 ms. Hedge on a slow path:
// the others are not slower, 20 ms. Unknown (no view, the hedge's path not
// measured, no other path): hedge8Wait.
var l514H8Adapt = envBoolDefault("HS2_L514_H8ADAPT", true) // rc15p8: on (l514 verdict)

// h8aMax caps the adaptive wait (HS2_L514_H8ADAPT_MAX_MS, default 40).
var h8aMax = time.Duration(hedge3EnvU64("HS2_L514_H8ADAPT_MAX_MS", 40)) * time.Millisecond

// h8aView is the last health tick's per-path base RTTs (ms) and every
// measured link's min_rtt with its path (for the "other links" median).
type h8aView struct {
	path  map[string]float64 // path -> median min_rtt of its links
	links []h8aLink          // sorted by rtt
}

type h8aLink struct {
	path string
	rtt  float64
}

var h8aCur atomic.Pointer[h8aView]

var h8aStat struct {
	base, adapt, capped, unknown atomic.Uint64
	sumExtraUs                   atomic.Uint64
}

var h8aLogOnce sync.Once

func init() {
	if l514H8Adapt && liteHedge8 {
		log.Printf("l514 h8adapt: exit hedge wait = %v + max(0, rtt(first path) - rtt(hedge path)), at most %v", hedge8Wait, h8aMax)
	}
}

func h8aLogStart() {
	h8aLogOnce.Do(func() {
		go func() {
			var last [4]uint64
			for range time.Tick(30 * time.Second) {
				s := &h8aStat
				c := [4]uint64{s.base.Load(), s.adapt.Load(), s.capped.Load(), s.unknown.Load()}
				if c != last {
					last = c
					avg := 0.0
					if n := c[1] + c[2]; n > 0 {
						avg = float64(s.sumExtraUs.Load()) / float64(n) / 1000
					}
					log.Printf("l514 h8adapt: waits base=%d longer=%d (capped %d, mean extra %.1f ms) unknown=%d", c[0], c[1]+c[2], c[2], avg, c[3])
				}
			}
		}()
	})
}

// h8aCollect gathers one health tick's links (exit). Nil when the key is off.
type h8aCollect struct {
	links []h8aLink
}

func h8aBegin() *h8aCollect {
	if !l514H8Adapt || !liteHedge8 {
		return nil
	}
	return &h8aCollect{}
}

// noteRtt adds one exit link's min_rtt (the exit LB's tick, lb_auto.go;
// the path key is the meter's, as serveMConnSub sees it).
func (c *h8aCollect) noteRtt(mtr *linkMeter, st tcpStat) {
	if c == nil || mtr == nil || mtr.path == "" || st.minRttUs == 0 {
		return
	}
	c.links = append(c.links, h8aLink{mtr.path, float64(st.minRttUs) / 1000})
}

// publish stores the tick's view (no links: the old view stays).
func (c *h8aCollect) publish() {
	if c == nil || len(c.links) == 0 {
		return
	}
	h8aCur.Store(h8aBuild(c.links))
	h8aLogStart()
}

func h8aBuild(links []h8aLink) *h8aView {
	v := &h8aView{path: map[string]float64{}, links: links}
	sort.Slice(v.links, func(i, j int) bool { return v.links[i].rtt < v.links[j].rtt })
	by := map[string][]float64{}
	for _, l := range v.links { // sorted, so each path's list is sorted too
		by[l.path] = append(by[l.path], l.rtt)
	}
	for p, r := range by {
		v.path[p] = r[len(r)/2]
	}
	return v
}

// extra is the wait added for a hedge sub on hedgePath (0, false: unknown).
func (v *h8aView) extra(hedgePath string) (time.Duration, bool) {
	if v == nil || hedgePath == "" {
		return 0, false
	}
	h, ok := v.path[hedgePath]
	if !ok {
		return 0, false
	}
	n := 0
	for _, l := range v.links {
		if l.path != hedgePath {
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	k, i := n/2, 0 // the median other link (links sorted by rtt)
	for _, l := range v.links {
		if l.path == hedgePath {
			continue
		}
		if i == k {
			d := l.rtt - h
			if d <= 0 {
				return 0, true
			}
			return time.Duration(d * float64(time.Millisecond)), true
		}
		i++
	}
	return 0, false
}

// h8aWait is the exit's HEDGE8 wait for a hedge sub arriving on mtr's link.
func h8aWait(mtr *linkMeter) time.Duration {
	if !l514H8Adapt {
		return hedge8Wait
	}
	var p string
	if mtr != nil {
		p = mtr.path
	}
	h8aLogStart()
	ex, ok := h8aCur.Load().extra(p)
	if !ok {
		h8aStat.unknown.Add(1)
		return hedge8Wait
	}
	w := hedge8Wait + ex
	switch {
	case ex <= 0:
		h8aStat.base.Add(1)
		return hedge8Wait
	case w >= h8aMax:
		h8aStat.capped.Add(1)
		if h8aMax > hedge8Wait {
			h8aStat.sumExtraUs.Add(uint64((h8aMax - hedge8Wait) / time.Microsecond))
		}
		if h8aMax < hedge8Wait {
			return hedge8Wait
		}
		return h8aMax
	}
	h8aStat.adapt.Add(1)
	h8aStat.sumExtraUs.Add(uint64(ex / time.Microsecond))
	return w
}
