package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// dir=split (tlscarrier/split.go): a link of the path is two TCP connections,
// one opened by each side, and each side sends only on the one the other
// opened. Iran parks its half like a direct connection (lb_direct.go), with a
// hello of version 3:
//
//	Iran   -> Kharej  "HS2D" 3 2           (version, wish split)
//	Kharej -> Iran    'K'                  (taken: this Kharej knows split)
//	Kharej -> Iran    'S' [id 16]          (a link is wanted)
//
// and Kharej then opens the other half, whose auth record carries the id. A
// Kharej without this code closes a hello of version 3 at once, the path stays
// reverse and the status of the Iran side says so. Kharej never begins: an
// Iran without this code never sends the hello.
//
// When Iran cannot keep connections parked, the path falls back to reverse
// after directGrace as a direct one does.

const (
	// DirSplit: each side sends on the connection the other one opened.
	DirSplit = "split"

	splitHelloVer = 3 // 2: of builds that did not know splitHalfOn (lb_splithalf.go), never released
	splitWish     = 2
	splitTaken    = 'K'
	splitStart    = 'S'
	splitMinLife  = 3 * time.Second // closed sooner, without splitTaken: an older Kharej
)

// ---- exit ------------------------------------------------------------------------

// Split reports whether the next link of path local>remote should be a split
// one: Iran wishes it and keeps connections parked.
func (h *DirectHub) Split(local, remote string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p == nil {
		return h.keptWishLocked(local, remote) == DirSplit
	}
	return p.want == DirSplit && (len(p.q) > 0 || h.now().Sub(p.last) <= directGrace)
}

// SplitWish is Split for the links that are up; known false: nothing is known
// of the path.
func (h *DirectHub) SplitWish(local, remote string) (split, known bool) {
	if h == nil {
		return false, false
	}
	h.mu.Lock()
	_, p := h.pathLocked(local, remote)
	h.mu.Unlock()
	return h.Split(local, remote), p != nil
}

// DialSplit makes a split link of path local>remote: it takes a parked
// connection, names the pair on it and opens the other half with dial, from
// the address the first one came to.
func (h *DirectHub) DialSplit(ctx context.Context, local, remote string, wait time.Duration, dial func(from string, id []byte) (*tlscarrier.Carrier, error)) (*tlscarrier.Carrier, error) {
	id := tlscarrier.NewSplitID()
	b, err := h.take(ctx, local, remote, wait, append([]byte{splitStart}, id...))
	if err != nil {
		return nil, err
	}
	from, _ := pathIPs(connPathKey(b.RawConn()))
	a, err := dial(from, id)
	if err != nil {
		b.Close()
		h.splitDone(local, remote, err)
		return nil, err
	}
	if !connUp(b) {
		tlscarrier.DropHalf(a)
		b.Close()
		err = errors.New("the Iran side's connection of the pair ended")
		h.splitDone(local, remote, err)
		return nil, err
	}
	h.splitDone(local, remote, nil)
	return tlscarrier.JoinSplit(a, b), nil
}

func (h *DirectHub) splitDone(local, remote string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, p := h.pathLocked(local, remote); p != nil {
		if p.pairs++; err != nil {
			p.pairs--
			p.noPair++
			p.pairErr = err.Error()
		}
	}
}

// splitInfo is the status of a split path. Caller holds h.mu.
func (p *directPath) splitInfo(now time.Time) string {
	s := fmt.Sprintf("split: each side sends on the connection the other one opened; %d parked, %d links made, %d failed", len(p.q), p.pairs, p.noPair)
	if p.pairErr != "" {
		s += " (last: " + p.pairErr + ")"
	}
	if len(p.q) == 0 && now.Sub(p.last) > directGrace {
		s += "; reverse for now: no connection from the Iran side is waiting"
	}
	return s
}

// ---- edge ------------------------------------------------------------------------

// splitNote is what the edge knows of one split target.
type splitNote struct {
	at    time.Time
	taken bool
	why   string
}

func (k *DirectKeeper) noteSplit(t DirectTarget, taken bool, why string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.split == nil {
		k.split = map[string]splitNote{}
	}
	x := t.Local + ">" + t.Addr
	if o := k.split[x]; !taken && o.taken && time.Since(o.at) < directGrace {
		return // one of several slots failed
	}
	k.split[x] = splitNote{time.Now(), taken, why}
}

// SplitInfo is the status of this side's split addresses, "local>exit". It
// reads what run noted, never Targets: the status writer calls it while it
// holds the lock of the lb section, which Targets takes.
func (k *DirectKeeper) SplitInfo() map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string]string{}
	for _, t := range k.splitNow {
		n, ok := k.split[t.Local+">"+t.Addr]
		to := t.Addr
		if ap, err := netip.ParseAddrPort(t.Addr); err == nil {
			to = ap.Addr().String()
		}
		s := "split: not in use yet, reverse until then"
		switch {
		case ok && n.taken:
			s = "split: in use, the Kharej server takes this side's connections"
		case ok:
			s = "split: not in use, stays reverse: " + n.why
		}
		out[t.Local+">"+to] = s
	}
	return out
}

// SplitTurn: turn is whether a link of this path should give way because it is
// (not) split; known false: split has no part in it.
func (k *DirectKeeper) SplitTurn(path string, split bool) (turn, known bool) {
	if zduLinksMoved() {
		return false, split
	}
	lo, re := pathIPs(path)
	k.mu.Lock()
	defer k.mu.Unlock()
	at, ok := k.wanted[lo]
	if !ok || time.Since(at) > 5*time.Second || !k.splits[lo] { // not on split (any more)
		return split && ok && (time.Since(at) <= 5*time.Second || time.Since(at) > directGrace+5*time.Second), split
	}
	return !split && time.Since(k.works[lo+">"+re]) < directGrace, true
}

// parkSplit is parkOnce after the hello of a split target was sent: wait for
// the exit to take it and to want a link, then pair it.
func (k *DirectKeeper) parkSplit(ctx, run context.Context, t DirectTarget, car *tlscarrier.Carrier, serve func(*tlscarrier.Carrier, string)) (started bool, err error) {
	c := car.RawConn()
	parked := time.Now()
	c.SetReadDeadline(parked.Add(directLife + jitterDur(20*time.Second)/2))
	done := make(chan struct{})
	waiter := make(chan struct{})
	go func() {
		defer close(waiter)
		select {
		case <-ctx.Done():
			c.SetReadDeadline(time.Now())
		case <-done:
		}
	}()
	taken := false
	var b [1 + tlscarrier.SplitIDLen]byte
	_, err = io.ReadFull(c, b[:1])
	if err == nil && b[0] == splitEnd && t.Fall {
		taken = true
	}
	if err == nil && b[0] == splitTaken {
		taken = true
		k.accepted(t)
		k.noteSplit(t, true, "")
		if _, err = io.ReadFull(c, b[:1]); err == nil && b[0] == splitStart {
			_, err = io.ReadFull(c, b[1:])
		}
	}
	close(done)
	<-waiter
	if err == nil && b[0] == splitEnd && t.Fall { // lb_l105_fallsplit.go
		tlscarrier.DropHalf(car)
		k.asked(t, false)
		return true, nil
	}
	if err != nil {
		tlscarrier.DropHalf(car)
		if ne, ok := err.(net.Error); ok && ne.Timeout() && taken || ctx.Err() != nil {
			return false, nil
		}
		if taken && time.Since(parked) > splitMinLife {
			return false, nil // a restart, a handover: replace it
		}
		if !taken {
			err = errors.New("the Kharej server closed or ignored the split hello: its hs2 is older and does not know split, upgrade it")
			k.noteSplit(t, false, err.Error())
			if t.Fall { // an older one took its place
				k.asked(t, false)
			}
			return false, err
		}
		return false, fmt.Errorf("parked connection ended: %w", err)
	}
	if b[0] != splitStart {
		tlscarrier.DropHalf(car)
		return false, errors.New("unexpected start byte")
	}
	if zduLinksMoved() { // Kharej's half goes to the new process
		tlscarrier.DropHalf(car)
		return false, nil
	}
	c.SetReadDeadline(time.Time{})
	k.accepted(t)
	id := append([]byte(nil), b[1:]...)
	go func() {
		a, err := tlscarrier.AwaitSplit(run, id, tlscarrier.SplitWait)
		if err != nil {
			tlscarrier.DropHalf(car)
			if run.Err() == nil {
				k.Log("lb direct: %s > %s: %v", t.Local, t.Addr, err)
			}
			return
		}
		from, _, e := net.SplitHostPort(c.RemoteAddr().String())
		if e != nil {
			from = t.Addr
		}
		serve(tlscarrier.JoinSplit(car, a), from)
	}()
	return true, nil
}

// TurnSplit closes one idle link that is split while its path no longer wants
// that, or the other way round (TurnLinksOK).
func (b *LB) TurnSplit(want func(p LBPath) (split, ok bool)) string {
	return b.turnIdle(want, func(m *linkMeter) (bool, bool) { return m.split, !m.udp })
}
