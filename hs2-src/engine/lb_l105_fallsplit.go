package engine

import (
	"context"
	"io"
	"slices"
	"time"
)

// l105, with HS2_L95_DIRFALL=1 on both sides: split as the emergency way of a
// path whose carrier is closed and whose plain TCP gets through in neither
// direction (what the side that opened a connection sends is lost, whichever
// side that is). On a split link each side sends only on the connection the
// other one opened.
//
// Kharej decides (DirFall.StepSplit), Iran must park for it, and Kharej may
// have no working link of the path to say so on. It says it on a connection
// Iran has parked there:
//
//	Kharej -> Iran  'W'          (instead of directStart) park for split now
//	Iran   -> Kharej "HS2D" 3 3  (lb_split.go; 3: for an emergency)
//	Kharej -> Iran  'E'          (instead of 'K' or 'S') no more
//
// Iran takes 'W' only on a connection whose hello had helloSplit, and sends
// that bit only when Kharej said in the carrier block that it knows all this
// (TouBlock.FallSplit, an optional field: an older side passes over it).

const (
	helloSplit    = 0x20 // in the hello: the edge takes splitAsk
	splitAsk      = 'W'
	splitEnd      = 'E'
	splitWishFall = 3
)

const (
	splitTry  = 30 * time.Second // no pair made in this time: split does not work here either
	splitRest = 5 * time.Minute  // ... and is not tried again before
	splitKeep = 5 * time.Minute  // 'E' is the answer for this long after the end
)

// StepSplit decides about split, after Step did nothing. can: Iran takes
// splitAsk on this path; pairs: split links made there so far; way: a test in
// the other direction is possible at all.
func (f *DirFall) StepSplit(now time.Time, can bool, pairs int) (changed bool) {
	if f.closed.IsZero() {
		return false
	}
	if !f.Split {
		if f.On || !can || now.Sub(f.closed) < fallFirst || !f.Set.Dead() || !f.Oth.Dead() && !f.Oth.half || now.Before(f.noSplit) {
			return false
		}
		f.hold = max(f.hold, fallHold)
		if !f.ended.IsZero() && now.Sub(f.ended) < fallKeep {
			f.hold = min(2*f.hold, fallMax)
		} else {
			f.hold = fallHold
		}
		f.Split, f.Since, f.pairs, f.pairAt = true, now, pairs, now
		return true
	}
	if pairs != f.pairs {
		f.pairs, f.pairAt = pairs, time.Time{}
	}
	switch {
	case !f.pairAt.IsZero() && now.Sub(f.pairAt) > splitTry:
		f.noSplit = now.Add(splitRest)
	case f.Set.good >= fallGoodN && now.Sub(f.Since) >= f.hold:
	default:
		return false
	}
	f.Split, f.Since, f.ended = false, now, now
	return true
}

// AdoptSplit: this process finds the path in such an emergency (a restart).
func (f *DirFall) AdoptSplit(now time.Time, pairs int) {
	if !f.Split && !f.closed.IsZero() {
		f.Split, f.Since, f.hold, f.pairs, f.pairAt = true, now, fallHold, pairs, now
	}
}

// ---- Kharej ------------------------------------------------------------------------

// CanSplit: Iran takes splitAsk on path local>remote; pairs: see StepSplit.
func (h *DirectHub) CanSplit(local, remote string) (can bool, pairs int) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, p := h.pathLocked(local, remote); p != nil {
		return p.askable && h.now().Sub(p.last) <= directGrace, p.pairs
	}
	return
}

// SplitFallen: the path's wish for split is one of an emergency.
func (h *DirectHub) SplitFallen(local, remote string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	return p != nil && p.want == DirSplit && p.fell
}

// AskSplit tells Iran to park for split on the path.
func (h *DirectHub) AskSplit(ctx context.Context, local, remote string) error {
	h.mu.Lock()
	k, _ := h.pathLocked(local, remote)
	delete(h.ended, k)
	h.mu.Unlock()
	car, err := h.take(ctx, local, remote, 3*time.Second, []byte{splitAsk})
	if err != nil {
		return err
	}
	go func() { // Iran closes it when it has read the word
		c := car.RawConn()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var b [1]byte
		io.ReadFull(c, b[:])
		car.Close()
	}()
	return nil
}

// EndSplit ends the emergency: Iran parks as it is set again.
func (h *DirectHub) EndSplit(local, remote string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	k, p := h.pathLocked(local, remote)
	if h.ended == nil {
		h.ended = map[string]time.Time{}
	}
	h.ended[k] = h.now()
	if p == nil || p.want != DirSplit || !p.fell {
		return
	}
	for _, x := range p.q {
		h.n--
		go func() {
			c := x.car.RawConn()
			c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			c.Write([]byte{splitEnd})
			x.car.Close()
		}()
	}
	p.q, p.fell, p.want = nil, false, p.was
}

// ---- Iran --------------------------------------------------------------------------

func askKey(t DirectTarget) string { return t.Local + ">" + t.Addr }

func (k *DirectKeeper) asked(t DirectTarget, on bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, was := k.ask[askKey(t)]; was == on {
		return
	}
	if k.ask == nil {
		k.ask = map[string]bool{}
	}
	if on {
		k.ask[askKey(t)] = true
		k.Log("lb direct: %s > %s: emergency: the Kharej server asks for split, neither direction of plain TCP gets through", t.Local, t.Addr)
	} else {
		delete(k.ask, askKey(t))
		k.Log("lb direct: %s > %s: emergency split over", t.Local, t.Addr)
	}
	k.askN.Add(1)
}

// emergencySplit turns the targets Kharej asked it for into split ones.
func (k *DirectKeeper) emergencySplit(l []DirectTarget) []DirectTarget {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.ask) == 0 {
		return l
	}
	l = slices.Clone(l)
	here := map[string]bool{}
	for i := range l {
		if x := askKey(l[i]); k.ask[x] && l[i].AskSplit && !l[i].Split {
			here[x] = true
			l[i].Split, l[i].Fall, l[i].Probe, l[i].Auto = true, true, false, false
		}
	}
	for x := range k.ask { // the carrier is back, or the address was set otherwise
		if !here[x] {
			delete(k.ask, x)
			k.Log("lb direct: %s: emergency split over, the path has its carrier again or is set otherwise", x)
		}
	}
	return l
}
