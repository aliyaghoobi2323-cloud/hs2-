package tou

import (
	"os"
	"time"
)

// A path whose carriers all died goes to TCP because there is nothing else, not
// because TCP is good. Where TCP loses half, the hold time (300 s) then kept new
// links on it long after a carrier was open again. So such a stay is a shelter:
// while TCP is bad the first carrier proven for a moment takes the path back
// (HS2_VIA_SHELTER, default on, 0: as before; not part of HS2_VIA_FINE). Healthy
// TCP keeps the path for the hold time as ever.
var viaShelter = os.Getenv("HS2_VIA_SHELTER") != "0"

const (
	shelterUp   = 7 * time.Second // open this long without a break; doubled as any wait of a carrier that flaps, and from the third time within deathsFor on
	shelterPkts = 12              // ... and so many of this side's packets counted (an unused one sends 4 a second)
	shelterLook = 15 * time.Second
	shelterWhy  = "TCP was only a shelter and is bad, %s is open again"
)

// tcpBad: it loses much and has not been well for the last seconds (after an
// outage of the whole route the long count is bad and TCP is fine).
func (s *Switch) tcpBad(now time.Time, c AutoConf, loss float64) bool {
	if s.tcpDead(now) {
		return true
	}
	if loss < c.LossPct && s.fails < deadProbe {
		return false
	}
	lately := 0.0
	for i := range s.tw {
		p, n := s.tw[i].Loss(now, shelterLook, shelterPkts)
		if n < shelterPkts {
			return s.fails > 0 || loss >= c.LossPct
		}
		lately = max(lately, p)
	}
	return lately >= c.BackLossPct
}

// leaveShelter is the carrier of xs to take now, nil: none, or no reason. s
// holds what is known of TCP. Iran's count comes late: unknown is no hindrance.
func (s *Switch) leaveShelter(now time.Time, c AutoConf, loss float64, straight bool, xs ...*Switch) (to *Switch) {
	if !viaShelter || !s.shelter || !s.tcpBad(now, c, loss) {
		return nil
	}
	if now.Sub(s.outAt) > deathsFor {
		s.outs = 0
	}
	least, wait := 0.0, shelterUp<<min(max(s.outs-1, 0), 4)
	if straight { // straight from a dead carrier: no change more than going to TCP
		wait = 0
	}
	for _, x := range xs {
		if x.upSince.IsZero() || now.Sub(x.upSince) < max(wait, x.backoff(shelterUp)) {
			continue
		}
		p := x.carriedBy(now, shelterLook, shelterPkts)
		l := max(p[0], p[1])
		if p[0] < 0 || l > max(c.LossPct, loss*c.Better) {
			continue
		}
		if to == nil || l+greLead < least {
			to, least = x, l
		}
	}
	if to != nil && !straight {
		s.outs, s.outAt = s.outs+1, now
	}
	return
}
