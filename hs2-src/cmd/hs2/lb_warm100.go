package main

import (
	"os"
	"slices"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// The few links a path in a carrier keeps on plain TCP (engine/lb_touwarm.go)
// are there for the moment the carrier dies. Where plain TCP loses very much
// they do not last: Iran finds such a link degraded, takes its mark off and
// lets it go, and Kharej dialed the next one at once, every few seconds
// (production, 2027-01-01, 40 to 89 % of their segments sent again).
//
// HS2_L100_WARMREST (Kharej, default on, =0 off): a kept link that ended within
// warmShort says so. The next one is then dialed after a minute, and after each
// further one of that kind in twice the time, ten minutes at most: a rare try,
// which finds out when TCP is well again. Links that stand are left alone, and
// one that lasted starts the count afresh.
var warmRestOn = os.Getenv("HS2_L100_WARMREST") != "0"

const (
	warmShort    = 2 * time.Minute
	warmRestMax  = 10 * time.Minute
	warmAttachIn = 5 * time.Second // the balancer lists a new link by then
)

func (m *touMgr) warmDialed(x engine.TouPair, link any, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.run[pathKey(x)]; r != nil && warmRestOn {
		if r.warm == nil {
			r.warm = map[any]time.Time{}
		}
		r.warm[link] = now
	}
}

// warmLook (m.mu held): which of the kept links are gone.
func (m *touMgr) warmLook(now time.Time, live map[any]engine.LinkCount) {
	for _, r := range m.run {
		short := false
		for l, at := range r.warm {
			age := now.Sub(at)
			if _, ok := live[l]; ok {
				if age >= warmShort { // it stands
					delete(r.warm, l)
					r.warmBad = 0
				}
			} else if age >= warmAttachIn {
				delete(r.warm, l)
				short = true
			}
		}
		if short {
			r.warmBad++
			r.warmRest = now.Add(min(touWarmRest<<min(r.warmBad-1, 6), warmRestMax))
		}
	}
}

// relayRest (HS2_L100_WARMREST too): the up relays of GRE paths (lb_split.go)
// are plain TCP as well, and a path that loses much ended one after a few
// seconds, in turn with the others for ever. Such a path now rests like above
// while another one can take the relay.
type relayRest map[string]*struct {
	bad   int
	until time.Time
}

func (r relayRest) ended(path string, start, now time.Time) {
	if now.Sub(start) >= warmShort {
		delete(r, path)
		return
	}
	x := r[path]
	if x == nil {
		x = &struct {
			bad   int
			until time.Time
		}{}
		r[path] = x
	}
	x.bad++
	x.until = now.Add(min(touWarmRest<<min(x.bad-1, 6), warmRestMax))
}

// pick: of ps (without the other relay's address) those that do not rest, else
// of all, else ps.
func (r relayRest) pick(ps, all []engine.LBPath, now time.Time) []engine.LBPath {
	if !warmRestOn {
		return ps
	}
	for _, l := range [][]engine.LBPath{ps, all} {
		l = slices.DeleteFunc(slices.Clone(l), func(p engine.LBPath) bool {
			x := r[p.Name()]
			return p.Gone || x != nil && now.Before(x.until)
		})
		if len(l) > 0 {
			return l
		}
	}
	return ps
}
