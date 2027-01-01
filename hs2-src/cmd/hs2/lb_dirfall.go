package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l95 HS2_L95_DIRFALL (default off, =1 on; both sides, each for itself): a path
// whose carrier is closed and whose plain TCP does not get through in the set
// direction uses the other direction until one of them works again. How it
// decides: engine/lb_dirfall.go. Here is who measures and who dials.
//
// Nothing of it runs while the path has a carrier, or for an address on tcp.
var fallOn = os.Getenv("HS2_L95_DIRFALL") == "1"

// fallFillAfter: links that hold their slots are replaced when the carrier is
// closed this long, so that one that flaps makes none.
const fallFillAfter = 4 * time.Second

type fallPath struct {
	f    engine.DirFall
	set  bool // the configured direction the numbers are of: direct
	use  bool // new links go the other way now
	said string
	none string    // why there is no other direction
	ask  time.Time // Iran is asked for split again at this time (lb_l105_fill.go)
}

// fallTold is what Kharej tells of its listener: a domain of its certificate.
func fallTold(c *certReloader, port int) string {
	if t := c.cur.Load(); t != nil && t.Leaf != nil {
		for _, n := range t.Leaf.DNSNames {
			if n = strings.ToLower(n); strings.Contains(n, ".") && !strings.Contains(n, "*") {
				return net.JoinHostPort(n, strconv.Itoa(port))
			}
		}
	}
	return ""
}

// fallSay is Kharej's TouBlock.Fall.
func fallSay() string {
	x := curDirect.Load()
	if !fallOn || x == nil {
		return ""
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.told
}

// ---- Iran --------------------------------------------------------------------------

// fallTargets adds to Iran's parked connections those of its "reverse" paths
// whose carrier is closed, and tells Kharej on all that it may measure on them.
func (m *touMgr) fallTargets(cfg fileConfig, r *directResolver, l []engine.DirectTarget) []engine.DirectTarget {
	if m == nil || !fallOn || !lbOn(cfg) {
		return l
	}
	m.mu.Lock()
	told, ask := m.st.Fall, m.st.FallSplit
	var shut []engine.TouPair
	for _, p := range m.st.Pairs {
		on, ok, _ := m.ofPathLocked(p.I, p.K)
		if s := m.stat[pairKey(on)]; (!ok || s == nil || !s.Usable) && !slices.ContainsFunc(shut, func(x engine.TouPair) bool { return pathKey(x) == pathKey(p) }) {
			shut = append(shut, p)
		}
	}
	m.mu.Unlock()
	h, ps, err := net.SplitHostPort(told)
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil || port < 1 || port > 65535 { // no listener there, or an older hs2
		return l
	}
	var front *tlscarrier.FrontProfile
	if h == directToldReality { // lb_directfront.go
		say := knownReality(cfg)
		if say == nil {
			return l
		}
		front, h = say.Front, say.Front.ServerNames[0]
	} else if _, _, err := directHostPort(cfg, h); err != nil {
		return l
	}
	for i := range l {
		l[i].Probe = true
		k, _ := netip.ParseAddrPort(l[i].Addr)
		l[i].AskSplit = ask && !l[i].Split && slices.ContainsFunc(shut, func(p engine.TouPair) bool { return p.I == l[i].Local && p.K == k.Addr().Unmap().String() })
	}
	engine.NoteDirectPort(port)
	w := edgeWishes(cfg)
	for _, p := range shut {
		if w[p.I] == "" {
			continue
		}
		at := slices.IndexFunc(cfg.LB.Iran, func(e lbIP) bool { a, err := netip.ParseAddr(e.IP); return err == nil && a.Unmap().String() == p.I })
		if at < 0 {
			continue
		}
		if d, _ := engine.NormDir(cfg.LB.Iran[at].Dir); d != engine.DirReverse {
			continue
		}
		k, err := netip.ParseAddr(p.K)
		if err != nil {
			continue
		}
		// the domain of that very address when this side has one for it
		t := engine.DirectTarget{Local: p.I, Addr: netip.AddrPortFrom(k, uint16(port)).String(), Host: h, Fall: true, Probe: true, AskSplit: ask, Front: front}
		if front != nil {
			l = append(l, t)
			continue
		}
		for _, e := range append([]lbIP{cfg.LB.Iran[at]}, cfg.LB.Iran...) {
			hs, err := directHosts(cfg, e.DirectHost)
			if err != nil {
				continue
			}
			if i := slices.IndexFunc(hs, func(x directHost) bool { return x.port == port && slices.Contains(r.get(x.host), k) }); i >= 0 {
				t.Host = hs[i].host
				break
			}
		}
		l = append(l, t)
	}
	return l
}

// ---- Kharej ------------------------------------------------------------------------

// fallTick looks at each path with a carrier wish once a second.
func (m *touMgr) fallTick(ctx context.Context, cfg fileConfig, paths []engine.LBPath, now time.Time) {
	if !fallOn {
		return
	}
	x := curDirect.Load()
	hub := x.get()
	none := ""
	switch {
	case hub == nil:
		none = "no direct listener here (hs2 lb direct-listen)"
	case fallSay() == "":
		none = "the direct listener's certificate names no domain"
	}
	type job struct {
		p        engine.LBPath
		k        string
		f        *fallPath
		set, oth bool
	}
	var jobs []job
	type turn struct {
		p   engine.LBPath
		dir bool
	}
	var turns []turn
	var fills []string
	seen := map[string]bool{}
	m.mu.Lock()
	if m.falls == nil {
		m.falls = map[string]*fallPath{}
	}
	for _, p := range paths {
		var ps []engine.TouPair
		on, up, k := false, false, p.Local
		for _, q := range m.st.Pairs {
			if q.I == p.Remote && (q.K == p.Local || p.Local == "") {
				ps, on, k = append(ps, q), on || q.On, q.K
				s := m.stat[pairKey(q)]
				up = up || s != nil && s.Usable
			}
		}
		if p.Gone || len(ps) == 0 || m.st.Want[p.Remote] == "" || m.st.Fall == "" { // tcp, or an older Iran side
			continue
		}
		fell := hub.SplitFallen(k, p.Remote)
		if hub != nil && hub.Wish(k, p.Remote) == engine.DirSplit && !fell { // uses both directions already
			continue
		}
		key := k + ">" + p.Remote
		seen[key] = true
		f := m.falls[key]
		if f == nil {
			f = &fallPath{}
			m.falls[key] = f
		}
		f.none = none
		set := hub.SetDir(k, p.Remote)
		if set != f.set { // the owner changed it, or auto did
			f.f, f.set, f.use = engine.DirFall{}, set, false
		}
		auto := m.st.Want[p.Remote] == "auto"
		if auto && on { // auto leaves it when TCP is well: nothing to remember then
			f.f = engine.DirFall{}
		}
		// auto on TCP with a carrier that works: auto takes it when TCP is bad.
		// Once in an emergency TCP works, and auto judges that.
		f.f.Closed(now, !on && !(auto && up && !f.f.On))
		if f.f.Step(now) {
			s := f.f.Text(now, set, none)
			if f.f.On {
				m.logf("lb direct: path %s: %s", key, s)
			} else {
				m.logf("lb direct: path %s: emergency over: %s; new links run as set (%s)", key, s, dirName(set))
			}
			if f.f.On && hub.Emergency(k, p.Remote, "emergency: no carrier open, "+dirName(set)+" TCP does not get through") {
				set = !set // an auto path: that is its direction now
				f.f, f.set = engine.DirFall{}, set
				f.f.Closed(now, true)
				turns = append(turns, turn{p, set})
			}
		} else if s := f.f.Text(now, set, none); !f.f.On && f.f.Set.Dead() && s != f.said {
			f.said = s
			m.logf("lb direct: path %s: %s", key, s)
		}
		m.fallSplitStep(ctx, hub, k, p.Remote, key, f, on, fell, set, now)
		// remembered for a while with a carrier open, in force only without one
		use := f.f.On && !on
		hub.SetFall(k, p.Remote, use, !set) // each time: a reload may have made a new hub
		if use != f.use {
			if f.use = use; !on {
				turns = append(turns, turn{p, set != use})
			}
		}
		if use && now.Sub(f.f.Shut()) >= fallFillAfter && !fell {
			fills = append(fills, p.Name())
		}
		if a, b := f.f.Due(now); a || b {
			jobs = append(jobs, job{p, k, f, a, b})
		}
	}
	for k := range m.falls {
		if !seen[k] {
			delete(m.falls, k)
			a, b := pathCut(k)
			hub.SetFall(a, b, false, false)
		}
	}
	m.mu.Unlock()
	for _, t := range turns {
		old := m.lb.DirTurned(t.p.Name(), t.dir)
		n := m.lb.SpareLinks(old)
		m.logf("lb direct: path %s: %d link(s) run the old way, %d dialed beside them (%s)", t.p.Name(), old, n, m.lb.PoolText())
	}
	for _, n := range fills {
		if s := m.lb.FallFill(n); s != "" {
			m.logf("lb direct: path %s: %s", n, s)
		}
	}
	for _, j := range jobs {
		for _, oth := range []bool{false, true} {
			if oth && j.oth || !oth && j.set {
				go m.fallProbe(ctx, cfg, hub, j.p, j.k, j.f, oth)
			}
		}
	}
}

// fallRev dials a path in reverse, and gives up as soon as the path goes the
// other way: on a dead one the handshake hangs for long, and the pool counts
// the dial as a link to come. gave up: nil, nil.
func (x *directExit) fallRev(hub *engine.DirectHub, p engine.LBPath, dial func() (*tlscarrier.Carrier, error)) (*tlscarrier.Carrier, error) {
	if !curTou.Load().fallShut(p) {
		return dial()
	}
	type res struct {
		c   *tlscarrier.Carrier
		err error
	}
	done := make(chan res, 1)
	go func() { c, err := dial(); done <- res{c, err} }()
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case r := <-done:
			return r.c, r.err
		case <-t.C:
			if direct, on := hub.Falling(p.Local, p.Remote); on && direct || hub.Split(p.Local, p.Remote) {
				go func() {
					if r := <-done; r.c != nil {
						r.c.Close()
					}
				}()
				return nil, nil
			}
		}
	}
}

// fallShut: the path has a carrier wish and no carrier now.
func (m *touMgr) fallShut(p engine.LBPath) bool {
	if m == nil || !fallOn {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, f := range m.falls {
		if a, b := pathCut(k); b == p.Remote && (a == p.Local || p.Local == "") {
			return !f.f.Shut().IsZero()
		}
	}
	return false
}

func dirName(direct bool) string {
	if direct {
		return engine.DirDirect
	}
	return engine.DirReverse
}

func (m *touMgr) fallProbe(ctx context.Context, cfg fileConfig, hub *engine.DirectHub, p engine.LBPath, k string, f *fallPath, oth bool) {
	start := time.Now()
	m.mu.Lock()
	set := f.set
	m.mu.Unlock()
	var res engine.PathProbe
	var err error
	why := ""
	if set != oth { // direct
		if hub == nil {
			err = engine.ErrNoDirect
		} else {
			res, err = hub.ProbeDirectFall(ctx, k, p.Remote)
		}
		if errors.Is(err, engine.ErrNoDirect) {
			why = err.Error()
		}
	} else {
		res, err = engine.ProbeFall(ctx, func(ctx context.Context) (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: p.Addr, SNI: lbSNIFor(cfg, p.Remote), BindIP: p.Local,
				Key: tlscarrier.ProbeKey(m.key), Connect: 2 * time.Second, Profile: pathFront(m.fc, p.Front), PeerTargetNames: lbPeerTargetNames})
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if f.set == set {
		f.f.Result(time.Now(), start, oth, res, err, why)
	}
}

// fallTexts: "iranIP>exitIP" -> what goes on, of the paths without a carrier.
func (m *touMgr) fallTexts() map[string]string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fallTextsLocked()
}

func (m *touMgr) fallTextsLocked() map[string]string {
	out := map[string]string{}
	now := time.Now()
	for k, f := range m.falls {
		if s := f.f.Text(now, f.set, f.none); s != "" && len(out) < 32 {
			a, b := pathCut(k)
			out[b+">"+a] = s
		}
	}
	return out
}

// joinText: an auto path has its own numbers to show as well.
func joinText(a, b string) string {
	if b == "" {
		return a
	}
	return a + " · " + b
}

var fallWords = []string{"new links are split ones until the carrier or ", "لینک‌های تازه دونیمه می‌روند تا حامل یا ", "hs2 lb direct-listen", "hs2 lb direct-listen", "emergency over", "پایان حالت اضطراری", "emergency", "اضطراری", "no carrier open", "هیچ حاملی باز نیست",
	"new links go over ", "لینک‌های تازه از راه ", " TCP until the carrier or ", " TCP می‌روند تا حامل یا ", " TCP works (loss ", " TCP کار می‌کند (افت ", " TCP works", " TCP کار کند",
	" TCP is not measured yet", " TCP هنوز سنجیده نشده", " TCP passes only downloads", " TCP فقط دانلود را رد می‌کند", "not used", "به کار نمی‌رود",
	"no other direction to use", "جهت دیگری در دسترس نیست", "no direct listener here", "اینجا شنوندهٔ دایرکت نیست", "the direct listener's certificate names no domain", "گواهی شنوندهٔ دایرکت هیچ دامنه‌ای ندارد",
	"no connection from the Iran side", "هیچ اتصالی از سوی ایران نمی‌رسد"}
