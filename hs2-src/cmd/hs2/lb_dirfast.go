package main

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l103 HS2_L103_FASTDIR: dir=auto leaves a dead reverse direction early. How it
// is suspected, and what it takes: engine/lb_dirfast.go.
func (x *directExit) fastLoop(ctx context.Context, fc fileConfig, lb *engine.LB, key []byte, logf func(string, ...any)) {
	if !engine.DirFast() {
		return
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	w := &engine.AckWatch{}
	var mu sync.Mutex
	quiet := map[string]time.Duration{}
	next, said := map[string]time.Time{}, map[string]time.Time{}
	at := func(m map[string]time.Time, k string) time.Time { mu.Lock(); defer mu.Unlock(); return m[k] }
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if engine.ZDUDraining() {
			return
		}
		hub := x.get()
		if hub == nil || !hub.HasAuto() {
			continue
		}
		q := w.Quiet(lb, time.Now())
		mu.Lock()
		quiet = q
		mu.Unlock()
		for _, p := range lb.Paths() {
			k := hub.PathKey(p.Local, p.Remote)
			if p.Gone || q[k] < engine.DirQuiet || time.Now().Before(at(next, k)) || curTou.Load().fallShut(p) {
				continue
			}
			can, probe := hub.FastCan(p.Local, p.Remote)
			if !can {
				continue
			}
			mu.Lock()
			next[k] = time.Now().Add(engine.DirAgain + 4*time.Second)
			mu.Unlock()
			go func() {
				none := x.fastCheck(ctx, fc, lb, hub, p, k, key, probe, func() time.Duration { mu.Lock(); defer mu.Unlock(); return quiet[k] }, logf)
				if !none {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				next[k] = time.Now().Add(fastNone)
				if time.Since(said[k]) > 5*time.Minute {
					said[k] = time.Now()
					logf("lb direct: path %s: auto: nothing gets through in reverse, and direct TCP does not either: stays (hs2 lb dir split may work)", k)
				}
			}()
		}
	}
}

// fastCheck makes the test and changes the path; none: neither direction works.
func (x *directExit) fastCheck(ctx context.Context, fc fileConfig, lb *engine.LB, hub *engine.DirectHub, p engine.LBPath, k string, key []byte, probe bool, quiet func() time.Duration, logf func(string, ...any)) (none bool) {
	rev := func() error {
		_, err := engine.ProbeFall(ctx, func(ctx context.Context) (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: p.Addr, SNI: lbSNIFor(fc, p.Remote), BindIP: p.Local,
				Key: tlscarrier.ProbeKey(key), Connect: 3 * time.Second, Profile: pathFront(fc, p.Front), PeerTargetNames: lbPeerTargetNames})
		})
		return err
	}
	c := make(chan error, 2)
	d := make(chan error, 1)
	for range 2 {
		go func() { c <- rev() }()
	}
	if probe {
		go func() {
			a, b := pathCut(k)
			_, err := hub.ProbeDirectFall(ctx, a, b)
			d <- err
		}()
	} else {
		d <- nil
	}
	for range 2 {
		if <-c == nil {
			return false // it was a pause, or the links' own trouble
		}
	}
	if err := <-d; err != nil {
		return true
	}
	still := quiet()
	if still < engine.DirQuiet || ctx.Err() != nil {
		return false
	}
	if hub.FastTurn(p.Local, p.Remote, "nothing acknowledged in reverse for "+strconv.FormatFloat(still.Seconds(), 'f', 1, 64)+" s, two test transfers failed") {
		if engine.TurnFillOn() { // the rest: lb_l105_fill.go
			old := lb.PathTurned(p.Name(), engine.DirDirect)
			logf("lb direct: path %s: %d link(s) run the old way; %s", k, old, lb.FallFill(p.Name()))
			return false
		}
		logf("lb direct: path %s: %d link(s) dialed beside the dead ones", k, lb.SpareLinks(fastSpare))
	}
	return false
}

const (
	fastSpare = 4
	fastNone  = 15 * time.Second // after a test that found neither direction working
)
