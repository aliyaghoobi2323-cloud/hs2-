package tou

import (
	"fmt"
	"time"
)

// AutoConf is when a path set to auto changes its carrier. Zero = default.
type AutoConf struct {
	LossPct     float64 `json:"loss_pct,omitempty"`      // TCP loss that asks for UDP (5)
	WindowS     int     `json:"window_s,omitempty"`      // ... measured over this long (60)
	Better      float64 `json:"better,omitempty"`        // UDP must lose at most this share of TCP's (0.5)
	BackLossPct float64 `json:"back_loss_pct,omitempty"` // TCP counts as healthy below this (2)
	BackS       int     `json:"back_s,omitempty"`        // healthy TCP for this long: back to TCP (600)
	HoldS       int     `json:"hold_s,omitempty"`        // least time between two changes, but for a dead UDP (300)
}

// Norm fills the defaults and checks the ranges.
func (c AutoConf) Norm() (AutoConf, error) {
	def := func(p *float64, d float64) {
		if *p == 0 {
			*p = d
		}
	}
	defi := func(p *int, d int) {
		if *p == 0 {
			*p = d
		}
	}
	def(&c.LossPct, 5)
	def(&c.Better, 0.5)
	def(&c.BackLossPct, min(2, c.LossPct/2))
	defi(&c.WindowS, 60)
	defi(&c.BackS, 600)
	defi(&c.HoldS, 300)
	switch {
	case !(c.LossPct >= 0.5 && c.LossPct <= 90):
		return c, fmt.Errorf("loss %v%%: must be 0.5 to 90", c.LossPct)
	case !(c.BackLossPct > 0 && c.BackLossPct < c.LossPct):
		return c, fmt.Errorf("back-loss %v%%: must be above 0 and below the loss limit (%v%%)", c.BackLossPct, c.LossPct)
	case !(c.Better > 0 && c.Better < 1):
		return c, fmt.Errorf("better %v: must be between 0 and 1", c.Better)
	case c.WindowS < 10 || c.WindowS > 3600 || c.BackS < 10 || c.BackS > 86400 || c.HoldS < 1 || c.HoldS > 86400:
		return c, fmt.Errorf("times: window 10 to 3600 s, back 10 to 86400 s, hold 1 to 86400 s")
	}
	return c, nil
}

const (
	switchMinSegs = 200              // fewer TCP segments in the window say nothing
	udpSettle     = 2 * time.Second  // usable this long before its first use
	udpResettle   = 30 * time.Second // ... after it died once
	dialBad       = time.Minute      // hs2 not reachable inside a usable carrier
	dialDeadIn    = 15 * time.Second // a carrier found dead this soon after a failed dial explains it
	rxFresh       = 1500 * time.Millisecond
)

type lossSample struct {
	at        time.Time
	segs, bad float64
}

// lossWin is a sliding sum.
type lossWin struct {
	s     []lossSample
	first time.Time // when the samples began, without a gap of a whole window
}

func (w *lossWin) add(now time.Time, segs, bad float64) {
	if segs <= 0 {
		return
	}
	if len(w.s) == 0 {
		w.first = now
	}
	w.s = append(w.s, lossSample{now, segs, min(bad, segs)})
}

// loss is the share lost over the window, -1 without enough evidence. full:
// the samples cover the window.
func (w *lossWin) loss(now time.Time, d time.Duration, need float64) (pct float64, full bool) {
	i := 0
	for i < len(w.s) && now.Sub(w.s[i].at) > d {
		i++
	}
	w.s = w.s[:copy(w.s, w.s[i:])]
	var n, b float64
	for _, x := range w.s {
		n += x.segs
		b += x.bad
	}
	if n < need || n == 0 {
		return -1, false
	}
	return 100 * b / n, now.Sub(w.first) >= d
}

// Switch decides the carrier of new links on one path. Not safe for
// concurrent use; times come from the caller.
type Switch struct {
	On    bool // UDP
	Why   string
	Since time.Time // the last change

	tcp     [2]lossWin // Kharej to Iran, Iran to Kharej
	udp     lossWin
	upSince time.Time // UDP usable since
	died    bool
	good    time.Time // TCP healthy since
	badTill time.Time
	badAt   time.Time // the failed dial of badTill
}

// TCP notes segments sent and resent over plain TCP on the path (dir 0 by
// Kharej, 1 by Iran).
func (s *Switch) TCP(now time.Time, dir int, segs, resent uint64) {
	s.tcp[dir&1].add(now, float64(segs), float64(resent))
}

// DialFailed: hs2 could not be reached inside a carrier that looks usable: TCP
// for a minute. A dial gives up (2 s) before the carrier counts as down (3 s
// and more), so most failures are the carrier's own death: silent says it
// already hears nothing, and Tick forgets a failure that a death follows. Then
// only the carrier's recovery counts, not the minute on top.
func (s *Switch) DialFailed(now time.Time, silent bool) {
	if silent {
		if s.badTill.Before(now) { // off at the next tick, no more
			s.badTill, s.badAt = now.Add(rxFresh), now
		}
		return
	}
	s.badTill, s.badAt = now.Add(dialBad), now
}

// Silent: the carrier has heard nothing for longer than its pings' interval
// explains; its state may still say up.
func (s *Status) Silent(now time.Time) bool {
	return s == nil || s.LastRxMs < 0 || s.LastRxMs+now.UnixMilli()-s.UpdatedMs > rxFresh.Milliseconds()+1000
}

// TCPLoss is the worse direction's loss, -1 unknown.
func (s *Switch) TCPLoss(now time.Time, c AutoConf) (pct float64, full bool) {
	pct = -1
	for i := range s.tcp {
		if p, f := s.tcp[i].loss(now, time.Duration(c.WindowS)*time.Second, switchMinSegs); p > pct {
			pct, full = p, f
		}
	}
	return
}

// UDPLoss is the carrier's mean loss over the window, -1 unknown.
func (s *Switch) UDPLoss(now time.Time, c AutoConf) float64 {
	p, _ := s.udp.loss(now, time.Duration(c.WindowS)*time.Second, 1)
	return p
}

// Tick decides. via: tcp, udp or auto; usable: the carrier's health now;
// udpLoss its worse direction's loss in percent. It reports a change.
func (s *Switch) Tick(now time.Time, via string, c AutoConf, usable bool, udpLoss float64) bool {
	if !usable && now.Sub(s.badAt) < dialDeadIn {
		s.badTill = time.Time{}
	}
	usable = usable && !now.Before(s.badTill)
	if !usable {
		s.upSince, s.udp = time.Time{}, lossWin{}
	} else {
		if s.upSince.IsZero() {
			s.upSince = now
		}
		s.udp.add(now, 1, udpLoss/100)
	}
	loss, full := s.TCPLoss(now, c)
	if loss >= 0 && loss < c.BackLossPct {
		if s.good.IsZero() {
			s.good = now
		}
	} else {
		s.good = time.Time{}
	}
	set := func(on bool, f string, a ...any) bool {
		s.On, s.Since, s.Why = on, now, fmt.Sprintf(f, a...)
		s.good = time.Time{}
		return true
	}
	if s.On && !usable {
		s.died = true
		return set(false, "UDP does not get through")
	}
	up := time.Duration(-1)
	if usable {
		up = now.Sub(s.upSince)
	}
	switch via {
	case "udp":
		need := udpSettle
		if s.died {
			need = udpResettle
		}
		if !s.On && up >= need {
			return set(true, "set to udp")
		}
		return false
	case "auto":
	default:
		if s.On {
			return set(false, "set to tcp")
		}
		return false
	}
	if !s.Since.IsZero() && now.Sub(s.Since) < time.Duration(c.HoldS)*time.Second {
		return false
	}
	u := s.UDPLoss(now, c)
	if !s.On {
		if full && loss >= c.LossPct && up >= time.Duration(c.WindowS)*time.Second && u >= 0 && u <= loss*c.Better {
			return set(true, "TCP loses %.1f%%, UDP %.1f%%", loss, u)
		}
		return false
	}
	if !s.good.IsZero() && now.Sub(s.good) >= time.Duration(c.BackS)*time.Second {
		return set(false, "TCP healthy for %ds (loss %.1f%%)", c.BackS, loss)
	}
	if full && loss >= 0 && u >= c.LossPct && loss <= u*c.Better {
		return set(false, "UDP loses %.1f%%, TCP %.1f%%", u, loss)
	}
	return false
}
