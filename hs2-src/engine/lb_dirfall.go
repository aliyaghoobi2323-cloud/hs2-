package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l95 HS2_L95_DIRFALL: an emergency way for a path whose carrier is closed.
//
// The fault (production 2027-01-01): on some address pairs whatever the DIALING
// side of a TCP connection sends is lost after the first few KB, while the
// handshake and the ping are fine. Such a path lives in a GRE or UDP carrier;
// when that closes, its links fall back to plain TCP in the configured
// direction, come up, and carry nothing. TCP dialed from the other end works.
//
// While a path has no carrier, Kharej measures plain TCP with a short transfer
// each way (ProbePath). Two failed ones in a row in the set direction and a
// clean one in the other: new links go the other way (DirFall, pure state,
// one per path). Three clean ones in the set direction, or the carrier, end it.
//
// The other direction of a "reverse" path needs connections from Iran: while
// its carrier is closed Iran parks them at Kharej's direct listener, with a
// wish of their own (dirFall), and only when Kharej said in the carrier block
// that it knows this (TouBlock.Fall): an older one would take it for "direct".

const (
	dirFall     = "fallback" // directPath.want: parked for an emergency only
	helloFall   = 2          // ... in the hello
	helloProbe  = 0x10       // the edge takes directProbe on its parked connections
	directProbe = 'P'        // instead of directStart: measure, and close
)

// times of DirFall
const (
	fallFirst = 4 * time.Second  // the carrier is closed at least this long
	fallTO    = 4 * time.Second  // a transfer that takes longer failed
	fallFast  = 2 * time.Second  // between two probes while it is undecided
	fallSlow  = 15 * time.Second // ... and afterwards
	fallQuick = 12               // fast probes in a row, then slow ones
	fallFresh = 20 * time.Second // the other direction's clean probe is no older
	fallHold  = time.Minute      // least time in the other direction, doubled when it comes again soon
	fallMax   = 30 * time.Minute // ... at most
	fallKeep  = 10 * time.Minute // remembered while the carrier works
	fallBadN  = 2                // failed in a row: dead
	fallGoodN = 3                // clean in a row: well again
	fallBad   = 15.0             // % lost: as good as failed
	fallGood  = 5.0              // % lost at most: clean
)

// FallSide is what the probes of one direction said last.
type FallSide struct {
	bad, good int
	at        time.Time // of the last result
	loss      float64   // of the worse side, -1: it did not get through
	half      bool      // what Kharej sent arrived, what Iran sent did not
	why       string
	next      time.Time
	busy      int // under way: two at a time, so that two failures take 6 s and not 8
	fast      int
}

// Dead: it did not get through, more than once in a row.
func (s *FallSide) Dead() bool { return s.bad >= fallBadN }

func (s *FallSide) text(name string) string {
	switch {
	case s.at.IsZero():
		return name + " TCP is not measured yet"
	case s.loss >= fallBad:
		return fmt.Sprintf("%s TCP loses %.0f%%", name, s.loss)
	case s.loss >= 0:
		return fmt.Sprintf("%s TCP works (loss %.0f%%)", name, s.loss)
	case s.half:
		return name + " TCP passes only downloads"
	case s.why != "":
		return name + " TCP: " + s.why
	}
	return name + " TCP does not get through"
}

// DirFall is one path's state. Set: the configured direction, Oth: the other.
type DirFall struct {
	On       bool // new links go the other way
	Since    time.Time
	Set, Oth FallSide
	closed   time.Time // no carrier since (zero: it has one)
	open     time.Time // it has one since
	hold     time.Duration
	ended    time.Time

	// lb_l105_fallsplit.go
	Split   bool      // neither direction works: new links are split ones
	noSplit time.Time // not tried again before
	pairs   int       // split links made when last looked
	pairAt  time.Time // none made since (zero: some were)
}

// Closed tells whether the path has no carrier now.
func (f *DirFall) Closed(now time.Time, closed bool) {
	switch {
	case !closed && f.open.IsZero():
		f.open, f.closed = now, time.Time{}
		f.Set.reset()
		f.Oth.reset()
	case !closed && now.Sub(f.open) > fallKeep:
		*f = DirFall{open: f.open}
	case closed && f.closed.IsZero():
		f.closed, f.open = now, time.Time{}
		f.Set.reset()
		f.Oth.reset()
	}
}

// Shut: the path has no carrier, since when.
func (f *DirFall) Shut() time.Time { return f.closed }

func (s *FallSide) reset() {
	*s = FallSide{busy: s.busy}
}

// Due says which directions to probe now.
func (f *DirFall) Due(now time.Time) (set, oth bool) {
	if f.closed.IsZero() {
		return
	}
	due := func(s *FallSide) bool {
		if s.busy > 1 || now.Before(s.next) {
			return false
		}
		s.busy++
		s.next = now.Add(fallSlow)
		if s.fast < fallQuick {
			s.next = now.Add(fallFast)
		}
		return true
	}
	set = due(&f.Set)
	if f.Split { // Iran has nothing parked that takes a test
		return
	}
	if f.On || f.Set.at.IsZero() || f.Set.bad > 0 { // a path that is well is not asked about the other way
		oth = due(&f.Oth)
	}
	return
}

// Result takes a probe that began at start. why: it could not be made at all.
func (f *DirFall) Result(now, start time.Time, oth bool, p PathProbe, err error, why string) {
	s := &f.Set
	if oth {
		s = &f.Oth
	}
	s.busy = max(s.busy-1, 0) // the state may have been made anew since
	if f.closed.IsZero() || start.Before(f.closed) {
		return // of before the carrier opened and closed again
	}
	s.at, s.why, s.half = now, why, err != nil && p.Half
	s.loss = -1
	if err == nil {
		r := func(n, re uint64) float64 { return 100 * float64(re) / float64(max(n, 1)) }
		s.loss = max(r(p.Down, p.DownRe), r(p.Up, p.UpRe))
	}
	switch {
	case why != "" && !oth: // not measured; with none parked at all the hub itself goes back to reverse
	case s.loss < 0 || s.loss >= fallBad:
		s.bad, s.good = s.bad+1, 0
	case s.loss <= fallGood:
		s.bad, s.good = 0, s.good+1
	default:
		s.bad, s.good = 0, 0
	}
	// at full pace while it is open what to do: the set direction failed and
	// nothing is used in its place
	if s.bad == 0 || f.On && oth && s.bad > fallBadN {
		s.fast = fallQuick
		s.next = now.Add(fallSlow)
	} else if s.bad == 1 {
		s.fast = 0
		if t := now.Add(fallFast); t.Before(s.next) {
			s.next = t
		}
	} else {
		s.fast++
	}
}

// Step decides; changed: On is not what it was.
func (f *DirFall) Step(now time.Time) (changed bool) {
	if f.closed.IsZero() {
		return false
	}
	if f.Split {
		return false
	}
	if !f.On {
		if now.Sub(f.closed) < fallFirst || !f.Set.Dead() || f.Oth.good == 0 || now.Sub(f.Oth.at) > fallFresh {
			return false
		}
		f.hold = max(f.hold, fallHold)
		if !f.ended.IsZero() && now.Sub(f.ended) < fallKeep {
			f.hold = min(2*f.hold, fallMax)
		} else {
			f.hold = fallHold
		}
		f.On, f.Since = true, now
		return true
	}
	switch {
	case f.Oth.Dead() && f.Set.good > 0: // at once
	case f.Oth.bad > fallBadN && f.Set.at.After(f.Since): // neither: as configured
	case f.Set.good >= fallGoodN && now.Sub(f.Since) >= f.hold:
	default:
		return false
	}
	f.On, f.Since, f.ended = false, now, now
	return true
}

// Text is the path's line in the status; set: its direction is direct. none:
// why there is no other direction here ("" there is).
func (f *DirFall) Text(now time.Time, set bool, none string) string {
	if f.closed.IsZero() {
		return ""
	}
	a, b := dirWord(set), dirWord(!set)
	s := "no carrier open; " + f.Set.text(a)
	switch {
	case f.Split:
		return fmt.Sprintf("emergency: %s, %s; new links are split ones until the carrier or %s TCP works", s, f.Oth.text(b), a)
	case f.On:
		return fmt.Sprintf("emergency: %s; new links go over %s TCP until the carrier or %s TCP works", s, b, a)
	case f.Set.bad == 0:
		return s
	case none != "":
		return s + "; no other direction to use: " + none
	case f.Oth.half:
		return s + "; " + f.Oth.text(b) + ": not used"
	}
	return s + "; " + f.Oth.text(b)
}

// ---- the hub ---------------------------------------------------------------------

// SetFall: new links of path local>remote ("exitIP", "iranIP") run direct or
// not whatever is set, until on is false. An auto path: see Emergency.
func (h *DirectHub) SetFall(local, remote string, on, direct bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if k := local + ">" + remote; !on {
		delete(h.fall, k)
	} else {
		if h.fall == nil {
			h.fall = map[string]bool{}
		}
		h.fall[k] = direct
	}
}

// fallLocked: local "" or "*" is the default route, as in pathLocked.
func (h *DirectHub) fallLocked(local, remote string) (direct, on bool) {
	if len(h.fall) == 0 {
		return
	}
	if local != "" && local != "*" {
		direct, on = h.fall[local+">"+remote]
		return
	}
	for k, d := range h.fall {
		if strings.HasSuffix(k, ">"+remote) {
			return d, true
		}
	}
	return
}

// Emergency turns an auto path to its other direction (DirFall decided it);
// false: it is not one.
func (h *DirectHub) Emergency(local, remote, why string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	k, p := h.pathLocked(local, remote)
	if p == nil || p.want != DirAuto {
		return false
	}
	h.flipLocked(k, p, h.now(), why)
	return true
}

// SetDir is the direction the path is set to now, an auto path's present one.
func (h *DirectHub) SetDir(local, remote string) (direct bool) {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p == nil {
		return false
	}
	w := p.want
	if w == DirSplit && p.fell { // for now only: lb_l105_fallsplit.go
		w = p.was
	}
	return w == DirDirect || w == DirAuto && p.direct
}

var ErrNoDirect = errors.New("no connection from the Iran side")

// ProbeDirect is ProbePath over a connection Iran has parked here.
func (h *DirectHub) ProbeDirect(ctx context.Context, local, remote string, wait time.Duration) (PathProbe, error) {
	car, err := h.take(ctx, local, remote, wait, []byte{directProbe})
	if err != nil {
		return PathProbe{}, ErrNoDirect
	}
	return probeOn(ctx, car)
}

// ProbeFall is ProbePath with DirFall's patience.
func ProbeFall(ctx context.Context, dial func(context.Context) (*tlscarrier.Carrier, error)) (PathProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, fallTO) // of the handshake too: that alone may pass what gets through
	defer cancel()
	return ProbePath(ctx, func() (*tlscarrier.Carrier, error) { return dial(ctx) })
}

// Falling: the path is in an emergency now.
func (h *DirectHub) Falling(local, remote string) (direct, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fallLocked(local, remote)
}

// ProbeDirectFall is ProbeDirect with DirFall's patience, from the moment there
// is a connection: Iran parks the first one a few seconds after the carrier closed.
func (h *DirectHub) ProbeDirectFall(ctx context.Context, local, remote string) (PathProbe, error) {
	car, err := h.take(ctx, local, remote, fallTO, []byte{directProbe})
	if err != nil {
		return PathProbe{}, ErrNoDirect
	}
	ctx, cancel := context.WithTimeout(ctx, fallTO)
	defer cancel()
	return probeOn(ctx, car)
}

// ---- the balancer -----------------------------------------------------------------

// DirTurned: the new links of the path run the other way from now on. What was
// measured there was about the other direction, and until the path has a carrier
// again the links that still run the old way do not count for it (as after a
// change of carrier), so it is filled and judged by its new ones. It returns how many live plain
// links still run the old way.
func (b *LB) DirTurned(name string, direct bool) (old int) {
	return b.PathTurned(name, dirWord(direct)) // lb_l105_way.go
}

// ---- Iran's steering --------------------------------------------------------------

// Kharej decides; Iran sees that it did by the first direct link on a path it
// parks for an emergency. What its judges hold against the path (by then it is
// cut) was about the other direction: it goes, as after a change of carrier
// (turnTickLocked), and the links that still run the old way count no more.

const tcpFell = "tcp direct" // edgeCarrier's word for it

var fallParked sync.Map // "iranIP>exitIP": when Iran last wanted such parked connections

// fellOld: ml does not run the way its path does in an emergency: its silence
// says nothing of the links that do. Caller holds m.mu.
func (m *LinkManager) fellOld(path string, ml *managedLink) bool {
	return m.steer != nil && m.steer.carrier[path] == tcpFell && ml.mtr != nil && wrongCarrier(ml.mtr)
}

// fellLocked: the paths in an emergency (fallPathLocked). Caller holds m.mu.
func (m *LinkManager) fellLocked(st *lbSteerState, now time.Time) map[string]bool {
	var out map[string]bool
	for _, ml := range m.links {
		if ml.mtr == nil || !newWay(ml.mtr) || out[ml.mtr.path] || !ml.link.Alive() {
			continue
		}
		if m.fallPathLocked(ml.mtr.path, now) {
			if out == nil {
				out = map[string]bool{}
			}
			out[ml.mtr.path] = true
		}
	}
	for k := range out {
		if st.carrier[k] == tcpFell {
			continue // the reverse links made since then are the way back
		}
		for _, ml := range m.links {
			if ml.mtr != nil && ml.mtr.path == k && !ml.mtr.udp && !newWay(ml.mtr) {
				ml.mtr.dirLeft.Store(true)
			}
		}
	}
	return out
}

// newWay: a plain link Iran had a part in opening.
func newWay(m *linkMeter) bool { return !m.udp && (m.direct || m.split) }
