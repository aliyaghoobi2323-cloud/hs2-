package engine

import (
	"os"
	"slices"
	"strings"
	"time"
)

// HS2_LB_MINPATH (default off since stage 34, =1 on: with 6000 conns its two new links degraded together and idle conns broke; no wire change): a live path without two
// links on its own carrier gets them also when the pool is at its spare cap.
//
// Production, 2026-12-30: an IPv6 path went over to UDP. Its links on TCP
// closed as their users ended, and it stood at 0 links of 24 for 20 minutes:
//
//   - The exit counted the old links as the path's: with 24 of them on TCP it
//     was not short, and the replacements went to other paths.
//   - By the time they were gone the pool was over the edge's target by the
//     retiring links of every path, whose users stay for long. A slot that ends
//     over the target is not redialed, and addSpares starts none past
//     HS2_LB_FILL_PCT over it (217 slots for a target of 174, 43 of them
//     retiring; HS2_L522_SPARECAP holds HS2_B331_SPAREPATH to the same cap). No
//     dial at all, until enough of those users had left.
//
// So the links a path lacks to have lb2Keep on the carrier it uses now may go
// past that cap, up to the pool's ceiling (max_links of both servers), and
// their dials are pinned to the path. At the ceiling they wait for a slot.
// Nothing is closed for them. Iran does not refuse such a link, and does not
// pick it first when it shrinks, for the old links beside it.
var lbMinPath = os.Getenv("HS2_LB_MINPATH") == "1"

const (
	minPathGap    = 10 * time.Second // between two asks for a path, doubled up to
	minPathGapMax = time.Minute
	minPathPin    = 30 * time.Second
)

type minAsk struct {
	at  time.Time
	gap time.Duration
}

// setMinDial installs the pool's request for links under lb2Keep.
func (b *LB) setMinDial(f func(n int) int) {
	b.mu.Lock()
	b.minDial = f
	b.mu.Unlock()
}

// ownLinksLocked: path j's links and dials without those that run over the
// carrier it has left. Caller holds b.mu.
func (b *LB) ownLinksLocked(j int) int {
	n := b.curLinksLocked()[j]
	cur := b.curInstLocked() // HS2_LB_ZDUGEN: an older process's link is already left out
	for k, i := range b.held {
		if i == j {
			if h, ok := b.hooks[k]; ok && h.mtr != nil && !b.onCarrierLocked(b.paths[j].Name(), h.mtr) && !zduOlder(h.mtr, cur) {
				n--
			}
		}
	}
	return n
}

// shortPathsLocked: what each live path lacks, as minDeficitLocked. Caller
// holds b.mu.
func (b *LB) shortPathsLocked(now time.Time) map[string]int {
	live, total := 0, 0
	out := map[string]int{}
	for j, p := range b.paths {
		total += b.links[j]
		if p.Weight > 0 && b.eligibleLocked(j, now) {
			live++
			if n := b.ownLinksLocked(j); n < lb2Keep {
				out[p.Name()] = lb2Keep - n
			}
		} else if p.Weight > 0 && !p.Gone && !b.until[j].IsZero() && !now.Before(b.until[j]) && !b.probing[j] {
			live++
			out[p.Name()] = 1 // its cooldown is over: the next dial is its probe, and a full pool makes none
		}
	}
	// a pool that fills (startup), or one too small for two each: its own dials
	// take the emptiest path first (minTwoLocked), and none is asked past them
	if live < 2 || total < lb2Keep*live || b.upAt.IsZero() {
		return nil
	}
	return out
}

// fillMinPath asks for the links short paths lack; done false: the rule before.
func (b *LB) fillMinPath() (n int, done bool) {
	if !lbMinPath && !l83TurnFill {
		return 0, false
	}
	b.mu.Lock()
	f := b.minDial
	if f == nil {
		b.mu.Unlock()
		return 0, false
	}
	now := b.now()
	short := b.shortPathsLocked(now)
	if !lbMinPath {
		short = b.turnFillLocked(short, now)
	}
	for k := range b.minAsk {
		if short[k] == 0 {
			delete(b.minAsk, k)
		}
	}
	if len(short) == 0 {
		b.minPins = slices.DeleteFunc(b.minPins, func(q sparePin) bool { return !q.turn })
		b.mu.Unlock()
		return 0, false // the rule before, for the other paths
	}
	pend := map[string]int{}
	kept := b.minPins[:0]
	for _, q := range b.minPins {
		if !now.After(q.until) {
			kept = append(kept, q)
			pend[q.path]++
		}
	}
	b.minPins = kept
	old := len(kept)
	var names []string
	for _, p := range b.paths {
		k := p.Name()
		d := short[k] - pend[k]
		if d <= 0 {
			continue
		}
		a := b.minAsk[k]
		if a != nil && now.Sub(a.at) < a.gap {
			continue
		}
		if a == nil {
			a = &minAsk{gap: minPathGap / 2}
			if b.minAsk == nil {
				b.minAsk = map[string]*minAsk{}
			}
			b.minAsk[k] = a
		}
		a.at, a.gap = now, min(2*a.gap, minPathGapMax)
		names = append(names, k)
		for ; d > 0; d-- {
			b.minPins = append(b.minPins, sparePin{path: k, until: now.Add(minPathPin)})
			n++
		}
	}
	b.mu.Unlock()
	if n == 0 {
		return 0, true
	}
	got := f(n) // the pool's lock, not under b.mu
	b.mu.Lock()
	b.minStarted += uint64(got)
	if got == 0 && len(b.minPins) >= old+n { // no dial: the pins would steer a later one, which is right, but not for long
		b.minPins = b.minPins[:old]
	}
	all := b.minStarted
	b.mu.Unlock()
	if t := b.spareLog.Load(); t == 0 || time.Since(monoTime(t)) >= time.Minute {
		b.spareLog.Store(monoNano(time.Now()))
		if got > 0 {
			b.log("lb minpath: %s short of two links on the carrier in use: %d dial(s) started (past the spare cap if need be, nothing closed for them) [%d in all]", strings.Join(names, ", "), got, all)
		} else {
			b.log("lb minpath: %s short of two links on the carrier in use: no dial started (the pool is at its ceiling, in an outage, or dials are pending)", strings.Join(names, ", "))
		}
	}
	return n, true
}

// minPinLocked takes a pin for acquireLocked (-1: none). Caller holds b.mu.
func (b *LB) minPinLocked(now time.Time) int {
	for len(b.minPins) > 0 {
		i := max(0, slices.IndexFunc(b.minPins, func(q sparePin) bool { return !q.turn })) // a path short of two first
		q := b.minPins[i]
		b.minPins = slices.Delete(b.minPins, i, i+1)
		if now.After(q.until) {
			continue
		}
		if j := b.indexLocked(q.path); j >= 0 && b.eligibleLocked(j, now) && (b.ownLinksLocked(j) < lb2Keep || q.turn) {
			return j
		}
	}
	return -1
}

// addSpareMin starts spare slots until n are pending, up to the pool's ceiling
// (the lower of both servers' max_links). It returns how many it started.
func (p *exitPool) addSpareMin(n int) int {
	if zduDraining.Load() {
		return 0
	}
	_, hi := p.bounds() // not under p.mu
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := 0
	for _, s := range p.slots {
		if s.spare {
			pending++
		}
	}
	if p.outage || p.want <= 0 {
		return 0
	}
	started := 0
	for cur := p.curSlotsLocked(); pending < n && cur < hi; cur++ {
		p.startSlotLocked()
		p.slots[len(p.slots)-1].spare = true
		pending++
		started++
	}
	return started
}

// leftCarrier (Iran): ml runs over the carrier its path has left.
func leftCarrier(ml *managedLink) bool {
	return (lbMinPath || l83TurnFill) && ml.mtr != nil && wrongCarrier(ml.mtr)
}

// CarrierPaths: what carries each path's new links (true: UDP).
func (b *LB) CarrierPaths() map[LBPath]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[LBPath]bool, len(b.paths))
	for _, p := range b.paths {
		out[p] = b.carrier[p.Name()]
	}
	return out
}
