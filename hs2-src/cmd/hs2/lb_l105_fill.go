package main

import (
	"context"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// fillLoop (Kharej): a path set to split gets its split links at once beside
// its busy ones, and one whose auto direction changed is filled while dead
// links hold the pool's places. What it does: engine/lb_l105_way.go.
func (x *directExit) fillLoop(ctx context.Context, lb *engine.LB, logf func(string, ...any)) {
	if !engine.TurnFillOn() {
		return
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	next := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if engine.ZDUDraining() {
			return
		}
		var hub fillHub
		if h := x.get(); h != nil {
			hub = h
		}
		for _, p := range lb.Paths() {
			if !p.Gone {
				x.fillStep(lb, hub, p, next, time.Now(), logf)
			}
		}
	}
}

// fillLB and fillHub are what fillStep needs of *engine.LB and *engine.DirectHub.
type fillLB interface {
	Turning(name string) string
	TurnOver(name string, afresh bool)
	OtherWay(name, way string) (n int, udp bool)
	PathTurned(name, way string) (old int)
	FallFill(name string) string
}

type fillHub interface {
	Wish(local, remote string) string
	Split(local, remote string) bool
	Current(local, remote string) (direct, known bool)
}

// fillStep: hub is nil without a listener.
func (x *directExit) fillStep(lb fillLB, hub fillHub, p engine.LBPath, next map[string]time.Time, now time.Time, logf func(string, ...any)) {
	name := p.Name()
	cur := lb.Turning(name)
	if hub == nil {
		if cur == engine.DirSplit {
			lb.TurnOver(name, true)
		}
		return
	}
	way := ""
	switch wish := hub.Wish(p.Local, p.Remote); {
	case hub.Split(p.Local, p.Remote):
		way = engine.DirSplit
	case wish == engine.DirAuto:
		direct, _ := hub.Current(p.Local, p.Remote)
		way = dirName(direct)
	}
	old, udp := lb.OtherWay(name, way)
	switch {
	case udp: // SetCarrier ends what was
		return
	case cur == engine.DirSplit && way != cur, cur != "" && way != "" && way != cur: // set otherwise meanwhile
		lb.TurnOver(name, true)
		return
	case way == engine.DirSplit && cur == "" && old > 0:
		lb.PathTurned(name, way)
		logf("lb split: path %s: %d link(s) are not split: split ones are dialed beside them", name, old)
	case way == "" || cur == "": // an emergency's own (lb_dirfall.go), or nothing to do
		return
	case old == 0:
		lb.TurnOver(name, false)
		logf("lb direct: path %s: all its links run as they should (%s)", name, way)
		return
	}
	if now.Before(next[name]) {
		return
	}
	next[name] = now.Add(time.Second)
	if s := lb.FallFill(name); s != "" {
		logf("lb direct: path %s (%s): %s", name, way, s)
	}
}

// splitHub is the part of *engine.DirectHub the emergency split needs.
type splitHub interface {
	CanSplit(local, remote string) (can bool, pairs int)
	AskSplit(ctx context.Context, local, remote string) error
	EndSplit(local, remote string)
}

// fallSplitStep is DirFall.StepSplit for one path. m.mu is held.
func (m *touMgr) fallSplitStep(ctx context.Context, hub splitHub, k, remote, key string, f *fallPath, on, fell, set bool, now time.Time) {
	can, pairs := hub.CanSplit(k, remote)
	switch {
	case on:
		if f.f.Split || fell {
			f.f.Split = false
			hub.EndSplit(k, remote)
			m.logf("lb direct: path %s: emergency over: the carrier is open; no split links any more", key)
		}
		return
	case fell:
		f.f.AdoptSplit(now, pairs)
	}
	if f.f.StepSplit(now, can, pairs) {
		s := f.f.Text(now, set, f.none)
		if f.f.Split {
			f.said = s
			m.logf("lb direct: path %s: %s", key, s)
		} else {
			hub.EndSplit(k, remote)
			m.logf("lb direct: path %s: emergency over: %s; new links run as set (%s)", key, s, dirName(set))
		}
	}
	if f.f.Split && !fell && !now.Before(f.ask) {
		f.ask = now.Add(3 * time.Second)
		go func() {
			if err := hub.AskSplit(ctx, k, remote); err != nil && ctx.Err() == nil {
				m.logf("lb direct: path %s: could not ask the Iran side for split: %v", key, err)
			}
		}()
	}
}
