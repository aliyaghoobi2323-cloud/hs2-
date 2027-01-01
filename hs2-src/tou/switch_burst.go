package tou

import (
	"os"
	"strings"
	"time"
)

// A route that loses some percent for 5 to 20 s every minute or few
// (HS2_VIA_BURST, default on, 0: as before stage 89b) never shows the loss an
// auto path moves at: 12 s of 7 % are 1.4 % of a minute. Every such burst
// still costs plain TCP its share of the users, and a carrier that repairs
// would hardly feel it (burst.go).
//
// The bursts are counted here from the segments plain TCP sends again: an
// unused carrier has a handful of packets a second and cannot see them. One in
// use, or used lately, tells its own count. Two within burstFor make the path
// bursty until burstFor after the last one. Meanwhile auto takes a carrier that
// repairs and has lost no more than TCP over the last winKeep windows, and TCP
// does not count as healthy. This moves a path burstFor after its last change
// at the soonest; longer each time the carrier then turned out worse.
//
// A standing queue loses in bursts too, and there a carrier is no help: what is
// lost while the carrier's pings are late is no burst.
var viaBurst = os.Getenv("HS2_VIA_BURST") != "0"

const (
	burstFor   = fecReadyFor
	burstWin   = 6 * time.Second
	burstSpan  = 2 * time.Second  // lost over this long, not at one moment
	burstCalm  = 10 * time.Second // less than burstLow lost: it is over
	burstApart = 30 * time.Second // from one's start to the next one's
	burstLow   = 0.01
	burstWorse = 2.0            // the carrier loses this much more than TCP, in points: back
	burstBack  = 12 * time.Hour // a carrier that turned out worse is remembered this long
	burstWhy   = "TCP loses in bursts"
)

type burstSide struct {
	s     []lossSample // of the last burstWin
	in    bool
	lossy time.Time
}

type pathBursts struct {
	side   [2]burstSide
	at     [2]time.Time // the last but one began, the last one
	n      int
	queued bool // the carrier's pings are late
	can    bool // the carrier repairs: both ends know how
	ready  bool // ... and holds itself ready for a burst
	told   uint64
	asked  bool // told is known
	left   int  // turned out worse than TCP
	leftAt time.Time
}

func (b *pathBursts) began(now time.Time) {
	if b.n > 0 && now.Sub(b.at[1]) < burstApart {
		return // the same one, from the other side or the carrier
	}
	b.at[0], b.at[1] = b.at[1], now
	b.n++
}

// tcp: segments sent and sent again one way since the last call.
func (b *pathBursts) tcp(now time.Time, dir int, n, bad float64) {
	if n <= 0 || !viaBurst {
		return
	}
	d := &b.side[dir]
	d.s = append(d.s, lossSample{now, n, min(bad, n)})
	i := 0
	for now.Sub(d.s[i].at) > burstWin {
		i++
	}
	d.s = d.s[:copy(d.s, d.s[i:])]
	var all, lost float64
	var first, last time.Time
	for _, x := range d.s {
		all, lost = all+x.segs, lost+x.bad
		if x.bad > 0 {
			if last = x.at; first.IsZero() {
				first = x.at
			}
		}
	}
	if lost >= burstLow*all && lost >= 2 {
		d.lossy = now
	} else if now.Sub(d.lossy) >= burstCalm {
		d.in = false
	}
	if !d.in && lost >= fecOdd(all) && last.Sub(first) >= burstSpan {
		if d.in = true; !b.queued {
			b.began(now)
		}
	}
}

// Carrier takes in what the carrier says of itself (nil: nothing).
func (s *Switch) Carrier(now time.Time, x *Status) {
	b := &s.burst
	s.rttNow, s.rawUp = 0, -1
	if x != nil {
		if s.rttNow = x.RTTMs; x.Fec != nil {
			s.rawUp = x.RxRawPct
		}
	}
	if x == nil {
		b.can, b.ready, b.queued, b.asked = false, false, false, false
		return
	}
	if s.rtt == 0 {
		s.rtt = x.RTTMs
	}
	s.rtt += (x.RTTMs - s.rtt) / 20
	b.queued = x.RTTMs > x.MinRTTMs+float64(fecQueued.Milliseconds())
	if b.can = x.Fec != nil; !b.can {
		b.ready = false
		return
	}
	b.ready = x.Fec.Ready
	if viaBurst && b.asked && x.Fec.Bursts > b.told {
		b.began(now)
	}
	b.told, b.asked = x.Fec.Bursts, true
}

// Bursty: the path loses in bursts, by what TCP or this carrier saw.
func (s *Switch) Bursty(now time.Time) bool {
	b := &s.burst
	return viaBurst && b.can && (b.ready || b.n >= 2 && now.Sub(b.at[1]) < burstFor && b.at[1].Sub(b.at[0]) < burstFor)
}

// overTCP is how many points more than plain TCP the carrier lost over the
// last winKeep windows, on its worse side; ok: enough is known of both. What
// is not known of TCP counts as no loss when strict, else as unknown.
func (s *Switch) overTCP(now time.Time, d time.Duration, strict bool) (more float64, ok bool) {
	more = -100
	for i := range s.uw {
		u, n := s.uw[i].Loss(now, winKeep*d, switchMinSegs)
		t, m := s.tw[i].Loss(now, winKeep*d, switchMinSegs)
		if n < switchMinSegs || m < switchMinSegs && !strict {
			return 0, false
		}
		if m < switchMinSegs {
			t = 0
		}
		more = max(more, u-t)
	}
	return more, true
}

// burstWait is the least time from the path's last change to one for its bursts.
func burstWait(now time.Time, xs ...*Switch) time.Duration {
	n := 0
	for _, x := range xs {
		if b := &x.burst; b.left > 0 && now.Sub(b.leftAt) < burstBack {
			n += b.left
		} else {
			b.left = 0
		}
	}
	return burstFor << min(n, 3)
}

// burstTakes: the carrier may take the path for its bursts; last: the path's
// last change, wait: burstWait of its carriers.
func (s *Switch) burstTakes(now, last time.Time, wait, d time.Duration) bool {
	if !s.Score || !s.burst.can || !last.IsZero() && now.Sub(last) < wait {
		return false
	}
	more, ok := s.overTCP(now, d, true)
	return ok && more <= sideEven
}

// burstLeaves: taken for the bursts, and it loses more than TCP.
func (s *Switch) burstLeaves(now time.Time, d time.Duration) bool {
	if !viaBurst || !strings.HasPrefix(s.Why, burstWhy) {
		return false
	}
	more, ok := s.overTCP(now, d, false)
	if !ok || more <= burstWorse {
		return false
	}
	s.burst.left, s.burst.leftAt = s.burst.left+1, now
	return true
}
