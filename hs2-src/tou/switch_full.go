package tou

import (
	"math"
	"os"
	"time"
)

// A full line (HS2_VIA_FULL=1, default off: it did not hold in whole-tunnel runs,
// where the unused carriers' sparse packets lost a third of what TCP's trains did,
// hardly more than beside a filter in a full line). TCP that fills
// its bottleneck loses 10 to 40 % of its segments in the queue, and its users do
// well with that; in a carrier over the same line they wait longer. So that loss
// is no reason to leave TCP. It is told from a filter or a policer of TCP by what
// the path's unused carriers see at the same moment:
//
//   - their round trip is longer by a queue: the lost segments are lost then, and
//     TCP does not lose without the queue;
//   - they lose about as much, before repair: who loses is the line, not TCP.
//
// Anything not known, a carrier too old to tell its raw loss included, leaves the
// rules as they are. TCP that is dead is left at once as ever.
var viaFull = os.Getenv("HS2_VIA_FULL") == "1"

const (
	fullOver  = 15.0 // ms over the least round trip: a queue
	fullKeep  = 30 * time.Minute
	fullSpan  = 90 * time.Second
	fullSecs  = 15   // seconds with a queue of these, at the least
	fullIn    = 0.8  // this share of the lost segments was lost with a queue
	fullShare = 0.5  // the carriers lose this share of what TCP does ...
	fullStays = 0.35 // ... and this much once it was found so
	fullLow   = 3.0  // percent: a side that loses less needs no reason
	fullClean = 2.0  // without a queue TCP loses less than this
)

type fullSec struct {
	at     time.Time
	rtt    float64
	queued bool
	segs   [2]float64
	bad    [2]float64
	raw    [2]float64 // percent, -1: not known
	known  int        // carriers that told it
}

// fullLine is kept by the UDP carrier of a path, as all that is known of TCP.
type fullLine struct {
	s    []fullSec
	pend fullSec // TCP since the last second
	is   bool
}

// RawDown: what Iran says its side of this carrier misses of Kharej's packets,
// before repair, over the last seconds.
func (s *Switch) RawDown(now time.Time, pct float64) { s.rawDown, s.rawDownAt = pct, now }

// note takes in a second; u and g are the path's carriers.
func (f *fullLine) note(now time.Time, u, g *Switch) {
	x := f.pend
	f.pend, x.at = fullSec{}, now
	n := [2]float64{}
	for _, c := range []*Switch{u, g} {
		if c.rttNow <= 0 || c.On {
			continue
		}
		if x.rtt == 0 || c.rttNow < x.rtt { // the lesser: a queue delays both
			x.rtt = c.rttNow
		}
		if now.Sub(c.rawDownAt) < fineLive && !c.rawDownAt.IsZero() {
			x.raw[0], n[0] = x.raw[0]+c.rawDown, n[0]+1
		}
		if c.rawUp >= 0 {
			x.raw[1], n[1] = x.raw[1]+c.rawUp, n[1]+1
			x.known++
		}
	}
	for i := range n {
		if x.raw[i] /= max(n[i], 1); n[i] == 0 {
			x.raw[i] = -1
		}
	}
	i := 0
	for i < len(f.s) && now.Sub(f.s[i].at) > fullKeep {
		i++
	}
	f.s = append(f.s[:copy(f.s, f.s[i:])], x)
	least := 0.0
	for _, y := range f.s {
		if y.rtt > 0 && (least == 0 || y.rtt < least) {
			least = y.rtt
		}
	}
	k := &f.s[len(f.s)-1]
	k.queued = k.rtt > 0 && k.rtt > least+fullOver
}

// full: TCP's loss is that of a full line.
func (f *fullLine) full(now time.Time) bool {
	was := f.is
	f.is = false
	var in, out, calm [2]struct{ segs, bad float64 }
	var raw, n [2]float64
	secs, known := 0, 0
	for _, x := range f.s {
		lately := now.Sub(x.at) <= fullSpan
		if x.queued && lately {
			secs, known = secs+1, max(known, x.known)
		}
		for i := range 2 {
			switch {
			case !x.queued && x.rtt > 0 && now.Sub(x.at) > 0:
				calm[i].segs, calm[i].bad = calm[i].segs+x.segs[i], calm[i].bad+x.bad[i]
			}
			if !lately {
				continue
			}
			if x.queued {
				in[i].segs, in[i].bad = in[i].segs+x.segs[i], in[i].bad+x.bad[i]
				if x.raw[i] >= 0 {
					raw[i], n[i] = raw[i]+x.raw[i], n[i]+1
				}
			} else {
				out[i].segs, out[i].bad = out[i].segs+x.segs[i], out[i].bad+x.bad[i]
			}
		}
	}
	if secs == 0 {
		return false
	}
	share, lossy := fullShare, false
	if was {
		share = fullStays
	}
	for i := range 2 {
		p := 100 * in[i].bad / max(in[i].segs, 1)
		if in[i].segs < switchMinSegs {
			if all := in[i].segs + out[i].segs; all >= switchMinSegs && 100*(in[i].bad+out[i].bad)/all >= fullLow {
				return false
			}
			continue
		}
		if c := calm[i]; c.segs >= switchMinSegs && c.bad >= 3 && 100*c.bad/c.segs >= fullClean {
			return false
		}
		if p < fullLow {
			continue
		}
		lossy = true
		if in[i].bad < fullIn*(in[i].bad+out[i].bad) || n[i] == 0 {
			return false
		}
		if n[i] < fullSecs { // too soon to tell: the line has a queue, so wait for it
			continue
		}
		// an unused carrier sends about 4 packets a second: what chance hides is granted
		if sd := 100 * math.Sqrt(share*p/100/(4*n[i]*max(1, float64(known)))); raw[i]/n[i]+1.3*sd < share*p {
			return false
		}
	}
	f.is = lossy
	return lossy
}
