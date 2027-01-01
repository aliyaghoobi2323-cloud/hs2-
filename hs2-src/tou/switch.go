package tou

import (
	"fmt"
	"os"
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
	steadyUp      = 5 * time.Minute  // an opening shorter than this is a flap (Switch.backoff)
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

	// Twice (HS2_VIA_DIAL2): on auto, one failed dial inside a carrier that
	// hears its peer is a loss like any other (its link goes over TCP and that
	// is all); a second one begun after it, with none that worked between, says
	// hs2 is not reachable there.
	Twice    bool
	Spared   int       // failed dials that changed nothing
	firstBad time.Time // the failure waiting for a second one
	via      string    // of the last Tick

	// Score (HS2_VIA_SCORE): the loss of TCP and of UDP is that of both sides
	// weighed by the bytes the users really move each way, not the worse
	// side's: a route that is bad one way only is bad the other way inside the
	// other carrier, and the worse side says the same of both.
	Score bool
	tw    [2]Win // TCP, UDP by side
	uw    [2]Win
	bytes [2]float64 // of the users by side, halved every few windows
	bytAt time.Time
	win   time.Duration // the window of the last Tick

	// Repair: the carrier makes up for lost packets now (fec.go). What it was
	// measured to lose with that is what its links will see, and the load
	// balancer leaves a path of plain TCP at 3 %: waiting for LossPct would keep
	// such a path out of use with a carrier at hand that loses nothing.
	Repair bool
	burst  pathBursts // switch_burst.go

	// Of a path with two carriers (Tick3, switch3.go).
	GRE    bool // this one is GRE
	deaths int  // while in use, forgotten after deathsFor
	diedAt time.Time
	left   int // for the other carrier, which had no bad side (oneSided)
	leftAt time.Time
	fails  int       // TCP probes in a row that did not get through (on the UDP one)
	failAt time.Time // the first of them began

	flaps  int       // openings that did not last steadyUp, in use or not
	flapAt time.Time // the last of them ended
	shut   time.Time // the carrier does not get through since; a short opening does not end it
	opened time.Time // it gets through since

	heal heal // heal83.go

	// switch_fine.go
	fine, ftcp fineRec // of this carrier, of TCP
	rtt        float64 // ms, smoothed
	trial      bool    // in use by the fine rule
	quietAt    time.Time
	probeAt    time.Time // the last failed probe began

	shelter bool // on TCP only because no carrier was open (shelter.go)
	outs    int  // times the path left that shelter ...
	outAt   time.Time

	// switch_full.go
	line           fullLine
	rttNow         float64 // of this carrier, as last told; 0: nothing told
	rawUp, rawDown float64 // before repair, percent; rawUp -1: not known
	rawDownAt      time.Time
}

// viaFlap: HS2_VIA_FLAP=0: a carrier that opens for seconds again and again
// waits no longer than after one death, and a restart forgets its deaths.
var viaFlap = os.Getenv("HS2_VIA_FLAP") != "0"

// asks is the TCP loss at which this carrier may take over.
func (s *Switch) asks(c AutoConf) float64 {
	if viaRepair && s.Repair {
		return min(c.LossPct, max(repairAsks, 1.5*c.BackLossPct))
	}
	return c.LossPct
}

// viaRepair: HS2_VIA_REPAIR=0: a carrier that repairs waits for LossPct too.
var viaRepair = os.Getenv("HS2_VIA_REPAIR") != "0"

const repairAsks = 3.0

// backoff doubles a wait for the second short opening and each after it.
func (s *Switch) backoff(d time.Duration) time.Duration {
	if !viaFlap {
		return d
	}
	return d << min(max(s.flaps-1, 0), 3)
}

// Shut is since when the carrier does not get through (zero: it does), and how
// often it opened for a short time only.
func (s *Switch) Shut() (since time.Time, flaps int) { return s.shut, s.flaps }

// Settle is how long a fixed carrier must be open before its next use.
func (s *Switch) Settle() time.Duration {
	if s.died || viaFlap && s.flaps > 0 {
		return s.backoff(udpResettle)
	}
	return udpSettle
}

// Restore takes over what Shut said in the process before.
func (s *Switch) Restore(now, shut time.Time, flaps int) {
	if viaFlap {
		s.shut, s.flaps, s.flapAt, s.died = shut, flaps, now, !shut.IsZero() && !s.On
	}
}

// TCPShut is since when plain TCP lets nothing through, zero: it does.
func (s *Switch) TCPShut(now time.Time) time.Time {
	if s.tcpDead(now) {
		return s.failAt
	}
	return time.Time{}
}

// Moved notes the users' bytes on the path, whatever carried them.
func (s *Switch) Moved(now time.Time, d time.Duration, down, up uint64) {
	if now.Sub(s.bytAt) > winKeep*d {
		s.bytes[0], s.bytes[1], s.bytAt = s.bytes[0]/2, s.bytes[1]/2, now
	}
	s.bytes[0] += float64(down)
	s.bytes[1] += float64(up)
}

// UDPSent notes packets a side (0 Kharej) sent through the carrier and lost.
func (s *Switch) UDPSent(now time.Time, c AutoConf, side int, n, bad uint64) {
	s.uw[side&1].Add(now, time.Duration(c.WindowS)*time.Second, float64(n), float64(bad))
	s.fine.add(now, side&1, float64(n), float64(bad))
}

// UpFor is how long the carrier has been usable without a break.
func (s *Switch) UpFor(now time.Time) time.Duration {
	if s.upSince.IsZero() {
		return 0
	}
	return now.Sub(s.upSince)
}

// DropTCP forgets what plain TCP lost: its links run the other way now.
func (s *Switch) DropTCP() {
	s.tcp, s.tw, s.burst.side, s.ftcp = [2]lossWin{}, [2]Win{}, [2]burstSide{}, fineRec{}
}

// Sides is each side's loss of TCP and of UDP in percent, -1 unknown.
func (s *Switch) Sides(now time.Time, c AutoConf) (tcp, udp [2]float64) {
	d := time.Duration(c.WindowS) * time.Second
	for i := range tcp {
		tcp[i], udp[i] = -1, -1
		if p, n := s.tw[i].Loss(now, d, switchMinSegs); n >= switchMinSegs {
			tcp[i] = p
		}
		if p, n := s.uw[i].Loss(now, d, switchMinSegs); n >= switchMinSegs {
			udp[i] = p
		}
	}
	return
}

// weighed is the two sides as one number, -1 while a side is not known.
func (s *Switch) weighed(p [2]float64) float64 {
	if p[0] < 0 || p[1] < 0 {
		return -1
	}
	w := Weights(s.bytes[0], s.bytes[1])
	return w[0]*p[0] + w[1]*p[1]
}

// TCP notes segments sent and resent over plain TCP on the path (dir 0 by
// Kharej, 1 by Iran).
func (s *Switch) TCP(now time.Time, dir int, segs, resent uint64) {
	s.tcp[dir&1].add(now, float64(segs), float64(resent))
	s.burst.tcp(now, dir&1, float64(segs), float64(resent))
	s.ftcp.add(now, dir&1, float64(segs), float64(resent))
	if viaFull {
		s.line.pend.segs[dir&1] += float64(segs)
		s.line.pend.bad[dir&1] += min(float64(resent), float64(segs))
	}
	if s.Score {
		s.tw[dir&1].Add(now, s.win, float64(segs), float64(resent))
	}
}

// DialFailed: hs2 could not be reached inside a carrier that looks usable: TCP
// for a minute. A dial gives up (2 s) before the carrier counts as down (3 s
// and more), so most failures are the carrier's own death: silent says it
// already hears nothing, and Tick forgets a failure that a death follows. Then
// only the carrier's recovery counts, not the minute on top.
func (s *Switch) DialFailed(now time.Time, silent bool) { s.DialFailedFrom(now, now, silent) }

// DialOK: a link came up inside the carrier.
func (s *Switch) DialOK() { s.firstBad, s.heal.refAt, s.heal.refN = time.Time{}, time.Time{}, 0 }

// DialFailedFrom is DialFailed of a dial begun at start.
func (s *Switch) DialFailedFrom(start, now time.Time, silent bool) {
	if silent {
		if s.badTill.Before(now) { // off at the next tick, no more
			s.badTill, s.badAt, s.heal.silent = now.Add(rxFresh), now, true
		}
		return
	}
	if s.On && (s.Twice && s.via == "auto" || !s.heal.answered.IsZero() && now.Sub(s.heal.answered) < refusedNew) {
		if s.firstBad.IsZero() || start.Before(s.firstBad) {
			if s.firstBad.IsZero() {
				s.firstBad = now
			}
			s.Spared++
			return
		}
		s.firstBad = time.Time{}
	}
	s.badTill, s.badAt, s.heal.silent = now.Add(dialBad), now, false
}

// Silent: the carrier has heard nothing for longer than its pings' interval
// explains; its state may still say up.
func (s *Status) Silent(now time.Time) bool {
	return s == nil || s.LastRxMs < 0 || s.LastRxMs+now.UnixMilli()-s.UpdatedMs > rxFresh.Milliseconds()+1000
}

// TCPLoss is the worse direction's loss (Score: both, weighed), -1 unknown.
func (s *Switch) TCPLoss(now time.Time, c AutoConf) (pct float64, full bool) {
	if s.Score {
		t, _ := s.Sides(now, c)
		if pct = s.weighed(t); pct >= 0 {
			for i := range s.tcp { // full: as below, the samples cover the window
				_, f := s.tcp[i].loss(now, time.Duration(c.WindowS)*time.Second, 1)
				full = full || f
			}
		}
		return
	}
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
	if s.Score {
		_, u := s.Sides(now, c)
		return s.weighed(u)
	}
	p, _ := s.udp.loss(now, time.Duration(c.WindowS)*time.Second, 1)
	return p
}

// Tick decides. via: tcp, udp, gre (as udp) or auto; usable: the carrier's health now;
// udpLoss its worse direction's loss in percent. It reports a change.
func (s *Switch) Tick(now time.Time, via string, c AutoConf, usable bool, udpLoss float64) bool {
	usable, loss, full := s.health(now, via, c, usable, udpLoss)
	bursty, win := s.Bursty(now), time.Duration(c.WindowS)*time.Second
	if bursty {
		s.good = time.Time{}
	}
	set := func(on bool, f string, a ...any) bool { return s.set(now, on, fmt.Sprintf(f, a...)) }
	if s.On && !usable {
		if s.offByDial(now) {
			return set(false, "hs2 does not answer inside %s", s.wordOf(via))
		}
		s.died = true
		defer func() { s.shelter = via == "auto" }()
		if via == protoGRE || s.GRE {
			return set(false, "GRE does not get through")
		}
		return set(false, "UDP does not get through")
	}
	if (via == "udp" || via == protoGRE || via == "auto") && s.dialBack(usable) {
		return s.set(now, true, s.backWhy(s.wordOf(via)))
	}
	up := time.Duration(-1)
	if usable {
		up = now.Sub(s.upSince)
	}
	switch via {
	case "udp", protoGRE:
		if !s.On && up >= s.Settle() {
			return set(true, "set to %s", via)
		}
		return false
	case "auto":
	default:
		if s.On {
			return set(false, "set to tcp")
		}
		return false
	}
	if to := s.leaveShelter(now, c, loss, false, s); to != nil {
		return set(true, shelterWhy, to.word())
	}
	if !s.Since.IsZero() && now.Sub(s.Since) < time.Duration(c.HoldS)*time.Second {
		return false
	}
	u, word := s.UDPLoss(now, c), s.word()
	if !s.On {
		if full && loss >= s.asks(c) && up >= s.backoff(time.Duration(c.WindowS)*time.Second) && u >= 0 && u <= loss*c.Better {
			return set(true, "TCP loses %.1f%%, %s %.1f%%", loss, word, u)
		}
		if bursty && up >= s.backoff(win) && u >= 0 && u < c.LossPct && s.burstTakes(now, s.Since, burstWait(now, s), win) {
			return set(true, burstWhy+", %s %.1f%%", word, u)
		}
		return false
	}
	if !s.good.IsZero() && now.Sub(s.good) >= time.Duration(c.BackS)*time.Second && s.tcpNoWorse(now, s) {
		return set(false, "TCP healthy for %ds (loss %.1f%%)", c.BackS, loss)
	}
	if s.burstLeaves(now, win) {
		return set(false, "%s loses more than TCP (%.1f%%)", word, u)
	}
	if full && loss >= 0 && u >= c.LossPct && loss <= u*c.Better {
		return set(false, "%s loses %.1f%%, TCP %.1f%%", word, u, loss)
	}
	return false
}

func (s *Switch) wordOf(via string) string {
	if via == protoGRE {
		return "GRE"
	}
	return s.word()
}

func (s *Switch) word() string {
	if s.GRE {
		return "GRE"
	}
	return "UDP"
}

func (s *Switch) set(now time.Time, on bool, why string) bool {
	s.On, s.Since, s.Why, s.trial, s.shelter = on, now, why, false, false
	s.good, s.firstBad = time.Time{}, time.Time{}
	if on {
		s.heal.byDial, s.heal.proved, s.heal.refAt, s.heal.refN = false, false, time.Time{}, 0
	}
	return true
}

// health takes in what the last second said: whether the carrier can be used,
// and TCP's loss.
func (s *Switch) health(now time.Time, via string, c AutoConf, usable bool, udpLoss float64) (ok bool, loss float64, full bool) {
	s.win, s.via = time.Duration(c.WindowS)*time.Second, via
	if !usable && now.Sub(s.badAt) < dialDeadIn {
		s.badTill = time.Time{}
	}
	if s.heal.raw = usable; !usable && s.heal.byDial { // it died after all: as any death
		s.heal.byDial, s.heal.proved, s.died = false, false, true
	}
	switch { // the carrier by itself, whatever the dials inside it say
	case usable && s.opened.IsZero():
		s.opened = now
	case usable && now.Sub(s.opened) >= udpResettle:
		s.shut = time.Time{}
	case !usable:
		if !s.opened.IsZero() && now.Sub(s.opened) < steadyUp {
			s.flaps, s.flapAt = s.flaps+1, now
		}
		if s.opened = (time.Time{}); s.shut.IsZero() {
			s.shut = now
		}
	}
	if s.heal.byDial && !s.heal.proved && !now.Before(s.badTill) {
		s.died = true // no proof within the minute: the waits of before
	}
	usable = usable && !now.Before(s.badTill)
	if s.flaps > 0 && now.Sub(s.flapAt) > deathsFor {
		s.flaps = 0
	}
	if !usable {
		s.upSince, s.udp, s.uw = time.Time{}, lossWin{}, [2]Win{}
		s.fine.drop()
	} else {
		if s.upSince.IsZero() {
			s.upSince = now
		}
		s.udp.add(now, 1, udpLoss/100)
	}
	loss, full = s.TCPLoss(now, c)
	if loss >= 0 && loss < c.BackLossPct {
		if s.good.IsZero() {
			s.good = now
		}
	} else {
		s.good = time.Time{}
	}
	return usable, loss, full
}
