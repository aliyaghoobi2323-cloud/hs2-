package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// ---- Iran: a path's rawtcp way is taken from its GRE carrier while it loses

// The carrier's process picks the way of Iran's packets itself, and an older one
// leaves rawtcp for its loss late or never. It takes a new list of ways without a
// stop, so hs2 leaves rawtcp out of the list (HS2_GRE_RAWREST, default on, 0: not)
//
//   - while rawtcp is in use and loses clearly more than another open way, and
//   - while Kharej says that the path's plain TCP is bad on its way there, when
//     another GRE way is clean and has been for rawSure: packets of TCP's form
//     share the fate of TCP. The relays tcp0 and tcp1 do not count: they run over
//     that TCP, and TCP hides their loss.
//
// It is put back after rawRest, doubled each time, or at once when nothing else
// carries Iran's packets well any more (then it stays at least that long).
var rawRestOn = os.Getenv("HS2_GRE_RAWREST") != "0"

const (
	rawRest     = 2 * time.Minute
	rawRestMax  = 32 * time.Minute
	rawForget   = 2 * time.Hour
	rawSpan     = 12 * time.Second // the loss of what is in use over this long
	rawPkts     = 300
	rawSkip     = 8 * time.Second // the counts this soon after the move are of before
	rawLoses    = 2.0             // percent of the packets in use, at the least
	rawPings    = 12.0            // ... or of the way's pings (about 24)
	rawClean    = 4.0             // another way's pings: one of 24 is chance
	rawNoOwnWay = 8.0             // the pair's own way is shut: the move costs a second of uploads
	rawSure     = time.Minute     // about 30 of its pings
)

type rawWatch struct {
	s    []rawCount // while rawtcp is in use
	used time.Time  // since
	till time.Time
	n    int

	tcp   bool      // it rests for the path's TCP
	clean time.Time // GRE way `from` is clean since
	from  string
	again time.Time // it was put back early: no rest before this
	back  time.Time // it was put back
}

type rawCount struct {
	at        time.Time
	sent, bad uint64
}

// others is the best open ways besides rawtcp: of all, and of GRE.
func (r *rawWatch) others(s *tou.Status) (best, gre *tou.WayStatus) {
	for i := range s.Ways {
		w := &s.Ways[i]
		if w.From == "rawtcp" || !w.Open {
			continue
		}
		if best == nil || w.Loss < best.Loss {
			best = w
		}
		if w.From != "tcp0" && w.From != "tcp1" && (gre == nil || w.Loss < gre.Loss) {
			gre = w
		}
	}
	return
}

// needed: while it rests, nothing else carries Iran's packets well. gre: no GRE
// way does.
func (r *rawWatch) needed(s *tou.Status) (now, gre bool) {
	best, g := r.others(s)
	gre = g == nil || g.Loss > rawNoOwnWay
	return best == nil || r.tcp && gre, gre
}

// see takes in a look at the carrier and says why rawtcp must rest ("": it need
// not). tcpBad: the path's plain TCP loses on its way to Kharej.
func (r *rawWatch) see(now time.Time, own string, s *tou.Status, tcpBad bool) (why string) {
	var raw *tou.WayStatus
	ownOpen := false
	for i := range s.Ways {
		switch w := &s.Ways[i]; w.From {
		case "rawtcp":
			raw = w
		case own:
			ownOpen = w.Open
		}
	}
	best, gre := r.others(s)
	if i := slices.IndexFunc(s.Ways, func(w tou.WayStatus) bool { return w.From == r.from }); i < 0 || !s.Ways[i].Open || s.Ways[i].Loss > rawClean {
		r.clean = time.Time{} // another one must be clean as long
	}
	if r.clean.IsZero() && gre != nil && gre.Loss <= rawClean {
		r.clean, r.from = now, gre.From
	}
	r.tcp = false
	if raw == nil || !raw.Used || len(r.s) > 0 && s.SentN < r.s[len(r.s)-1].sent {
		r.s = nil
	}
	if raw == nil || !raw.Used {
		r.used = time.Time{}
	} else if r.used.IsZero() {
		r.used = now
	}
	if raw == nil || best == nil {
		return
	}
	if tcpBad && !r.clean.IsZero() && now.Sub(r.clean) >= rawSure {
		r.tcp = true
		return "the path's TCP is bad"
	}
	if !raw.Used || now.Sub(r.used) < rawSkip {
		return
	}
	if k := len(r.s); k == 0 || s.SentN > r.s[k-1].sent {
		r.s = append(r.s, rawCount{now, s.SentN, s.SentBad})
	}
	for len(r.s) > 2 && now.Sub(r.s[1].at) >= rawSpan {
		r.s = r.s[1:]
	}
	loss, a := 0.0, r.s[0]
	if n := s.SentN - a.sent; n >= rawPkts && now.Sub(a.at) >= rawSpan/2 && s.SentBad >= a.bad {
		if p := 100 * float64(s.SentBad-a.bad) / float64(n); p >= rawLoses {
			loss = p
		}
	}
	if raw.Loss >= rawPings {
		loss = max(loss, raw.Loss)
	}
	least := rawLoses
	if !ownOpen {
		least = rawNoOwnWay
	}
	if loss >= least && best.Loss <= loss/3 {
		return "it loses more than " + best.From
	}
	return
}

// rawRestFor is how long it rests after n rests.
func rawRestFor(n int) time.Duration { return min(rawRest<<min(n, 4), rawRestMax) }

// rawRests looks at every GRE carrier; changed: its list of ways must be written.
func (m *touMgr) rawRests(now time.Time) (changed bool) {
	if !rawRestOn || !splitOn {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.allLocked() {
		s := m.stat[pairKey(p)]
		if p.Proto != "gre" || s == nil || !s.CanSplit {
			continue
		}
		tun := touTun(p)
		r := m.raw[tun]
		if r == nil {
			if m.raw == nil {
				m.raw = map[string]*rawWatch{}
			}
			r = &rawWatch{}
			m.raw[tun] = r
		}
		bad := m.tcpUpBad[pathKey(p)]
		if !r.till.IsZero() {
			if need, noGRE := r.needed(s); need {
				r.again = now.Add(rawRestFor(r.n))
				m.logf("lb via: path %s: nothing else carries Iran's packets well: rawtcp may again", pathKey(p))
			} else if now.Before(r.till) || bad && !noGRE {
				continue
			} else {
				m.logf("lb via: path %s: rawtcp may carry Iran's packets again", pathKey(p))
			}
			r.till, r.back, r.clean, r.s, changed = time.Time{}, now, time.Time{}, nil, true
			continue
		}
		if r.n > 0 && now.Sub(r.back) > rawForget {
			r.n = 0
		}
		why := r.see(now, p.I, s, bad)
		if why == "" || now.Before(r.again) {
			continue
		}
		d := rawRestFor(r.n)
		r.till, r.s, r.n, changed = now.Add(d), nil, r.n+1, true
		m.logf("lb via: path %s: rawtcp does not carry Iran's packets for %v (%s)", pathKey(p), d, why)
	}
	return
}

// rawResting: the carriers (by interface) whose list leaves rawtcp out.
func (m *touMgr) rawResting() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := map[string]bool{}
	for tun, r := range m.raw {
		o[tun] = !r.till.IsZero()
	}
	return o
}

// tcpUpBadLocked (Kharej): the paths whose plain TCP loses on Iran's side or is
// shut, for TouBlock.TCPBad. Caller holds m.mu.
func (m *touMgr) tcpUpBadLocked(now time.Time) (o map[string]bool) {
	var c tou.AutoConf
	if m.st.Auto != nil {
		c = *m.st.Auto
	}
	c, _ = c.Norm()
	for _, p := range m.st.Pairs {
		r := m.run[pairKey(p)]
		if r == nil || p.Alt || r.direct {
			continue
		}
		t, _ := r.sw.Sides(now, c)
		if t[1] >= c.LossPct || !r.sw.TCPShut(now).IsZero() {
			if o == nil {
				o = map[string]bool{}
			}
			o[pathKey(p)] = true
		}
	}
	return
}

// ---- Kharej: an unused carrier that opened lately gets packets to judge it by

// An unused carrier sends about 4 packets a second, so one open for less than two
// minutes has too few to be told from a lossy one, and a path stays on what loses
// for over a minute. For its first young time hs2 sends probes through it
// (HS2_VIA_YOUNG, default on, 0: not): about 100 packets each way in 7 s. The
// rule that decides is as strict as ever.
var youngOn = os.Getenv("HS2_VIA_YOUNG") != "0"

const (
	youngFor  = 150 * time.Second
	youngFrom = 2 * time.Second
)

func youngGap() time.Duration { return 5*time.Second + rand.N(4*time.Second) }

// youngDue: a probe through the unused carrier is wanted now.
func (r *touRun) youngDue(now time.Time, usable bool) bool {
	up := r.sw.UpFor(now)
	if !youngOn || !tou.ViaFine() || !usable || r.sw.On || r.young || up < youngFrom || up > youngFor || now.Before(r.youngAt) {
		return false
	}
	r.young, r.youngAt = true, now.Add(youngGap())
	return true
}

// feed sends one probe through carrier x; only the carrier's own count of it matters.
func (m *touMgr) feed(ctx context.Context, cfg fileConfig, x engine.TouPair, path string, paths []engine.LBPath) {
	ctx, stop := context.WithTimeout(ctx, 6*time.Second)
	defer stop()
	m.within(ctx, cfg, x, path, paths)
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.run[pairKey(x)]; r != nil {
		r.young = false
	}
}

var errNoPath = errors.New("no such path")

// within runs a probe (engine.ProbePath) inside carrier x.
func (m *touMgr) within(ctx context.Context, cfg fileConfig, x engine.TouPair, path string, paths []engine.LBPath) error {
	for _, p := range paths {
		if p.Name() != path {
			continue
		}
		_, port, _ := net.SplitHostPort(p.Addr)
		_, err := engine.ProbePath(ctx, func() (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: net.JoinHostPort(x.IIn, port), SNI: lbSNIFor(cfg, p.Remote), BindIP: x.KIn,
				Key: tlscarrier.ProbeKey(m.key), Connect: 2 * time.Second, Profile: pathFront(m.fc, p.Front), PeerTargetNames: lbPeerTargetNames})
		})
		return err
	}
	return errNoPath
}
