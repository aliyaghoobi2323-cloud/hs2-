package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/touaddr"
)

// What carries each load-balancing path of a reverse tunnel: its own TCP, or
// the same TCP inside an encrypted UDP carrier (package tou).
//
// Iran's own list says it, per address, independent of "dir":
//
//	{"ip": "A", "weight": 50, "via": "udp"}      // tcp (default) | udp | auto | gre
//
// gre: the same carrier in IP protocol 47 instead of UDP, for a route that
// drops both TCP and UDP; Kharej allows it with "gre": true in udp_listen. It
// has its own file (tou/NAME.gre.json) and service (hs2-tougre@NAME), so a
// running UDP carrier, also one of an older hs2, sees nothing of it. IPv6 has
// yet another pair (tou/NAME.gre6.json, hs2-tougre6@NAME): a GRE carrier of an
// hs2 that knew IPv4 only refuses a whole file with an IPv6 path in it, and no
// upgrade should need to restart it under its users.
//
// auto: TCP while it is well, else a carrier. When Kharej allows GRE (and, for
// an IPv6 address, Iran said it knows that: TouBlock.GRE6) the path has both a UDP and a GRE carrier (TouPair.Alt), the
// better one is used (tou.Tick3) and the other kept warm. Everywhere else auto
// knows TCP and UDP only, as before.
//
// Kharej opens the UDP port the carriers use, on each path's own address, or
// with "fixed" on one for all (lb_swap.go):
//
//	"udp_listen": {"port": 2083, "ip": "K2", "fixed": true}
//
// Iran tells its wishes in the lb advert; Kharej, which dials every link,
// makes a carrier for each path of such an address (inner addresses included),
// tells Iran about it, and decides which carrier new links take: tou.Switch.
// Links that run stay where they are until their users end. Both sides write
// tou/NAME.json next to the tunnel's config for `hs2 tou run -watch`, a
// service of its own, and remember the pairs in tou/NAME.state.json, so a
// restart or a dead TCP path does not lose them. A peer without this code, no
// UDP port or no service: TCP, as before.
//
// Inside a carrier Kharej always dials, whatever "dir" says: no one outside
// sees who opened an inner connection.

type lbUDPListen struct {
	Port  int    `json:"port"`
	Ports []int  `json:"ports,omitempty"` // more ports beside it (lb_ports.go)
	IP    string `json:"ip,omitempty"`    // IPv4 for the carriers; default: the path's own address
	IP6   string `json:"ip6,omitempty"`   // the same for IPv6 paths
	MTU   int    `json:"mtu,omitempty"`   // largest outer packet, default 1500
	GRE   bool   `json:"gre,omitempty"`   // carriers over GRE too, on the same addresses
	// Fixed: IP, IP6 are for all paths (lb_swap.go); without it they only serve an older Iran side
	Fixed bool `json:"fixed,omitempty"`
}

// touOn: HS2_TOU_LB=0 leaves every path on TCP whatever the config says.
func touOn() bool { return os.Getenv("HS2_TOU_LB") != "0" }

// viaAuto3: HS2_VIA_AUTO3=0: auto never uses GRE, as before (either side).
var viaAuto3 = os.Getenv("HS2_VIA_AUTO3") != "0" && viaScore

// viaGRE6: HS2_VIA_GRE6=0: auto uses GRE on IPv4 addresses only (either side).
var viaGRE6 = os.Getenv("HS2_VIA_GRE6") != "0"

// touDeadLink: HS2_TOU_DEADLINK=0 leaves the links of a dead carrier to the
// pool's ordinary silence rules.
var touDeadLink = os.Getenv("HS2_TOU_DEADLINK") != "0"

// touFastPoll: with HS2_TOU_FASTDOWN on (tou.FastDown) the carriers' status is
// read this often, and a change of health is acted on at once.
const touFastPoll = 200 * time.Millisecond

// touWarmRest: after a failed TCP dial for a warm link on a path in UDP.
const touWarmRest = time.Minute

// the outer packet sizes `udp-listen --mtu` takes
const touMTUMin, touMTUMax = 1000, 1500

func normVia(s string) (string, error) {
	switch s {
	case "", "tcp":
		return "tcp", nil
	case "udp", "auto", "gre":
		return s, nil
	}
	return "", fmt.Errorf(`"via" %q: must be "tcp", "udp", "auto" or "gre"`, s)
}

func validateLBVia(fc fileConfig) error {
	for name, list := range map[string][]lbIP{"iran": fc.LB.Iran, "kharej": fc.LB.Kharej} {
		for _, e := range list {
			v, err := normVia(e.Via)
			if err != nil {
				return fmt.Errorf(`"lb.%s": %s: %v`, name, e.IP, err)
			}
			if v == "tcp" {
				continue
			}
			if name != "iran" || fc.Mode != "dial" {
				return fmt.Errorf(`"lb.%s": %s: "via" is set on the Iran server, for its own addresses`, name, e.IP)
			}
			if !fc.Reverse {
				return fmt.Errorf(`"lb.iran": %s: "via" needs a reverse tunnel`, e.IP)
			}
		}
	}
	if a := fc.LB.UDPAuto; a != nil {
		if _, err := a.Norm(); err != nil {
			return fmt.Errorf(`"lb.udp_auto": %v`, err)
		}
	}
	if u := fc.LB.UDPListen; u != nil {
		if fc.Mode != "listen" || !fc.Reverse {
			return errors.New(`"lb.udp_listen" is the Kharej server's UDP port of a reverse tunnel`)
		}
		if u.Port < 1 || u.Port > 65535 {
			return fmt.Errorf(`"lb.udp_listen": port %d is not 1..65535`, u.Port)
		}
		if err := u.checkPorts(); err != nil {
			return err
		}
		if u.MTU != 0 && (u.MTU < touMTUMin || u.MTU > touMTUMax) {
			return errors.New(`"lb.udp_listen": mtu must be 1000 to 1500`)
		}
		for _, x := range []struct {
			s  string
			v4 bool
		}{{u.IP, true}, {u.IP6, false}} {
			if a, err := netip.ParseAddr(x.s); x.s != "" && (err != nil || a.Is4() != x.v4 || a.IsUnspecified()) {
				return fmt.Errorf(`"lb.udp_listen": %q is not a usable address`, x.s)
			}
		}
	}
	return nil
}

// sideLB is the lb section got from the other server's code, with this side's
// own settings (mine, nil: none yet) in place of the sender's: carrier and
// direction of Iran's addresses, Kharej's extra listeners.
func sideLB(mine, got *lbConfig, iran bool) *lbConfig {
	lb := *got
	lb.UDPListen, lb.Direct, lb.UDPAuto = nil, nil, nil
	lb.Iran = slices.Clone(got.Iran)
	for i := range lb.Iran {
		e := &lb.Iran[i]
		e.Via, e.Dir, e.DirectHost = "", "", ""
		if mine == nil || !iran {
			continue
		}
		for _, o := range mine.Iran {
			if lbEntryKey(o.IP) == lbEntryKey(e.IP) {
				e.Via, e.Dir, e.DirectHost = o.Via, o.Dir, o.DirectHost
			}
		}
	}
	if mine != nil && iran {
		lb.UDPAuto = mine.UDPAuto
	} else if mine != nil {
		lb.UDPListen, lb.Direct = mine.UDPListen, mine.Direct
	}
	return &lb
}

// ---- files --------------------------------------------------------------------

// touFiles: the carrier's config and what hs2 remembers, of a tunnel config.
func touFiles(cfg string) (conf, state string) {
	b := strings.TrimSuffix(filepath.Base(cfg), ".json")
	d := filepath.Join(filepath.Dir(cfg), "tou")
	return filepath.Join(d, b+".json"), filepath.Join(d, b+".state.json")
}

// touGREConf, touGRE6Conf: the GRE carriers' configs beside the UDP ones'.
func touGREConf(conf string) string  { return strings.TrimSuffix(conf, ".json") + ".gre.json" }
func touGRE6Conf(conf string) string { return strings.TrimSuffix(conf, ".json") + ".gre6.json" }

func isV6(ip string) bool { return strings.Contains(ip, ":") }

type touState struct {
	touSwapState

	Want  map[string]string `json:"want,omitempty"` // Kharej: Iran's wishes
	Auto  *tou.AutoConf     `json:"auto,omitempty"`
	Pairs []engine.TouPair  `json:"pairs,omitempty"`
	Auto3 bool              `json:"auto3,omitempty"` // Kharej: Iran can have two carriers on a path
	GRE6  bool              `json:"gre6,omitempty"`  // Kharej: on an IPv6 path too
	Split bool              `json:"split,omitempty"` // the other side knows lb_split.go
	UpTo  []string          `json:"up_to,omitempty"` // Kharej's addresses for it
	Fall  string            `json:"fall,omitempty"`  // the other side's TouBlock.Fall
	// FallSplit: Iran: Kharej's TouBlock.FallSplit
	FallSplit bool  `json:"fall_split,omitempty"`
	Ports     []int `json:"ports,omitempty"` // Kharej's UDP ports, when both sides know several
}

// auto3: Iran can have a GRE carrier beside the UDP one on its address ip.
func (s *touState) auto3(ip string) bool { return s.Auto3 && (!isV6(ip) || s.GRE6 && viaGRE6) }

func loadTouState(file string) (s touState) {
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &s) != nil {
		s = touState{}
	}
	return s
}

// writeIfChanged writes v unless the file already says it.
func writeIfChanged(file string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if old, err := os.ReadFile(file); err == nil && string(old) == string(b) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(file, b)
}

func unixOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func unixTime(s int64) time.Time {
	if s == 0 {
		return time.Time{}
	}
	return time.Unix(s, 0)
}

func pathKey(p engine.TouPair) string { return p.K + ">" + p.I }

const altKey = "#gre"

// pairKey names a carrier, also towards the other side (TouBlock.Loss, Sent).
func pairKey(p engine.TouPair) string {
	if p.Spare != "" {
		return spareKeyOf(p)
	}
	if p.Alt {
		return pathKey(p) + altKey
	}
	return pathKey(p)
}

// ofPath: the path's carrier in use (ok) and its pairs, one or two.
func (m *touMgr) ofPathLocked(i, k string) (on engine.TouPair, ok bool, ps []engine.TouPair) {
	for _, p := range m.st.Pairs {
		if p.I == i && p.K == k {
			if ps = append(ps, p); p.On && !ok {
				on, ok = p, true
			}
		}
	}
	return
}

// touTun is the pair's interface and status name: both follow its inner
// addresses, so a changed pair is a new carrier.
func touTun(p engine.TouPair) string {
	h := fnv.New32a()
	h.Write([]byte(p.KIn + ">" + p.IIn))
	return fmt.Sprintf("tou%08x", h.Sum32())
}

// checkTouPair: what the other side sent must be usable and harmless.
func checkTouPair(p engine.TouPair) error {
	in := func(s string) (netip.Addr, bool) {
		a, err := netip.ParseAddr(s)
		return a, err == nil && tou.AutoInner.Contains(a)
	}
	k, ok1 := in(p.KIn)
	i, ok2 := in(p.IIn)
	if !ok1 || !ok2 || k == i {
		return errors.New("inner addresses")
	}
	oi, err1 := netip.ParseAddr(p.I)
	ok, err2 := netip.ParseAddr(p.K)
	u, err3 := netip.ParseAddrPort(p.UDP)
	if err1 != nil || err2 != nil || err3 != nil || u.Port() == 0 || ok.Is4() != oi.Is4() || u.Addr().Is4() != oi.Is4() || u.Addr().IsUnspecified() {
		return errors.New("outer addresses")
	}
	if p.Proto != "" && p.Proto != "gre" || p.Alt && p.Proto != "gre" {
		return errors.New("carrier")
	}
	if p.MTU != 0 && (p.MTU < touMTUMin || p.MTU > touMTUMax) { // it would void the whole carrier file
		return errors.New("mtu")
	}
	return nil
}

func (m *touMgr) carrierConf(pairs []engine.TouPair, port int) tou.Config {
	cfg, _ := filepath.Abs(configPath)
	c := tou.Config{HS2Config: cfg, StatusDir: touStatusDir}
	for _, p := range pairs {
		x := tou.PathConfig{Name: touTun(p), Tun: touTun(p), Initiate: m.edge, Ports: []uint16{uint16(port)}, Serve: m.edge, OuterMTU: p.MTU, Proto: p.Proto}
		if m.edge {
			x.Local, x.Remote, x.InnerLocal, x.InnerPeer = net.JoinHostPort(p.I, "0"), p.UDP, p.IIn, p.KIn
		} else {
			x.Local, x.Remote, x.InnerLocal, x.InnerPeer = p.UDP, net.JoinHostPort(p.I, "0"), p.KIn, p.IIn
		}
		c.Paths = append(c.Paths, x)
	}
	return c
}

// ---- the manager ----------------------------------------------------------------

type touMgr struct {
	spares   atomic.Int32 // lb_swap.go: how many
	fullSaid string
	gone     atomic.Pointer[[]string] // TouBlock.Gone, sorted

	edge         bool
	fc           fileConfig
	key          []byte
	lb           *engine.LB // Kharej
	adv          *engine.LBAdvert
	logf         func(string, ...any)
	conf, state  string
	started      time.Time
	mu           sync.Mutex // never held while taking lbRuntime.mu (it calls us)
	saveMu       sync.Mutex // save, taken before mu
	st           touState
	peerListen   bool
	peerKnown    bool // the other side answered an exchange
	peerLoss     map[string]float64
	peerSent     map[string][2]uint64 // pairKey -> packets Iran's carrier sent, lost
	up           map[string][4]uint64 // Iran's plain links' last counts (TouBlock.Up)
	upID         int64
	dirs         map[string]string // Iran: what Kharej says of its dir=auto paths
	dirAsked     int               // Iran: lb_menuopen.go
	dirAskAt     time.Time
	directAskAt  time.Time          // askDirect (lb_directfront.go)
	run          map[string]*touRun // by pairKey
	count        map[any]engine.LinkCount
	born         map[any]time.Time // of count: first seen
	lastErr      string
	note         string
	lnErr        map[string]string
	stat         map[string]*tou.Status // latest carrier status by pairKey
	savedPairs   string
	turned, dead int
	restAt       time.Time // the next look of restService (tick only)
	rested       bool
	// lb_split.go
	canSplit [2]atomic.Bool // the running GRE process knows up_via: IPv4, IPv6
	peerVia  map[string]string
	relays   [2]upRelay
	// lb_stage113.go
	raw      map[string]*rawWatch // Iran, by interface
	peerRaw  map[string]float64   // Kharej: TouBlock.Raw
	tcpUpBad map[string]bool      // Iran: what Kharej says, by pathKey

	falls map[string]*fallPath // Kharej, by pathKey (lb_dirfall.go)
	// lb_ports.go
	peerPorts bool                        // Kharej: Iran can use several
	canPorts  atomic.Bool                 // the running UDP process knows alt_ports
	portUse   map[string][]tou.PortStatus // Kharej: what Iran found
}

type touRun struct {
	okSince time.Time // a spare carrier: works since (lb_swap.go)

	sw       tou.Switch
	sent     [2][2]uint64 // carrier packets sent, lost at the last look: Kharej, Iran
	direct   bool         // the direction sw's TCP numbers are of
	links    int          // over UDP
	users    int          // ... and the user streams on them
	idle     time.Time    // no UDP link and not wanted since
	probing  bool
	probeAt  time.Time
	probeErr string
	path     string            // the balancer's name of the path
	warming  int               // TCP dials for warm links in flight
	warmRest time.Time         // none before this
	warm     map[any]time.Time // lb_warm100.go: those dialed, and when
	warmBad  int
	proving  bool // a probe inside the carrier runs (Switch.ProofDue)
	talk     tou.Talk
	asked    time.Time // the silence talk found was asked about
	young    bool      // a probe of lb_stage113.go runs in the carrier
	youngAt  time.Time // none before this
}

// warmDial: this dial of a path on UDP is for one of its few links kept on
// plain TCP (engine/lb_touwarm.go). done ends it; false: use the carrier.
func (m *touMgr) warmDial(x engine.TouPair, p engine.LBPath) (done func(err error), ok bool) {
	udp, plain := m.lb.PathLinks(p.Name())
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run[pathKey(x)]
	if r == nil || udp < engine.TurnFillMin() || plain+r.warming >= engine.TouWarm(udp+plain+r.warming+1) || time.Now().Before(r.warmRest) {
		return nil, false
	}
	r.warming++
	return func(err error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		r.warming--
		if err != nil {
			r.warmRest = time.Now().Add(touWarmRest)
		}
	}, true
}

var (
	curTou        atomic.Pointer[touMgr]
	touInner      atomic.Pointer[[]string] // Iran: the inner addresses to listen on
	touTick       = time.Second
	touProbeT     = 15 * time.Second
	touQuietProbe = 4500 * time.Millisecond
)

// startTou starts the carrier manager of a reverse tunnel with lb on. lb is
// the Kharej side's balancer, nil on Iran.
func startTou(ctx context.Context, fc fileConfig, key []byte, lb *engine.LB, adv *engine.LBAdvert, logf func(string, ...any)) *touMgr {
	if !touOn() || configPath == "" || adv == nil {
		return nil
	}
	m := &touMgr{edge: lb == nil, fc: fc, key: key, lb: lb, adv: adv, logf: logf, started: time.Now(),
		run: map[string]*touRun{}, count: map[any]engine.LinkCount{}, lnErr: map[string]string{}, stat: map[string]*tou.Status{}}
	m.conf, m.state = touFiles(configPath)
	m.st = loadTouState(m.state)
	m.st.Pairs = slices.DeleteFunc(m.st.Pairs, func(p engine.TouPair) bool { return checkTouPair(p) != nil })
	m.st.Spare = slices.DeleteFunc(m.st.Spare, func(p engine.TouPair) bool { return p.Spare == "" || checkTouPair(p) != nil })
	m.publishLocked()
	for _, p := range m.st.Pairs { // the last decision, until the carrier says otherwise
		r := &touRun{sw: tou.Switch{Score: viaScore, Twice: viaTwice, GRE: p.Proto == "gre", On: p.On, Why: p.Why, Since: time.Unix(p.At, 0)}}
		r.sw.Restore(time.Now(), unixTime(p.Shut), p.Flaps)
		m.run[pairKey(p)] = r
	}
	engine.LBSpare = m.spareLink
	if m.edge {
		engine.LBPathGone = m.pathGone
	}
	m.readAll(time.Now()) // does the running carrier know lb_split.go?
	engine.LBViaOf = m.viaOf
	if m.edge {
		engine.LBUDPWant = m.edgeWant
		engine.LBCarrierLeft = m.edgeLeft
		engine.LBCarrierSaid = m.edgeSaid
		if touDeadLink {
			engine.LBUDPDead = m.edgeDead
			engine.LBCarrierDead = m.edgeDeadIn
		}
		adv.SetTou(m.edgeBlock, m.edgeGot)
	} else {
		adv.SetTou(m.exitBlockAll, m.exitGot)
	}
	curTou.Store(m)
	go func() {
		t := time.NewTicker(touTick)
		defer t.Stop()
		var fast <-chan time.Time
		if tou.FastDown > 0 {
			f := time.NewTicker(touFastPoll)
			defer f.Stop()
			fast = f.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !engine.ZDUDraining() {
					m.tick(ctx, time.Now())
				} else if !m.drainTick(time.Now()) {
					return
				}
			case <-fast:
				if engine.ZDUDraining() {
					m.drainTick(time.Now())
				} else if m.healthMoved(time.Now()) {
					m.tick(ctx, time.Now())
				}
			}
		}
	}()
	return m
}

// drainTick: a draining old process decides and writes nothing, the new one
// does. Iran's still has users on links in the carriers, and the link code asks
// whether those are alive (edgeDead). false: nothing to do at all.
func (m *touMgr) drainTick(now time.Time) bool {
	m.relaysEnd()
	if m.edge {
		m.readAll(now)
	}
	return m.edge
}

// publishLocked puts the pairs where the link code reads them.
func (m *touMgr) publishLocked() {
	var ls []string
	m.spares.Store(int32(len(m.st.Spare)))
	for _, p := range m.allLocked() {
		k, i := netip.MustParseAddr(p.KIn), netip.MustParseAddr(p.IIn)
		touaddr.Set(k, netip.MustParseAddr(p.K))
		touaddr.Set(i, netip.MustParseAddr(p.I))
		touaddr.SetGRE(k, p.Proto == "gre")
		touaddr.SetGRE(i, p.Proto == "gre")
		if m.edge {
			ls = append(ls, p.IIn)
		}
	}
	touInner.Store(&ls)
}

// save writes both files when they change. The disk is only touched without
// m.mu: the link code asks this manager under the LinkManager's lock (viaOf,
// edgeWant), and a slow disk would hold every new connection. saveMu keeps the
// calls in order, so an older state never overwrites a newer one.
func (m *touMgr) save(cfg fileConfig) {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	sort.Slice(m.st.Pairs, func(i, j int) bool { return pairKey(m.st.Pairs[i]) < pairKey(m.st.Pairs[j]) })
	st := touState{Want: maps.Clone(m.st.Want), Auto: m.st.Auto, Auto3: m.st.Auto3, GRE6: m.st.GRE6, Pairs: slices.Clone(m.st.Pairs), Split: m.st.Split, UpTo: m.st.UpTo, Fall: m.st.Fall, FallSplit: m.st.FallSplit, Ports: slices.Clone(m.st.Ports)}
	if st.Auto != nil {
		a := *st.Auto
		st.Auto = &a
	}
	st.touSwapState = touSwapState{Spare: slices.Clone(m.st.Spare), PeerPairs: m.st.PeerPairs}
	m.mu.Unlock()
	err := m.saveFiles(st, cfg)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	said := msg == m.lastErr
	m.lastErr = msg
	m.mu.Unlock()
	if err != nil && !said {
		m.logf("lb via: %v (the paths stay on TCP)", err)
	}
}

// touSaveHook: tests hold the disk.
var touSaveHook func()

// saveFiles (saveMu held, m.mu not).
func (m *touMgr) saveFiles(st touState, cfg fileConfig) error {
	if touSaveHook != nil {
		touSaveHook()
	}
	if len(st.Pairs) == 0 && len(st.Want) == 0 {
		if _, err := os.Stat(m.state); err != nil {
			return nil // never used: no file
		}
	}
	err := writeIfChanged(m.state, st)
	var way func(*tou.PathConfig)
	if st.Split && splitOn {
		way = m.splitWays(st, cfg)
	}
	put := func(file string, mine func(engine.TouPair) bool) {
		c := m.carrierConf(slices.DeleteFunc(allPairs(st), func(p engine.TouPair) bool { return !mine(p) }), lbTunnelPort(cfg))
		for i := range c.Paths {
			if p := &c.Paths[i]; way != nil && p.Proto == "gre" {
				way(p)
			} else if p.Proto == "" && m.canPorts.Load() {
				altPorts(p, st.Ports, m.edge)
			}
		}
		if len(c.Paths) == 0 {
			if e := os.Remove(file); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = e
			}
		} else if err == nil {
			err = writeIfChanged(file, c)
		}
	}
	put(m.conf, func(p engine.TouPair) bool { return p.Proto != "gre" })
	put(touGREConf(m.conf), func(p engine.TouPair) bool { return p.Proto == "gre" && !isV6(p.I) })
	put(touGRE6Conf(m.conf), func(p engine.TouPair) bool { return p.Proto == "gre" && isV6(p.I) })
	return err
}

// readCarrier is a pair's status, nil when the carrier's process is not there.
func readCarrier(p engine.TouPair, now time.Time) *tou.Status {
	name := touTun(p)
	b, err := os.ReadFile(filepath.Join(touStatusDir, name+".json"))
	var s tou.Status
	if err != nil || json.Unmarshal(b, &s) != nil || s.State == "stopped" {
		return nil
	}
	age := touSeen.age(name, s.UpdatedMs, now)
	if age > touFresh {
		return nil
	}
	s.UpdatedMs = now.Add(-age).UnixMilli() // on the clock of who asks (Silent)
	return &s
}

const touFresh = 3500 * time.Millisecond

// touSeen tells the age of the carriers' status files by how long they have
// not changed: the wall clock may be set in between. Only a file never read
// before is judged by its own time.
var touSeen = touAges{m: map[string]touAge{}}

type touAges struct {
	mu sync.Mutex
	m  map[string]touAge
}

type touAge struct {
	updated    int64
	born, look time.Time
}

func (t *touAges) age(name string, updated int64, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	wall := time.Duration(now.UnixMilli()-updated) * time.Millisecond
	a, ok := t.m[name]
	switch {
	case !ok:
		if wall < -time.Second {
			wall = time.Hour // of no known time: wait for the next one
		}
		a = touAge{updated: updated, born: now.Add(-max(0, wall))}
	case a.updated != updated: // written since the last look
		a = touAge{updated: updated, born: now.Add(-min(max(0, wall), max(0, now.Sub(a.look))))}
	}
	if now.After(a.look) {
		a.look = now
	}
	t.m[name] = a
	return now.Sub(a.born)
}

// touStatusDir is where the carriers' status files are (HS2_TOU_RUN: both
// sides on one host in a lab).
var touStatusDir = func() string {
	if d := os.Getenv("HS2_TOU_RUN"); d != "" {
		return d
	}
	return "/run/hs2-tou"
}()

func (m *touMgr) tick(ctx context.Context, now time.Time) {
	cfg := lbCur(m.fc)
	if !lbOn(cfg) {
		return
	}
	if m.edge {
		m.edgeTick(cfg, now)
	} else {
		m.exitTick(ctx, cfg, now)
	}
	m.restService(cfg, now)
}

// restService stops the carrier's service once its last path is gone and the
// config wants none: touRelease left it running for links whose users had not
// ended. A service still enabled belongs to a change not confirmed yet.
func (m *touMgr) restService(cfg fileConfig, now time.Time) {
	m.mu.Lock()
	used := len(m.st.Pairs) > 0 || len(m.st.Want) > 0
	m.mu.Unlock()
	if used || len(edgeWishes(cfg)) > 0 || cfg.LB.UDPListen != nil {
		m.restAt, m.rested = time.Time{}, false
		return
	}
	if m.rested || filepath.Dir(configPath) != "/etc/hs2" {
		return
	}
	if m.restAt.IsZero() {
		m.restAt = now.Add(10 * time.Second)
		if _, err := os.Stat(m.state); err != nil {
			m.rested = true // never used
		}
		return
	}
	if now.Before(m.restAt) {
		return
	}
	m.restAt = now.Add(time.Minute)
	go func() {
		for _, k := range touKinds {
			unit := k.unit(configPath)
			if exec.Command("systemctl", "is-active", "-q", unit).Run() != nil || exec.Command("systemctl", "is-enabled", "-q", unit).Run() == nil {
				continue
			}
			if err := exec.Command("systemctl", "stop", "--no-block", unit).Run(); err == nil {
				m.logf("lb via: no path uses the %s carrier any more: %s stopped", k.word, unit)
			}
		}
	}()
}

func (m *touMgr) readAll(now time.Time) {
	m.mu.Lock()
	ps := m.allLocked()
	m.mu.Unlock()
	st := map[string]*tou.Status{}
	for _, p := range ps {
		st[pairKey(p)] = readCarrier(p, now)
	}
	m.mu.Lock()
	m.stat = st
	for _, p := range ps {
		if s := st[pairKey(p)]; s != nil && p.Proto == "gre" {
			m.canSplit[b2i(isV6(p.I))].Store(s.CanSplit)
		} else if s != nil {
			m.canPorts.Store(s.CanPorts)
		}
	}
	m.mu.Unlock()
}

// healthMoved: a carrier's health is not what the last tick saw.
func (m *touMgr) healthMoved(now time.Time) bool {
	m.mu.Lock()
	ps := m.allLocked()
	old := m.stat
	m.mu.Unlock()
	up := func(s *tou.Status) bool { return s != nil && s.State == "up" }
	for _, p := range ps {
		if o, read := old[pairKey(p)]; read && up(o) != up(readCarrier(p, now)) {
			return true
		}
	}
	return false
}

// ---- Iran ----------------------------------------------------------------------

// edgeWishes: this side's addresses not on plain TCP.
func edgeWishes(cfg fileConfig) map[string]string {
	w := map[string]string{}
	if !lbOn(cfg) {
		return w
	}
	for _, e := range cfg.LB.Iran {
		if v, _ := normVia(e.Via); v != "" && v != "tcp" {
			if a, err := netip.ParseAddr(e.IP); err == nil { // auto6: its address now
				w[a.Unmap().String()] = v
			}
		}
	}
	return w
}

func (m *touMgr) edgeBlock() *engine.TouBlock {
	cfg := lbCur(m.fc)
	w := edgeWishes(cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	auto := false // Kharej weighs what this side's links lose too
	if cfg.LB != nil && lbOn(cfg) {
		for _, e := range cfg.LB.Iran {
			auto = auto || e.Dir == engine.DirAuto || e.Dir == engine.DirSplit || e.Via == "auto"
		}
	}
	if len(w) == 0 && len(m.st.Pairs) == 0 && !auto {
		return nil
	}
	// said also when no address is on auto any more: a path that just left auto
	// may still use its second carrier, and Kharej tells of it only who knows it
	b := &engine.TouBlock{Want: w, Loss: map[string]float64{}, Auto3: viaAuto3}
	b.GRE6 = b.Auto3 && viaGRE6
	b.Split = splitOn
	if fallOn {
		b.Fall = "1"
	}
	if auto {
		b.Up, b.UpID = engine.DirUpCounts()
	}
	if cfg.LB != nil {
		b.Auto = cfg.LB.UDPAuto
	}
	b.MaxPairs, b.Ports = pairsSay(), tou.PortsOn
	m.spareLoss(b)
	for _, p := range m.st.Pairs {
		if s := m.stat[pairKey(p)]; s != nil {
			if len(s.UDPPorts) > 0 {
				if b.PortUse == nil {
					b.PortUse = map[string][]tou.PortStatus{}
				}
				b.PortUse[pairKey(p)] = s.UDPPorts
			}
			b.Loss[pairKey(p)] = s.TxLossPct
			if s.Fec != nil {
				if b.Raw == nil {
					b.Raw = map[string]float64{}
				}
				b.Raw[pairKey(p)] = s.RxRawPct
			}
			if s.UpVia != "" {
				if b.UpVia == nil {
					b.UpVia = map[string]string{}
				}
				b.UpVia[pairKey(p)] = s.UpVia
			}
			if s.SentN > 0 {
				if b.Sent == nil {
					b.Sent = map[string][2]uint64{}
				}
				b.Sent[pairKey(p)] = [2]uint64{s.SentN, s.SentBad}
			}
		}
	}
	return b
}

func (m *touMgr) edgeGot(b *engine.TouBlock) {
	cfg := lbCur(m.fc)
	if b != nil {
		m.gotDirect(cfg, b.Direct)
	}
	w := edgeWishes(cfg)
	m.mu.Lock()
	m.peerKnown, m.peerListen = true, b != nil && b.Listen
	m.dirs = nil
	if b != nil {
		m.dirs, m.tcpUpBad = b.Dirs, b.TCPBad
		m.st.Split, m.st.UpTo, m.st.Fall, m.st.FallSplit = b.Split, b.UpTo, b.Fall, b.FallSplit
		m.st.Ports = goodPorts(b.UDPPorts)
	}
	var next []engine.TouPair
	if b == nil {
		if len(w) > 0 {
			next = m.st.Pairs // an older or restarting Kharej: it dials TCP, nothing to undo
		}
	} else {
		had := map[string]bool{}
		for _, p := range m.st.Pairs {
			had[p.I] = true
		}
		inner := map[string]bool{}
		for _, p := range b.Pairs {
			if pairCount(next, p.Alt) >= touPairsMax || p.Spare != "" || p.Alt && (!viaAuto3 || isV6(p.I) && !viaGRE6) || checkTouPair(p) != nil || w[p.I] == "" && !had[p.I] || inner[p.KIn] || inner[p.IIn] {
				continue
			}
			inner[p.KIn], inner[p.IIn] = true, true
			next = append(next, p)
		}
	}
	was := map[string]string{}
	for _, p := range m.st.Pairs {
		was[pathKey(p)] = pathWord(m.st.Pairs, p)
	}
	for _, p := range next {
		if o, w := was[pathKey(p)], pathWord(next, p); o != "" && o != w {
			delete(was, pathKey(p))
			m.logf("lb via: path %s > %s: new links go over %s now (%s)", p.I, p.K, w, lastPair(next, p).Why)
		}
	}
	m.st.Pairs = next
	m.edgeSpare(b, next)
	m.setGone(nil)
	if b != nil {
		m.setGone(b.Gone)
	}
	m.publishLocked()
	m.mu.Unlock()
	m.save(cfg)
}

// viaWord: what the pair's new links go over now.
func viaWord(p engine.TouPair) string {
	if p.On {
		return protoWord(p.Proto)
	}
	return "TCP"
}

// pathWord: what the new links of p's path go over, of its pairs in ps.
func pathWord(ps []engine.TouPair, p engine.TouPair) string {
	for _, x := range ps {
		if x.On && pathKey(x) == pathKey(p) {
			return viaWord(x)
		}
	}
	return "TCP"
}

// lastPair: the pair of p's path that says what changed last, and why.
func lastPair(ps []engine.TouPair, p engine.TouPair) engine.TouPair {
	for _, x := range ps {
		if pathKey(x) == pathKey(p) && (x.At > p.At || x.At == p.At && x.On && !p.On) {
			p = x
		}
	}
	return p
}

func pairCount(ps []engine.TouPair, alt bool) (n int) {
	for _, p := range ps {
		if p.Alt == alt {
			n++
		}
	}
	return
}

func protoWord(proto string) string {
	if proto == "gre" {
		return "GRE"
	}
	return "UDP"
}

// protoOf: the carrier a wish asks for, as in TouPair.Proto.
func protoOf(via string) string {
	if via == "gre" {
		return via
	}
	return ""
}

func (m *touMgr) edgeTick(cfg fileConfig, now time.Time) {
	m.readAll(now)
	w := edgeWishes(cfg)
	probes := false
	for _, v := range w {
		probes = probes || v == "auto" || fallOn
	}
	tlscarrier.AcceptProbes.Store(probes)
	m.listenInner(cfg)
	m.relaysEdge()
	m.askDirs(cfg, now) // lb_menuopen.go
	if m.rawRests(now) {
		m.save(cfg)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note = ""
	switch {
	case len(w) == 0:
	case !m.peerKnown:
	case !m.peerListen:
		m.note = tr("the Kharej server has no UDP port open for this (there: hs2 lb udp-listen), or runs an older hs2", "سرور خارج درگاه UDP برای این کار ندارد (آنجا: hs2 lb udp-listen) یا نسخهٔ hs2 آن قدیمی است")
	case len(m.st.Pairs) == 0:
		m.note = tr("waiting for the Kharej server", "در انتظار سرور خارج")
	}
	m.note = cmp.Or(m.note, m.besideNote(w))
	var no []string // asked for GRE, no GRE pair for it
	for ip, v := range w {
		if v == "gre" && m.peerKnown && !slices.ContainsFunc(m.st.Pairs, func(p engine.TouPair) bool { return p.I == ip && p.Proto == "gre" }) {
			no = append(no, ip)
		}
	}
	if len(no) > 0 {
		slices.Sort(no)
		m.note = fmt.Sprintf(tr("%s: the Kharej server does not take GRE (there: hs2 lb udp-listen --gre), runs an older hs2, or still ends the links of the former carrier", "%s: سرور خارج GRE را نمی‌پذیرد (آنجا: hs2 lb udp-listen --gre)، نسخهٔ hs2 آن قدیمی است، یا هنوز لینک‌های حامل پیشین را تمام می‌کند"), strings.Join(no, ", "))
	}
}

// listenInner opens the link listener on each inner address (it exists once
// the carrier's process made its interface).
func (m *touMgr) listenInner(cfg fileConfig) {
	rt := curLB()
	if rt == nil {
		return
	}
	ips := *touInner.Load()
	rt.mu.Lock()
	ln := rt.ln
	rt.mu.Unlock()
	host, port, _ := net.SplitHostPort(cfg.Addr)
	if h := net.ParseIP(host); ln == nil || host == "" || h != nil && h.IsUnspecified() {
		return // the wildcard listener takes them
	}
	have := ln.ListenIPs()
	for _, ip := range have { // of a carrier that is gone; no link is left in it
		if a, err := netip.ParseAddr(ip); err == nil && tou.AutoInner.Contains(a) && !slices.Contains(ips, ip) {
			ln.RemoveListener(ip)
		}
	}
	for _, ip := range ips {
		if slices.Contains(have, ip) {
			continue
		}
		x, err := engine.ListenLink(net.JoinHostPort(ip, port))
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		m.mu.Lock() // the status writer reads them
		said := m.lnErr[ip] == msg
		if err != nil {
			m.lnErr[ip] = msg
		} else {
			delete(m.lnErr, ip)
		}
		m.mu.Unlock()
		if err != nil {
			if !said {
				m.logf("lb via: listen on inner address %s: %v (tried again until the carrier service is up)", ip, err)
			}
			continue
		}
		ln.AddListener(x)
		m.logf("lb via: listening on inner address %s (port %s)", ip, port)
	}
}

// touInnerListen: the inner addresses this side listens on (Iran).
func touInnerListen(fc fileConfig) []string {
	if p := touInner.Load(); p != nil {
		return *p
	}
	if !touOn() || !lbOn(fc) || fc.Mode != "dial" || !fc.Reverse || configPath == "" {
		return nil
	}
	if h, _, _ := net.SplitHostPort(fc.Addr); h == "" || net.ParseIP(h).IsUnspecified() {
		return nil
	}
	_, f := touFiles(configPath)
	var out []string
	for _, p := range allPairs(loadTouState(f)) {
		if checkTouPair(p) == nil {
			out = append(out, p.IIn)
		}
	}
	return out
}

// edgeWant: which way a path's links should run, for retiring the others.
func (m *touMgr) edgeWant(path string) (udp, known bool) {
	i, k, _ := strings.Cut(path, ">")
	m.mu.Lock()
	defer m.mu.Unlock()
	on, ok, ps := m.ofPathLocked(i, k)
	if ok {
		if s := m.stat[pairKey(on)]; s == nil || !s.Usable {
			return false, false // Kharej may not know yet
		}
	}
	return ok, len(ps) > 0
}

// edgeSaid: Kharej puts the path's new links in a carrier, whether this side
// sees it work or not.
func (m *touMgr) edgeSaid(path string) bool {
	i, k, _ := strings.Cut(path, ">")
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok, _ := m.ofPathLocked(i, k)
	return ok
}

// edgeLeft: the path's new links go over its other carrier than this one, and
// that one works.
func (m *touMgr) edgeLeft(path string, gre bool) bool {
	i, k, _ := strings.Cut(path, ">")
	m.mu.Lock()
	defer m.mu.Unlock()
	on, ok, ps := m.ofPathLocked(i, k)
	if !ok || len(ps) < 2 || (on.Proto == "gre") == gre {
		return false
	}
	s := m.stat[pairKey(on)]
	return s != nil && s.Usable
}

func (m *touMgr) pairDeadLocked(p engine.TouPair) bool {
	s, read := m.stat[pairKey(p)]
	return read && (s == nil || s.State != "up")
}

// edgeDead: the path's carrier (the one in use, or with none in use all it
// has) does not get through now.
func (m *touMgr) edgeDead(path string) bool {
	i, k, _ := strings.Cut(path, ">")
	m.mu.Lock()
	defer m.mu.Unlock()
	on, ok, ps := m.ofPathLocked(i, k)
	if ok {
		return m.pairDeadLocked(on)
	}
	return len(ps) > 0 && !slices.ContainsFunc(ps, func(p engine.TouPair) bool { return !m.pairDeadLocked(p) })
}

// edgeDeadIn: the same of one of the path's two carriers.
func (m *touMgr) edgeDeadIn(path string, gre bool) bool {
	i, k, _ := strings.Cut(path, ">")
	m.mu.Lock()
	_, _, ps := m.ofPathLocked(i, k)
	if len(ps) > 1 {
		for _, p := range ps {
			if (p.Proto == "gre") == gre {
				defer m.mu.Unlock()
				return m.pairDeadLocked(p)
			}
		}
	}
	m.mu.Unlock()
	return m.edgeDead(path)
}

// ---- Kharej --------------------------------------------------------------------

func (m *touMgr) exitBlock() *engine.TouBlock {
	cfg := lbCur(m.fc)
	say := directSay(cfg, m.lb) // not under m.mu: it asks the balancer
	m.mu.Lock()
	defer m.mu.Unlock()
	l := lbOn(cfg) && cfg.LB.UDPListen != nil
	dirs := curDirect.Load().get().Infos()
	for k, v := range m.fallTextsLocked() {
		if dirs == nil {
			dirs = map[string]string{}
		}
		dirs[k] = joinText(v, dirs[k])
	}
	if !l && len(m.st.Pairs) == 0 && len(dirs) == 0 && say == nil {
		return nil
	}
	ps := slices.Clone(m.st.Pairs)                                                               // save sorts ours in place
	ps = slices.DeleteFunc(ps, func(p engine.TouPair) bool { return p.Alt && !m.st.auto3(p.I) }) // it knows one carrier on that path
	return &engine.TouBlock{Listen: l, Dirs: dirs, Pairs: ps, Split: splitOn, UpTo: m.st.UpTo, Fall: fallSay(), FallSplit: fallSay() != "", UDPPorts: slices.Clone(m.st.Ports), Direct: say, TCPBad: m.tcpUpBadLocked(time.Now())}
}

func (m *touMgr) exitGot(b *engine.TouBlock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peerKnown = true
	m.st.PeerPairs, m.peerPorts, m.portUse = 0, false, nil
	m.st.Want, m.st.Auto, m.st.Auto3, m.st.GRE6, m.peerLoss, m.peerSent = nil, nil, false, false, nil, nil
	if b == nil {
		return
	}
	m.st.Auto3, m.st.GRE6, m.st.Split, m.peerVia, m.st.Fall = b.Auto3, b.GRE6, b.Split, b.UpVia, b.Fall
	curDirect.Load().get().PeerUp(b.Up, b.UpID)
	m.peerUpLocked(b.Up, b.UpID)
	m.peerSent, m.peerRaw = b.Sent, b.Raw
	m.peerLoss = b.Loss
	m.st.PeerPairs = b.MaxPairs
	m.peerPorts, m.portUse = b.Ports, b.PortUse
	if b.Auto != nil {
		if _, err := b.Auto.Norm(); err == nil {
			m.st.Auto = b.Auto
		}
	}
	for ip, v := range b.Want {
		if n, err := normVia(v); err == nil && n != "tcp" && len(m.st.Want) < touPairsMax {
			if m.st.Want == nil {
				m.st.Want = map[string]string{}
			}
			m.st.Want[ip] = n
		}
	}
}

// newInner picks a free inner pair for the path: the same one each time as
// long as nothing else took it.
func (m *touMgr) newInner(k, i string, used map[string]bool) (kin, iin string) {
	h := fnv.New32a()
	h.Write(tlscarrier.ProbeKey(m.key)) // two tunnels between the same hosts differ
	h.Write([]byte(k + ">" + i))
	for n, x := 0, h.Sum32(); n < 1<<16; n, x = n+1, x+1 {
		v := 198<<24 | 18<<16 | (x&0xffff)<<1
		a := func(d uint32) string {
			return netip.AddrFrom4([4]byte{byte((v + d) >> 24), byte((v + d) >> 16), byte((v + d) >> 8), byte(v + d)}).String()
		}
		if kin, iin = a(0), a(1); !used[kin] && !used[iin] {
			return
		}
	}
	return "", ""
}

func (m *touMgr) exitTick(ctx context.Context, cfg fileConfig, now time.Time) {
	u := cfg.LB.UDPListen
	m.mu.Lock()
	idle := u == nil && len(m.st.Pairs) == 0
	m.mu.Unlock()
	if idle { // not set up: nothing is read or measured
		return
	}
	paths := m.lb.Paths()
	counts := m.lb.LinkCounts()
	used := map[string]bool{}
	if as, err := net.InterfaceAddrs(); err == nil {
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				used[n.IP.String()] = true
			}
		}
	}
	src := map[string]string{}
	for _, p := range paths {
		if p.Local == "" {
			src[p.Remote] = routeSrc(p.Remote)
		}
	}
	m.readAll(now)
	old := touOldLinks(now)

	m.mu.Lock()
	auto := tou.AutoConf{}
	if m.st.Auto != nil {
		auto = *m.st.Auto
	}
	auto, _ = auto.Norm()
	// the pairs the wishes ask for
	want := map[string]engine.TouPair{}
	also := map[string]string{} // ... and a second outer address that will do
	noGRE := ""
	var gone []string
	name := map[string]string{} // pairKey -> path name
	for _, p := range paths {
		k := p.Local
		if k == "" {
			k = src[p.Remote]
		}
		key := k + ">" + p.Remote
		name[key], name[key+altKey] = p.Name(), p.Name()
		if p.Gone && k != "" {
			gone = append(gone, p.Remote+">"+k)
		}
		if p.Gone || k == "" || u == nil || m.st.Want[p.Remote] == "" {
			continue
		}
		a, err := netip.ParseAddr(p.Remote)
		if err != nil {
			continue
		}
		out, good := m.outerFor(u, k, a.Is4())
		if good != "" {
			also[key] = net.JoinHostPort(good, fmt.Sprint(u.Port))
			also[key+altKey] = also[key]
		}
		want[key] = engine.TouPair{K: k, I: p.Remote, UDP: net.JoinHostPort(out, fmt.Sprint(u.Port)), MTU: u.MTU, Proto: protoOf(m.st.Want[p.Remote])}
		if want[key].Proto != "" && !u.GRE {
			delete(want, key)
			noGRE = p.Remote
		} else if viaAuto3 && m.st.auto3(p.Remote) && m.st.Want[p.Remote] == "auto" && u.GRE {
			g := want[key]
			g.Proto, g.Alt = "gre", true
			want[pairKey(g)] = g
		}
	}
	m.keepPorts(want, also, u)
	// links: how many run over UDP, and what plain TCP loses
	type in struct {
		path string
		gre  bool
	}
	links, plain, spares := map[in]int{}, map[string]int{}, 0
	inSpare, to := map[string]int{}, map[string]engine.TouPair{} // lb_swap.go
	for _, p := range m.st.Spare {
		inSpare[p.KIn], used[p.KIn], used[p.IIn] = 0, true, true
	}
	next := make(map[any]engine.LinkCount, len(counts))
	heard := map[string]bool{}                        // something came over plain TCP
	tcp, moved := map[string][2]uint64{}, [2]uint64{} // moved: by the whole tunnel (engine/lb_dirauto.go)
	hub := curDirect.Load().get()
	for _, c := range counts {
		next[c.Link] = c
		if o, ok := m.count[c.Link]; ok && c.Down >= o.Down && c.Up >= o.Up {
			moved[0], moved[1] = moved[0]+c.Down-o.Down, moved[1]+c.Up-o.Up
		}
		if c.UDP {
			if _, ok := inSpare[c.In]; ok {
				inSpare[c.In]++
			} else {
				links[in{c.Path, c.GRE}]++
			}
			continue
		}
		plain[c.Path]++
		if o, ok := m.count[c.Link]; ok && c.Up > o.Up && (!tou.ViaFine() || m.oldLink(now, c.Link)) {
			heard[c.Path] = true
		}
		if d, known := hub.Current(pathCut(c.Key)); viaScore && known && d != c.Direct {
			continue // left from the other direction, or a try of it
		}
		if o, ok := m.count[c.Link]; ok && c.Segs >= o.Segs && c.Resent >= o.Resent {
			t := tcp[c.Path]
			t[0], t[1] = t[0]+c.Segs-o.Segs, t[1]+c.Resent-o.Resent
			tcp[c.Path] = t
		}
	}
	m.count = next
	m.forgetBorn(next)
	m.warmLook(now, next)
	m.beside81(want, u, func(p engine.TouPair) bool { // lb_menuopen.go
		s := m.stat[pairKey(p)]
		return links[in{name[pathKey(p)], p.Proto == "gre"}]+old(p) > 0 && s != nil && s.State == "up"
	})
	// from gre to auto: the GRE carrier in use goes on as the one beside UDP
	for i := range m.st.Pairs {
		p := &m.st.Pairs[i]
		old, alt := pairKey(*p), pairKey(*p)+altKey
		if w, ok := want[alt]; !ok || p.Alt || p.Proto != "gre" || !m.st.swaps() && (p.UDP != w.UDP || p.MTU != w.MTU) || m.run[alt] != nil {
			continue
		}
		p.Alt = true
		m.run[alt], m.stat[alt] = m.run[old], m.stat[old]
		delete(m.run, old)
		delete(m.stat, old)
	}
	var keep []engine.TouPair
	waits := ""
	for _, p := range m.st.Pairs {
		key := pairKey(p)
		r := m.run[key]
		if r == nil {
			r = &touRun{sw: newSwitch(p)}
			m.run[key] = r
		}
		w, ok := want[key]
		same := ok && (w.UDP == p.UDP || also[key] == p.UDP) && w.MTU == p.MTU && w.Proto == p.Proto
		if n := name[key]; n != "" {
			r.path = n
		} else if g := p.I + ">" + p.K; name[">"+p.I] == "" && !slices.Contains(gone, g) {
			gone = append(gone, g) // removed, and its last link has ended: the balancer no longer has it
		}
		r.links = links[in{r.path, p.Proto == "gre"}]
		r.users = 0
		for _, c := range counts {
			if c.UDP && c.Path == r.path && c.GRE == (p.Proto == "gre") {
				r.users += c.Users
			}
		}
		busy := r.links+old(p) > 0
		if s := m.stat[key]; protoOf(m.st.Want[p.I]) != p.Proto && (s == nil || s.State != "up") {
			busy = false // from UDP to GRE or back, and nothing gets through the old one
		}
		if ok && !same && m.outerWaits(p, w, busy) {
			to[key], same = w, true
		}
		if ok && !same && !busy { // another outer address: made anew
			delete(m.run, key)
			continue
		}
		if ok && !same {
			waits = tr("the new UDP address, port or mtu waits: links still use the old one (at once: hs2 lb via ... tcp, then udp)", "نشانی، درگاه یا mtu تازهٔ UDP منتظر است: هنوز لینکی روی قبلی است (برای اعمال فوری: hs2 lb via ... tcp و سپس udp)")
		}
		if ok || busy {
			r.idle = time.Time{}
		} else if r.idle.IsZero() {
			r.idle = now
		} else if now.Sub(r.idle) > 30*time.Second {
			m.logf("lb via: path %s: carrier removed", key)
			delete(m.run, key)
			continue
		}
		used[p.KIn], used[p.IIn] = true, true
		delete(want, key)
		keep = append(keep, p)
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	full := 0
	for _, k := range keys {
		p := want[k]
		if pairCount(keep, p.Alt) >= m.st.pairsMax() {
			full++
			continue
		}
		i := p.I
		if p.Alt {
			i += altKey // an address of its own, whichever comes first
		}
		if p.KIn, p.IIn = m.newInner(p.K, i, used); p.KIn == "" {
			continue
		}
		used[p.KIn], used[p.IIn] = true, true
		m.run[k] = &touRun{sw: newSwitch(p), path: name[k]}
		keep = append(keep, p)
		m.logf("lb via: path %s: carrier on %s %s, inner %s > %s", k, protoWord(p.Proto), outerOf(p), p.KIn, p.IIn)
	}
	swapNote, beside := m.swapTick(now, keep, to, inSpare, old, used)
	spares += beside
	waits = cmp.Or(m.fullNote(full), waits, swapNote)
	// decide
	var probe, prove, feed []engine.TouPair
	at := map[string]int{} // pairKey -> its place in keep
	for i, p := range keep {
		at[pairKey(p)] = i
	}
	type health struct {
		usable bool
		loss   float64
	}
	hs := make([]health, len(keep))
	for i := range keep {
		p := &keep[i]
		key := pairKey(*p)
		r, s := m.run[key], m.stat[key]
		if d, _ := hub.Current(p.K, p.I); viaScore && d != r.direct {
			r.direct = d
			r.sw.DropTCP()
		}
		if moved[0]+moved[1] > 0 {
			r.sw.Moved(now, time.Duration(auto.WindowS)*time.Second, moved[0], moved[1])
		}
		if s != nil {
			r.noteSent(now, auto, 0, [2]uint64{s.SentN, s.SentBad}, s.TxLossPct)
			if l, ok := m.peerLoss[key]; ok {
				r.noteSent(now, auto, 1, m.peerSent[key], l)
			}
		}
		if t := tcp[r.path]; t[0] > 0 {
			r.sw.TCP(now, 0, t[0], t[1])
		}
		if heard[r.path] {
			r.sw.TCPAlive()
		}
		if at := r.talk.Note(now, heard[r.path], tcp[r.path][0] > 0); !at.IsZero() && !r.direct {
			r.sw.PlainQuiet(at)
			if tou.ViaFine() && r.asked != at && u != nil && m.st.Want[p.I] == "auto" && !p.Alt && p.Proto == "" { // ask at once, also beside a probe begun while it still worked
				r.asked, r.probing, r.probeAt = at, true, now.Add(touProbeT)
				probe = append(probe, *p)
			}
		}
		r.sw.Carrier(now, s)
		if l, ok := m.peerRaw[key]; ok && s != nil {
			r.sw.RawDown(now, l)
		}
		usable, loss := false, 0.0
		if s != nil {
			usable, loss = s.Usable, max(s.TxLossPct, m.peerLoss[key])
			r.sw.Repair = s.Fec != nil && s.Fec.On
		} else if r.sw.On && now.Sub(m.started) < 5*time.Second {
			usable = true // just started (or handed over): the last word holds until the first status
		}
		hs[i] = health{usable, loss}
	}
	for i := range keep {
		p := &keep[i]
		key := pairKey(*p)
		r, s := m.run[key], m.stat[key]
		usable, loss, was := hs[i].usable, hs[i].loss, pathWord(keep, *p)
		want := m.st.Want[p.I]
		via := want
		j, two := at[key+altKey]
		mate, paired := at[pathKey(*p)] // of a GRE one beside: the path's first carrier
		changed := false
		switch {
		case u != nil && want == "auto" && !p.Alt && p.Proto == "" && two && u.GRE && m.st.auto3(p.I):
			g := &keep[j]
			o := m.run[pairKey(*g)]
			changed = tou.Tick3(now, auto, &r.sw, &o.sw, usable, loss, hs[j].usable, hs[j].loss)
			for _, x := range []struct {
				p *engine.TouPair
				r *touRun
				h health
			}{{p, r, hs[i]}, {g, o, hs[j]}} {
				if x.p.On != x.r.sw.On {
					x.p.On, x.p.Why, x.p.At = x.r.sw.On, x.r.sw.Why, now.Unix()
					if !x.p.On && !x.h.usable {
						m.dead++
					}
				}
			}
		case p.Alt && want == "auto" && u != nil && u.GRE && m.st.auto3(p.I) && paired && keep[mate].Proto == "":
			// decided with the path's UDP carrier, just before
		default:
			switch {
			case besideOn && !p.Alt && p.Proto == "" && p.On && want == "gre" && two && u != nil && u.GRE && !keep[j].On:
				via = "udp" // the former carrier goes on until the GRE one beside it opens
			case p.Alt && u != nil && want == "auto" && u.GRE && m.st.auto3(p.I): // the former carrier still ends: this one alone
			case p.Alt && u != nil && u.GRE && (want == "gre" || want == "udp" && p.On) && !(paired && keep[mate].On && keep[mate].Proto == protoOf(want)):
				via = "gre" // auto was set to a fixed carrier: until that one is in use
			case want == "auto" && p.On && p.Proto == "gre" && !p.Alt && two && u != nil && hs[j].usable: // auto before the last carrier beside UDP was gone
				g := &keep[j]
				o := m.run[pairKey(*g)]
				o.sw.Take(now, "GRE stays until TCP is healthy")
				g.On, g.Why, g.At = true, o.sw.Why, now.Unix()
				via = "tcp"
			case u == nil || p.Alt || protoOf(via) != p.Proto: // no more, or the other carrier is asked for: these links end first
				via = "tcp"
			}
			if changed = r.sw.Tick(now, via, auto, usable, loss); changed {
				p.On, p.Why, p.At = r.sw.On, r.sw.Why, now.Unix()
				if !p.On && !usable {
					m.dead++
				}
				if q := &keep[mate]; besideOn && p.On && p.Alt && paired && q.On && protoOf(want) == p.Proto {
					o := m.run[pairKey(*q)]
					o.sw.Tick(now, "tcp", auto, hs[mate].usable, hs[mate].loss)
					q.On, q.Why, q.At = o.sw.On, o.sw.Why, now.Unix()
				}
			}
		}
		if w := pathWord(keep, *p); changed && w != was {
			m.logf("lb via: path %s: new links go over %s now (%s); the others stay until their users end", pathKey(*p), w, lastPair(keep, *p).Why)
		}
		// links in a dead carrier still hold their slots: dial beside them
		beside := plain[r.path]
		if !p.On && was != "TCP" && pathWord(keep, *p) != "TCP" { // ... in the path's other one
			beside += links[in{r.path, p.Proto != "gre"}]
		}
		if n := r.links - beside; touDeadLink && !p.On && n > 0 && (s == nil || s.State != "up") {
			spares += n
		}
		p.Loss, p.Clock = "", 0
		if s != nil && s.ClockOff != 0 { // to the minute: the file is written on each change
			p.Clock = cmp.Or(s.ClockOff/60*60, s.ClockOff)
		}
		shut, flaps := r.sw.Shut()
		if flaps > p.Flaps {
			m.logf("lb via: path %s: %s opened for a short time only, %d times by now; new links use it after %v without a break", key, protoWord(p.Proto), flaps, r.sw.Settle())
		}
		p.Shut, p.Flaps, p.TCPShut = unixOf(shut), flaps, unixOf(r.sw.TCPShut(now))
		if l, _ := r.sw.TCPLoss(now, auto); l >= 0 {
			p.Loss = fmt.Sprintf("%.1f", l)
		}
		if want == "auto" && u != nil && !p.Alt && p.Proto == "" && !r.probing && !now.Before(r.probeAt) {
			r.probing, r.probeAt = true, now.Add(touProbeT)
			probe = append(probe, *p)
		}
		if !r.proving && r.sw.ProofDue(now) {
			r.proving = true
			prove = append(prove, *p)
		}
		if want == "auto" && u != nil && m.run[pathKey(*p)+altKey] != nil && p.Spare == "" && r.youngDue(now, usable) {
			feed = append(feed, *p)
		}
	}
	m.st.Pairs = keep
	m.setGone(gone)
	down, lost := map[string]bool{}, map[in]bool{}
	for _, p := range keep {
		n := m.run[pairKey(p)].path
		on, used, ps := m.ofPathLocked(p.I, p.K)
		if n == "" {
			continue
		}
		if !used {
			on = ps[0]
		}
		m.lb.SetCarrier(n, used, on.Proto == "gre")
		if !used && p.Alt {
			continue // down says it of the first
		}
		down[n] = m.pairDeadLocked(on)
		lost[in{n, p.Proto == "gre"}] = used && pairKey(p) != pairKey(on) && m.pairDeadLocked(p)
	}
	m.publishLocked()
	m.st.UpTo = upTo(m.st.Pairs, name, gone)
	m.note = waits
	if u != nil && m.peerKnown && len(m.st.Want) == 0 {
		m.note = tr("open; Iran has no address set to udp or auto", "باز است؛ ایران هیچ نشانی را روی udp یا auto نگذاشته")
	}
	if noGRE != "" {
		m.note = fmt.Sprintf(tr("Iran asks for GRE on %s, not allowed here (hs2 lb udp-listen --gre): it stays on TCP", "ایران برای %s حامل GRE می‌خواهد و اینجا مجاز نیست (hs2 lb udp-listen --gre): روی TCP می‌ماند"), noGRE)
	}
	m.mu.Unlock()
	m.lb.MarkCarriers(func(path string) bool { return down[path] }, func(path string, gre bool) bool { return lost[in{path, gre}] })
	m.save(cfg)
	m.relaysExit(ctx, cfg, paths)
	m.fallTick(ctx, cfg, paths, now)
	if spares > 0 {
		if n := m.lb.SpareLinks(spares); n > 0 {
			m.logf("lb via: %d link(s) dialed beside the links of a dead carrier", n)
		}
	}
	for _, p := range probe {
		go m.probe(ctx, cfg, p, name[pairKey(p)], paths)
	}
	for _, p := range prove {
		go m.prove(ctx, cfg, p, name[pairKey(p)], paths)
	}
	for _, p := range feed {
		go m.feed(ctx, cfg, p, name[pairKey(p)], paths)
	}
	if now.Unix()%2 == 0 {
		if len(gone) > 0 {
			m.lb.TurnGone()
		}
		if n := m.lb.TurnCarrier(func(p engine.LBPath) bool { _, ok := m.useUDP(p); return ok }, m.warmKept, m.exitLeft); n != "" {
			m.mu.Lock()
			m.turned++
			m.mu.Unlock()
		}
	}
}

// oldLink: the link was there some seconds ago already. What a new one hears
// proves nothing: a filter that drops a connection after its first packets lets
// each new one say hello.
func (m *touMgr) oldLink(now time.Time, l any) bool {
	t, ok := m.born[l]
	if !ok {
		if m.born == nil {
			m.born = map[any]time.Time{}
		}
		m.born[l] = now
	}
	return ok && now.Sub(t) >= 5*time.Second
}

func (m *touMgr) forgetBorn(next map[any]engine.LinkCount) {
	for l := range m.born {
		if _, ok := next[l]; !ok {
			delete(m.born, l)
		}
	}
}

// viaScore: HS2_VIA_SCORE=0 compares the worse side of TCP and UDP as before.
var viaScore = os.Getenv("HS2_VIA_SCORE") != "0"

// viaTwice: HS2_VIA_DIAL2=0: one failed dial inside a live carrier sends an
// auto path back to TCP for a minute, as before.
var viaTwice = os.Getenv("HS2_VIA_DIAL2") != "0"

func newSwitch(p engine.TouPair) tou.Switch {
	return tou.Switch{Score: viaScore, Twice: viaTwice, GRE: p.Proto == "gre"}
}

// exitLeft: the new links of the path ("local>remote") go over its other
// carrier than this one.
func (m *touMgr) exitLeft(path string, gre bool) bool {
	k, i, _ := strings.Cut(path, ">")
	m.mu.Lock()
	defer m.mu.Unlock()
	on, ok, ps := m.ofPathLocked(i, k)
	return ok && len(ps) > 1 && (on.Proto == "gre") != gre
}

func pathCut(k string) (string, string) {
	a, b, _ := strings.Cut(k, ">")
	return a, b
}

// noteSent adds what a side's carrier sent since the last look. A carrier
// service without the counts tells only its last 5 s: about what an idle one
// sends counts then. No counts from a carrier that just came up are no counts
// yet, not a loss of 0.
func (r *touRun) noteSent(now time.Time, c tou.AutoConf, side int, cur [2]uint64, pct float64) {
	const (
		idlePkts = 4
		countsIn = 20 * time.Second // the first ones come after about 5 s, Iran's with the next exchange
	)
	o := r.sent[side]
	r.sent[side] = cur
	switch {
	case cur[0] == 0 && r.sw.UpFor(now) < countsIn:
	case cur[0] == 0:
		r.sw.UDPSent(now, c, side, 100*idlePkts, uint64(pct*idlePkts))
	case o[0] > 0 && cur[0] > o[0] && cur[1] >= o[1]:
		r.sw.UDPSent(now, c, side, cur[0]-o[0], cur[1]-o[1])
	}
}

// peerUpLocked: Iran's plain links' upload counts for via=auto. Caller holds m.mu.
func (m *touMgr) peerUpLocked(up map[string][4]uint64, id int64) {
	if !viaScore {
		return
	}
	now := time.Now()
	if id != 0 && id == m.upID {
		for _, p := range m.st.Pairs {
			r, k := m.run[pairKey(p)], p.I+">"+p.K
			c, o := up[k], m.up[k]
			if r == nil || o == [4]uint64{} {
				continue
			}
			i := 0
			if r.direct {
				i = 2
			}
			if c[i] > o[i] && c[i+1] >= o[i+1] {
				r.sw.TCP(now, 1, c[i]-o[i], c[i+1]-o[i+1])
			}
		}
	}
	m.up, m.upID = up, id
}

// touParent: the old process that handed over to this one and still drains.
var touParent = zduParentDraining

// touOldLinks counts the links over UDP that a draining old process still has
// on a pair: its carrier must stay as it is until they end. While that is not
// known (its file is not there yet, or old) every pair counts as used.
func touOldLinks(now time.Time) func(engine.TouPair) int {
	pid, ok := touParent()
	if !ok {
		return func(engine.TouPair) int { return 0 }
	}
	var d lbDrainFile
	b, err := os.ReadFile(lbDrainPath(configPath))
	if err != nil || json.Unmarshal(b, &d) != nil || d.PID != pid || now.Unix()-d.Updated > int64(lbDrainFresh/time.Second) {
		return func(engine.TouPair) int { return 1 }
	}
	return func(p engine.TouPair) (n int) {
		for _, x := range d.Paths {
			if x.Remote == p.I && (x.Local == p.K || x.Local == "") {
				n += x.UDP
			}
		}
		return
	}
}

// warmKept: the links of the path ("local>remote") still on TCP are its warm
// ones: none too many.
func (m *touMgr) warmKept(path string) bool {
	k, i, _ := strings.Cut(path, ">")
	m.mu.Lock()
	r := m.run[k+">"+i]
	m.mu.Unlock()
	if r == nil {
		return false
	}
	udp, plain := m.lb.PathLinks(r.path)
	return plain <= engine.TouWarm(udp+plain)
}

// probe measures the path's plain TCP (engine.ProbePath).
func (m *touMgr) probe(ctx context.Context, cfg fileConfig, p engine.TouPair, path string, paths []engine.LBPath) {
	var res engine.PathProbe
	var err error
	start := time.Now()
	m.mu.Lock()
	if r := m.run[pairKey(p)]; r != nil && r.sw.PlainIsQuiet() { // every link is silent: no need to wait out its data
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, touQuietProbe)
		defer stop()
	}
	m.mu.Unlock()
	for _, x := range paths {
		if x.Name() != path {
			continue
		}
		res, err = engine.ProbePath(ctx, dialWithin(ctx, func() (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: x.Addr, SNI: lbSNIFor(cfg, x.Remote), BindIP: x.Local,
				Key: tlscarrier.ProbeKey(m.key), Connect: 4 * time.Second, Profile: pathFront(m.fc, x.Front), PeerTargetNames: lbPeerTargetNames})
		}))
		break
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run[pairKey(p)]
	if r == nil {
		return
	}
	r.probing, r.probeErr = false, ""
	alt := m.run[pairKey(p)+altKey]
	udp, plain := m.lb.PathLinks(path)
	if viaScore && r.direct {
		if err != nil && plain == 0 { // no link of either direction, and none can be made
			r.sw.Probed(start, false)
		}
		return // it measured the reverse direction
	}
	r.sw.Probed(start, err == nil)
	if err != nil && tou.DialAnswered(err) {
		r.sw.ProbeAnswered()
	}
	if err != nil {
		r.probeErr = err.Error()
		if alt != nil && udp == 0 {
			r.probeAt = now.Add(touProbeT / 5) // the users wait for a decision
		}
	}
	for _, x := range []*touRun{r, alt} {
		if x != nil {
			x.sw.TCP(now, 0, res.Down, res.DownRe)
			x.sw.TCP(now, 1, res.Up, res.UpRe)
		}
	}
}

// dialWithin ends the wait for dial with ctx: a dial waits 10 s for hs2's proof
// whatever its context says, and a filter that lets a connection's first packets
// through is met just there.
func dialWithin(ctx context.Context, dial func() (*tlscarrier.Carrier, error)) func() (*tlscarrier.Carrier, error) {
	return func() (*tlscarrier.Carrier, error) {
		type got struct {
			c   *tlscarrier.Carrier
			err error
		}
		ch := make(chan got, 1)
		go func() {
			c, err := dial()
			ch <- got{c, err}
		}()
		select {
		case g := <-ch:
			return g.c, g.err
		case <-ctx.Done():
			go func() {
				if g := <-ch; g.err == nil {
					g.c.Close()
				}
			}()
			return nil, ctx.Err()
		}
	}
}

// prove asks hs2 itself through a carrier that was left for failed dials.
func (m *touMgr) prove(ctx context.Context, cfg fileConfig, x engine.TouPair, path string, paths []engine.LBPath) {
	err := m.within(ctx, cfg, x, path, paths)
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.run[pairKey(x)]; r != nil {
		r.proving = false
		r.sw.Proof(time.Now(), err == nil)
	}
}

// useUDP: new links of the path go into its carrier now.
func (m *touMgr) useUDP(p engine.LBPath) (engine.TouPair, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.st.Pairs {
		if x.On && x.I == p.Remote && (x.K == p.Local || p.Local == "") {
			return x, true
		}
	}
	return engine.TouPair{}, false
}

// dialPath wraps the dial of a path: into its carrier while that is in use,
// else (or when that fails) next.
func (m *touMgr) dialPath(ctx context.Context, next func(engine.LBPath, bool) (*tlscarrier.Carrier, error)) func(engine.LBPath, bool) (*tlscarrier.Carrier, error) {
	if m == nil {
		return next
	}
	return func(p engine.LBPath, scout bool) (*tlscarrier.Carrier, error) {
		x, ok := m.useUDP(p)
		if !ok {
			return next(p, scout)
		}
		if done, ok := m.warmDial(x, p); ok {
			// its own short dial: a TCP path that is shut is why UDP is in use,
			// and must not count against the path
			rev := func() (*tlscarrier.Carrier, error) {
				if curDirect.Load().get().Split(p.Local, p.Remote) { // the TCP link of a split path is split (engine/lb_split.go)
					return next(p, scout)
				}
				return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: p.Addr, SNI: lbSNIFor(lbCur(m.fc), p.Remote), BindIP: p.Local,
					Key: m.key, Connect: 4 * time.Second, Profile: pathFront(m.fc, p.Front), PeerTargetNames: lbPeerTargetNames})
			}
			c, err := warmLink(ctx, curDirect.Load().get(), p, rev)
			done(err)
			if err == nil {
				m.warmDialed(x, c, time.Now())
				return c, nil
			}
			m.logf("lb via: path %s: no warm TCP link (%v), none for %v", pairKey(x), err, touWarmRest)
		}
		_, port, _ := net.SplitHostPort(p.Addr)
		start := time.Now()
		c, err := tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: net.JoinHostPort(x.IIn, port), SNI: lbSNIFor(lbCur(m.fc), p.Remote), BindIP: x.KIn,
			Key: m.key, Connect: 2 * time.Second, Profile: pathFront(m.fc, p.Front), PeerTargetNames: lbPeerTargetNames})
		if err == nil {
			m.mu.Lock()
			if r := m.run[pairKey(x)]; r != nil {
				r.sw.DialOK()
			}
			m.mu.Unlock()
			return c, nil
		}
		now := time.Now()
		silent := readCarrier(x, now).Silent(now)
		m.logf("lb via: path %s: a link over %s failed (%v, carrier silent: %v), dialing TCP", pairKey(x), protoWord(x.Proto), err, silent)
		if !silent && tou.DialAnswered(err) { // tou/heal83.go: the carrier works, hs2 is down or starts
			c, perr := next(p, scout)
			m.mu.Lock()
			if r := m.run[pairKey(x)]; r != nil {
				r.sw.DialRefused(time.Now(), perr == nil)
			}
			m.mu.Unlock()
			return c, perr
		}
		m.mu.Lock()
		if r := m.run[pairKey(x)]; r != nil {
			r.sw.DialFailedFrom(start, now, silent)
		}
		m.mu.Unlock()
		return next(p, scout)
	}
}

// warmDir: HS2_L95_WARMDIR=1 (off by default; Kharej) dials the warm link of a
// path in a carrier in the path's direction. Without it that link is always
// dialed in reverse: on a path set to direct both servers then close it, as one
// that runs the wrong way, and it is dialed again, every 2 s.
var warmDir = os.Getenv("HS2_L95_WARMDIR") == "1"

// warmLink dials the plain link beside a carrier, in the path's direction.
func warmLink(ctx context.Context, hub *engine.DirectHub, p engine.LBPath, rev func() (*tlscarrier.Carrier, error)) (*tlscarrier.Carrier, error) {
	if direct, _ := hub.Current(p.Local, p.Remote); warmDir && direct {
		return hub.Take(ctx, p.Local, p.Remote, 4*time.Second)
	}
	return rev()
}

// ---- status, doctor ----------------------------------------------------------------

// touPairStatus is a carrier in the status file.
type touPairStatus struct {
	Path    string  `json:"path"` // local > remote
	Via     string  `json:"via"`  // configured
	On      bool    `json:"on"`   // new links use it
	Links   int     `json:"links,omitempty"`
	UDP     string  `json:"udp"`             // Kharej's outer address
	Proto   string  `json:"proto,omitempty"` // gre; empty: UDP
	Now     string  `json:"now,omitempty"`   // of a path with two carriers: what new links use
	State   string  `json:"state"`           // no-service | connecting | up | down | mtu | clock
	Clock   int64   `json:"clock_off_s,omitempty"`
	Loss    float64 `json:"udp_loss_pct"`
	Sides   string  `json:"sides,omitempty"` // Kharej, HS2_VIA_SCORE: both by side
	RTT     float64 `json:"rtt_ms"`
	TCP     string  `json:"tcp_loss_pct,omitempty"`
	Why     string  `json:"why,omitempty"`
	At      int64   `json:"at,omitempty"`
	Shut    int64   `json:"closed_since,omitempty"`   // the carrier, unix s; a short opening does not end it
	Flaps   int     `json:"short_openings,omitempty"` // in the last half hour
	TCPShut int64   `json:"tcp_closed_since,omitempty"`
	// of GRE: the loss of each direction, and the way Iran's packets go when it
	// is not the path's own address (lb_split.go)
	Down   float64 `json:"down_loss_pct"`
	DownTo string  `json:"down_to,omitempty"`
	Up     float64 `json:"up_loss_pct"`
	// what the route itself loses; Loss, Down and Up are after repair (tou/fec.go)
	DownRaw float64          `json:"down_raw_loss_pct,omitempty"`
	UpRaw   float64          `json:"up_raw_loss_pct,omitempty"`
	Repair  string           `json:"repair,omitempty"` // of what this side sends: parity now in use
	UpVia   string           `json:"up_via,omitempty"`
	Ports   []tou.PortStatus `json:"udp_ports,omitempty"` // Kharej's ports as Iran's carrier found them (tou/ports.go)
	Users   int              `json:"users,omitempty"`     // Kharej: user streams on those links
	Gone    bool             `json:"gone,omitempty"`      // a reload removed the path: the carrier goes with its last link
	Spare   string           `json:"spare,omitempty"`     // new | old: the carrier on the address to come, or on the former one (lb_swap.go)
	Listen  string           `json:"listen_error,omitempty"`
	Probe   string           `json:"probe_error,omitempty"`
}

// outerOf: Kharej's outer address to show; GRE has no port.
func outerOf(p engine.TouPair) string {
	if a, err := netip.ParseAddrPort(p.UDP); err == nil && p.Proto != "" {
		return a.Addr().String()
	}
	return p.UDP
}

func touStatusNow() ([]touPairStatus, string) {
	m := curTou.Load()
	if m == nil {
		return nil, ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []touPairStatus
	for _, p := range m.st.Pairs {
		key := pairKey(p)
		x := touPairStatus{Path: p.K + " > " + p.I, Via: m.st.Want[p.I], On: p.On, UDP: outerOf(p), Proto: p.Proto, State: "no-service", TCP: p.Loss, Why: p.Why, At: p.At, Shut: p.Shut, Flaps: p.Flaps, TCPShut: p.TCPShut}
		if _, _, ps := m.ofPathLocked(p.I, p.K); len(ps) > 1 {
			l := lastPair(ps, p)
			x.Now, x.Why, x.At = pathWord(ps, p), l.Why, l.At
		}
		x.Gone = m.pathGone(p.I + ">" + p.K)
		if m.edge {
			x.Path = p.I + " > " + p.K
			x.Listen = m.lnErr[p.IIn]
		} else if r := m.run[key]; r != nil {
			x.Links, x.Users, x.Probe = r.links, r.users, r.probeErr
			if viaScore && x.Via == "auto" {
				a := tou.AutoConf{}
				if m.st.Auto != nil {
					a = *m.st.Auto
				}
				a, _ = a.Norm()
				t, u := r.sw.Sides(time.Now(), a)
				f := func(x float64) string {
					if x < 0 {
						return "?"
					}
					return fmt.Sprintf("%.1f", x)
				}
				x.Sides = fmt.Sprintf("TCP download %s upload %s, %s download %s upload %s", f(t[0]), f(t[1]), protoWord(p.Proto), f(u[0]), f(u[1]))
				if r.sw.Spared > 0 {
					x.Sides += fmt.Sprintf(", failed dials %d", r.sw.Spared)
				}
			}
		}
		if s := m.stat[key]; s != nil {
			x.State, x.RTT, x.Loss = s.State, s.RTTMs, max(s.TxLossPct, m.peerLoss[key])
			x.Down, x.Up = s.TxLossPct, m.peerLoss[key]
			if p.Proto == "gre" {
				x.DownTo = p.I
			}
			if x.UpVia = m.peerVia[key]; m.edge {
				x.Down, x.Up, x.UpVia = s.RxLossPct, s.TxLossPct, s.UpVia
				x.DownRaw, x.UpRaw = s.RxRawPct, s.TxRawPct
			} else {
				x.DownRaw, x.UpRaw = s.TxRawPct, s.RxRawPct
			}
			if f := s.Fec; f != nil && f.On {
				x.Repair = fmt.Sprintf("%d+%d", f.Data, f.Parity)
			}
			if x.Ports = s.UDPPorts; !m.edge {
				x.Ports = m.portUse[key]
			}
			if p.Proto != "" || len(x.Ports) > 0 && !strings.HasSuffix(p.UDP, fmt.Sprintf(":%d", x.Ports[0].Port)) {
				x.Ports = nil // said of the carrier before this one
			}
			if s.State == "up" && !s.MTUOK {
				x.State = "mtu"
			}
			if s.ClockOff != 0 {
				x.State, x.Clock = "clock", s.ClockOff
			}
		}
		if p.Clock != 0 && (x.State == "connecting" || x.State == "down") { // Kharej refuses our hellos
			x.State, x.Clock = "clock", -p.Clock
		}
		out = append(out, x)
	}
	out = m.spareStatus(out)
	note := m.note
	if m.lastErr != "" {
		note = m.lastErr
	}
	return out, note
}

// viaOf is the configured carrier of a status row.
func (m *touMgr) viaOf(local, remote string) string {
	if m.edge {
		if v := edgeWishes(lbCur(m.fc))[local]; v != "" {
			return v
		}
		return "tcp"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.st.Want[remote]; v != "" {
		return v
	}
	return "tcp"
}

func viaName(v string) string {
	if v == "auto" {
		return tr("auto", "خودکار")
	}
	return strings.ToUpper(v)
}

// lbViaText is a row's carrier: what is set and, when the live links differ
// from it, what runs.
func lbViaText(p engine.LBPathView) string {
	via := p.Via
	if via == "" {
		if p.UDP == 0 {
			return "-"
		}
		via = "udp"
	}
	live := "tcp"
	if p.UDP > 0 {
		live = "udp"
		if via == "gre" || p.GRE == p.UDP {
			live = "gre"
		} else if p.GRE > 0 { // some still end in the other one
			live = "udp+gre"
		}
	}
	switch {
	case p.Links == 0:
		return viaName(via)
	case p.UDP > 0 && p.UDP < p.Links:
		return fmt.Sprintf("%s (%s %d/%d)", viaName(via), viaName(live), p.UDP, p.Links)
	case via != live:
		return viaName(via) + " (" + viaName(live) + ")"
	}
	return viaName(via)
}

// whyText is a tou.Switch reason in the chosen language.
func whyText(s string) string {
	if deepLang != "fa" {
		return s
	}
	return strings.NewReplacer(append(fallWords, "the Iran side does not tell its loss: by cuts only", "سوی ایران افت خود را نمی‌گوید: فقط با بریده‌شدن",
		"cannot be dialed", "شماره‌گیری نمی‌شود", "too little traffic to tell", "ترافیک برای داوری کم است", "a try runs", "آزمودن در جریان است",
		"not measured (tried only while the path is cut)", "سنجیده نشده (فقط وقتی مسیر بریده است آزموده می‌شود)", "measuring: waiting for the Iran side's first counts", "در حال سنجش: در انتظار نخستین شمارش سوی ایران",
		"measuring: waiting for the Kharej server's first reading", "در حال سنجش: در انتظار نخستین عدد سرور خارج", "the Kharej server takes no connection from here yet", "سرور خارج هنوز هیچ اتصالی از اینجا نمی‌پذیرد",
		"measuring", "در حال سنجش", " so far", " تا اکنون", "last known", "آخرین عدد", " packets", " بسته", "at most ", "حداکثر ", " s left", " ثانیه مانده",
		"next try after ", "آزمودن بعدی دست‌کم پس از ", " min at the earliest", " دقیقه", " min ago", " دقیقه پیش", "not clearly better", "برتری روشن ندارد",
		"not known", "نامعلوم", "stays ", "می‌ماند ", "trying ", "آزمودن ", " with 2 links", " با ۲ لینک", "changes ", "تعویض ", "tries ", "آزمودن ",
		"the path is cut", "مسیر بریده است", "failed dials", "شماره‌گیری ناکام", "kept over the restart", "از پردازهٔ پیشین", "a dial failed", "شماره‌گیری ناکام", "download", "دانلود", "upload", "آپلود", " loses ", " افت ",
		"TCP loses in bursts", "افت رگباری TCP", "GRE loses more than TCP", "افت GRE بیش از TCP", "UDP loses more than TCP", "افت UDP بیش از TCP",
		"auto:", "خودکار:", "reverse", "ریورس", "direct", "دایرکت", "UDP does not get through", "UDP عبور نمی‌کند", "GRE does not get through", "GRE عبور نمی‌کند", "hs2 does not answer inside", "hs2 پاسخ نمی‌دهد درون", "hs2 answers inside", "hs2 پاسخ می‌دهد درون", " again", " (دوباره)", "TCP does not get through", "TCP عبور نمی‌کند", "GRE loses", "افت GRE", "set to ", "تنظیم روی ", "TCP loses", "افت TCP", "UDP loses", "افت UDP",
		"TCP healthy for", "TCP سالم به مدت", "loss", "افت")...).Replace(s)
}

// touLines describes the carriers, one line each.
func touLines(s lbStatus) []string {
	var out []string
	for _, p := range s.Tou {
		st := map[string]string{"no-service": tr("carrier service not running", "سرویس حامل اجرا نیست"), "connecting": tr("closed (no answer yet)", "بسته (هنوز پاسخی نیامده)"),
			"up": tr("open", "باز"), "down": tr("closed", "بسته"), "mtu": tr("large packets do not pass", "بستهٔ بزرگ رد نمی‌شود"),
			"no-address": tr("closed: this address is not on any interface of this server (ip -br addr)", "بسته: این نشانی روی هیچ کارت شبکهٔ این سرور نیست (ip -br addr)"),
			"clock":      fmt.Sprintf(tr("refused, the two servers' clocks differ by %d s", "رد می‌شود، ساعت دو سرور %d ثانیه اختلاف دارد"), max(p.Clock, -p.Clock))}[p.State]
		l := fmt.Sprintf(protoWord(p.Proto)+tr(" %s (Kharej %s): %s", " %s (خارج %s): %s"), p.Path, p.UDP, st)
		if p.Shut > 0 && (p.State == "down" || p.State == "connecting" || p.State == "up" && p.Flaps > 0) {
			l += fmt.Sprintf(tr(" · does not get through since %s", " · از %s رد نمی‌شود"), time.Unix(p.Shut, 0).Format("01-02 15:04:05"))
		}
		if p.Flaps > 0 {
			l += fmt.Sprintf(tr(" · opened %d times for a short time only", " · %d بار فقط برای مدتی کوتاه باز شد"), p.Flaps)
		}
		if p.State == "up" || p.State == "mtu" {
			l += fmt.Sprintf(tr(" · loss %.1f%% · ping %.0f ms", " · افت %.1f%% · پینگ %.0f ms"), p.Loss, p.RTT)
		}
		if p.Proto == "gre" && (p.State == "up" || p.State == "mtu") {
			l += fmt.Sprintf(tr(" (down %.1f%%, up %.1f%%)", " (پایین %.1f%%، بالا %.1f%%)"), p.Down, p.Up)
			if p.UpVia != "" {
				l += fmt.Sprintf(tr(" · down %s · up via %s", " · پایین %s · بالا از %s"), p.DownTo, upWord(p.UpVia))
			}
		}
		if (p.State == "up" || p.State == "mtu") && (p.Repair != "" || p.DownRaw > p.Down+0.5 || p.UpRaw > p.Up+0.5) {
			l += fmt.Sprintf(tr(" · after loss repair; the route itself loses down %.1f%%, up %.1f%%", " · پس از جبران افت؛ افت خود مسیر: پایین %.1f%%، بالا %.1f%%"), p.DownRaw, p.UpRaw)
		}
		if len(p.Ports) > 1 {
			l += " · " + tou.PortsText(p.Ports)
		}
		if p.TCP != "" {
			l += fmt.Sprintf(tr(" · TCP loss %s%%", " · افت TCP %s%%"), p.TCP)
		}
		if p.TCPShut > 0 {
			l += fmt.Sprintf(tr(" · TCP does not get through since %s", " · TCP از %s رد نمی‌شود"), time.Unix(p.TCPShut, 0).Format("01-02 15:04:05"))
		}
		if p.Spare != "" {
			l += map[string]string{"new": tr(" · address to come: takes over once it works", " · نشانی آینده: پس از کارکردن جای کنونی را می‌گیرد"),
				"old": fmt.Sprintf(tr(" · former address: ends with its %d link(s)", " · نشانی پیشین: با پایان %d لینکش برچیده می‌شود"), p.Links)}[p.Spare]
			out = append(out, l)
			continue
		}
		if p.Gone {
			out = append(out, l+goneText(p))
			continue
		}
		l += " · " + tr("new links: ", "لینک تازه: ") + cmp.Or(p.Now, viaWord(engine.TouPair{On: p.On, Proto: p.Proto}))
		if p.At > 0 && p.Why != "" {
			l += fmt.Sprintf(tr(" since %s (%s)", " از %s (%s)"), time.Unix(p.At, 0).Format("01-02 15:04:05"), whyText(p.Why))
		}
		if p.Sides != "" {
			l += " · " + whyText(p.Sides)
		}
		if p.Listen != "" {
			l += " · " + p.Listen
		}
		out = append(out, l)
	}
	ks := slices.Sorted(maps.Keys(s.Dirs))
	for _, k := range ks {
		out = append(out, tr("direction ", "جهت ")+strings.ReplaceAll(k, ">", " > ")+": "+whyText(s.Dirs[k]))
	}
	if s.TouNote != "" {
		w := "UDP: "
		if strings.Contains(s.TouNote, "GRE") {
			w = "GRE: "
		}
		out = append(out, w+s.TouNote)
	}
	return out
}

// touFindings is `hs2 doctor`'s look at the carriers.
func touFindings(st []namedStatus) []finding {
	var out []finding
	for _, s := range st {
		if s.age > 30 {
			continue
		}
		ls := s.ls.lbStatus
		wants := len(ls.Tou) > 0
		for _, p := range s.ls.LBPaths {
			wants = wants || p.Via == "udp" || p.Via == "auto" || p.Via == "gre"
		}
		lines := touLines(ls)
		for i, p := range ls.Tou {
			f := finding{Sev: "OK", Area: "UDP carrier", What: lines[i]}
			switch {
			case p.State == "no-service":
				f.Sev, f.Do = "WARN", tr("start it: systemctl start hs2-tou@TUNNEL (hs2 lb via / udp-listen installs it)", "آن را روشن کنید: systemctl start hs2-tou@TUNNEL (دستورهای hs2 lb via و udp-listen نصبش می‌کنند)")
			case p.State == "no-address":
				f.Sev, f.Do = "WARN", tr("add the address to the interface, or remove it here (hs2 lb remove-ip)", "نشانی را روی کارت شبکه بگذارید یا از اینجا بردارید (hs2 lb remove-ip)")
			case p.State == "mtu":
				f.Sev, f.Do = "WARN", tr("on Kharej: hs2 lb udp-listen with --mtu 1400 or less", "روی خارج: hs2 lb udp-listen با --mtu 1400 یا کمتر")
			case p.State == "clock":
				f.Sev, f.Do = "WARN", tr("set the time on both servers (timedatectl set-ntp true); the UDP port is open", "ساعت هر دو سرور را درست کنید (timedatectl set-ntp true)؛ درگاه UDP باز است")
			case p.State != "up":
				f.Sev, f.Do = "WARN", tr("open the UDP port in Kharej's firewall; if it is open, this route drops UDP: use tcp", "درگاه UDP را در دیوار آتش خارج باز کنید؛ اگر باز است این مسیر UDP را می‌اندازد: tcp را انتخاب کنید")
			case p.Listen != "":
				f.Sev = "WARN"
			}
			if p.Proto == "gre" {
				f.Area = "GRE carrier"
				switch f.Do = strings.ReplaceAll(f.Do, "hs2-tou@", map[bool]string{false: "hs2-tougre@", true: "hs2-tougre6@"}[isV6(p.UDP)]); {
				case p.State == "clock":
					f.Do = tr("set the time on both servers (timedatectl set-ntp true)", "ساعت هر دو سرور را درست کنید (timedatectl set-ntp true)")
				case p.State == "connecting" || p.State == "down":
					f.Do = tr("allow IP protocol 47 from the other server in both firewalls; if it is, this route drops GRE", "پروتکل ۴۷ (GRE) از سرور دیگر را در دیوار آتش هر دو سو باز کنید؛ اگر باز است این مسیر GRE را می‌اندازد")
				}
			}
			if p.Spare != "" && f.Sev == "WARN" {
				f.Why = tr("the path stays on its present carrier", "مسیر روی حامل کنونی خود می‌ماند")
			} else if f.Sev == "WARN" {
				f.Why = tr("until then the path's links run over plain TCP", "تا آن وقت لینک‌های این مسیر روی TCP عادی می‌مانند")
				if p.Now != "" {
					f.Why = fmt.Sprintf(tr("auto cannot choose %s until then; the path's new links use %s", "تا آن وقت خودکار نمی‌تواند %s را برگزیند؛ لینک‌های تازهٔ مسیر روی %s هستند"), protoWord(p.Proto), p.Now)
				}
			}
			out = append(out, f)
		}
		if ls.TouNote != "" && wants {
			f := finding{Sev: "WARN", Area: "UDP carrier", What: ls.TouNote}
			if !slices.ContainsFunc(ls.Tou, func(p touPairStatus) bool { return p.On }) {
				f.Why = tr("the path runs over plain TCP", "مسیر روی TCP عادی است")
			}
			out = append(out, f)
		}
	}
	return out
}

// ---- commands ------------------------------------------------------------------

type touFlagSet struct {
	loss, back, better *float64
	win, backS, hold   *int
	mtu                *int
	gre                *bool
	fs                 *flag.FlagSet
}

func touFlags(fs *flag.FlagSet) touFlagSet {
	return touFlagSet{fs: fs,
		loss:   fs.Float64("loss", 0, "via auto: TCP loss percent that asks for UDP (5)"),
		win:    fs.Int("window", 0, "via auto: ... over this many seconds (60)"),
		better: fs.Float64("better", 0, "via auto: UDP may lose at most this share of TCP's loss (0.5)"),
		back:   fs.Float64("back-loss", 0, "via auto: TCP is healthy below this loss percent (2)"),
		backS:  fs.Int("back-after", 0, "via auto: healthy TCP for this many seconds: back to TCP (600)"),
		hold:   fs.Int("hold", 0, "via auto: least seconds between two changes (300)"),
		mtu:    fs.Int("mtu", 0, "udp-listen: largest outer packet (1500)"),
		gre:    fs.Bool("gre", false, "udp-listen: carriers over GRE (IP protocol 47) too, for paths Iran sets to gre or auto (auto: with TCP and UDP, the best of the three); --gre=false: no more")}
}

// setViaIP sets the carrier of an address of this side's list.
func setViaIP(l []lbIP, ip, via string) ([]lbIP, error) {
	v, err := normVia(via)
	if err != nil {
		return nil, err
	}
	for i := range l {
		if lbEntryKey(l[i].IP) == lbEntryKey(ip) {
			l[i].Via = v
			if v == "tcp" {
				l[i].Via = ""
			}
			return l, nil
		}
	}
	return nil, fmt.Errorf(tr("%s is not in the list", "%s در فهرست نیست"), ip)
}

// lbSectionOf edits the lb section of config cur.
func lbSectionOf(cur []byte, fc fileConfig, edit func(*lbConfig) error) ([]byte, error) {
	m, err := loadConfigMap(cur)
	if err != nil {
		return nil, err
	}
	if !lbOn(fc) {
		return nil, errors.New(tr("lb is off — add a local IP first", "lb خاموش است — اول یک IP محلی اضافه کنید"))
	}
	lb := *fc.LB
	if err := edit(&lb); err != nil {
		return nil, err
	}
	nfc := fc
	nfc.LB = &lb
	if err := validateLB(nfc); err != nil {
		return nil, err
	}
	m["lb"] = lb
	nb, err := marshalConfig(m)
	if err != nil {
		return nil, err
	}
	return keepPrivateKeys(cur, nb), nil
}

func viaChange(cur []byte, fc fileConfig, ip string, pos []string, f touFlagSet) ([]byte, error) {
	if len(pos) != 1 {
		return nil, errors.New("usage: hs2 lb via -u U --ip IP|auto6 tcp|udp|auto|gre [--loss PCT --window S --better SHARE --back-loss PCT --back-after S --hold S]")
	}
	if fc.Mode != "dial" {
		return nil, errors.New(tr("the carrier is set on the Iran server, for its own addresses", "حامل مسیر روی سرور ایران و برای نشانی‌های همان سرور تنظیم می‌شود"))
	}
	return lbSectionOf(cur, fc, func(lb *lbConfig) error {
		l, err := setViaIP(slices.Clone(lb.Iran), ip, pos[0])
		if err != nil {
			return err
		}
		lb.Iran = l
		a := tou.AutoConf{}
		if lb.UDPAuto != nil {
			a = *lb.UDPAuto
		}
		f.fs.Visit(func(x *flag.Flag) {
			switch x.Name {
			case "loss":
				a.LossPct = *f.loss
			case "window":
				a.WindowS = *f.win
			case "better":
				a.Better = *f.better
			case "back-loss":
				a.BackLossPct = *f.back
			case "back-after":
				a.BackS = *f.backS
			case "hold":
				a.HoldS = *f.hold
			}
		})
		if lb.UDPAuto = &a; a == (tou.AutoConf{}) {
			lb.UDPAuto = nil
		}
		return nil
	})
}

func udpListenChange(cur []byte, fc fileConfig, ip string, ports []int, pos []string, f touFlagSet) ([]byte, error) {
	off := len(pos) == 1 && pos[0] == "off"
	if len(pos) > 0 && !off {
		return nil, errors.New("usage: hs2 lb udp-listen -u U [--port N[,N...]] [--ip IP|own] [--mtu N] [--gre] | off")
	}
	if fc.Mode != "listen" {
		return nil, errors.New(tr("the UDP port is opened on the Kharej server", "درگاه UDP روی سرور خارج باز می‌شود"))
	}
	return lbSectionOf(cur, fc, func(lb *lbConfig) error {
		if off {
			lb.UDPListen = nil
			return nil
		}
		u := lbUDPListen{}
		if lb.UDPListen != nil {
			u = *lb.UDPListen
		}
		if len(ports) > 0 {
			u.Port, u.Ports = ports[0], slices.Clone(ports[1:])
			if len(u.Ports) == 0 {
				u.Ports = nil
			}
		}
		if u.Port == 0 {
			u.Port = lbTunnelPort(fc)
		}
		f.fs.Visit(func(x *flag.Flag) {
			if x.Name == "gre" {
				u.GRE = *f.gre
			}
		})
		if *f.mtu != 0 {
			u.MTU = *f.mtu
		}
		if ip == "own" { // each path its own address
			u.IP, u.IP6, u.Fixed = "", "", false
		} else if ip != "" {
			v, ok := userIP(ip)
			p := net.ParseIP(v)
			if !ok || !isLocalIP(p) {
				return fmt.Errorf(tr("%s is not on any interface of this server (ip -br addr)", "%s روی هیچ کارت شبکهٔ این سرور نیست (ip -br addr)"), ip)
			}
			if p.To4() != nil {
				u.IP = p.String()
			} else {
				u.IP6 = p.String()
			}
			u.Fixed = true
		}
		lb.UDPListen = &u
		return nil
	})
}

// touUnitText is the carrier's service of one tunnel.
func touUnitText(exe string) string {
	return `[Unit]
Description=hs2 TCP-over-UDP carrier of %i
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
ExecStart=` + exe + ` tou run -watch -c /etc/hs2/tou/%i.json
Restart=always
RestartSec=1
RuntimeDirectory=hs2-tou
RuntimeDirectoryMode=0750
RuntimeDirectoryPreserve=yes
LimitNOFILE=65536
NoNewPrivileges=true
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_DAC_READ_SEARCH
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`
}

// touKind is a carrier's service: UDP's, and GRE's beside it.
type touKind struct {
	name, word string
	gre, v6    bool
}

var touKinds = []touKind{{"hs2-tou", "UDP", false, false}, {"hs2-tougre", "GRE", true, false}, {"hs2-tougre6", "GRE (IPv6)", true, true}}

func (k touKind) unit(cfg string) string {
	return k.name + "@" + strings.TrimSuffix(filepath.Base(cfg), ".json") + ".service"
}

func (k touKind) conf(cfg string) string {
	c, _ := touFiles(cfg)
	if k.v6 {
		return touGRE6Conf(c)
	} else if k.gre {
		return touGREConf(c)
	}
	return c
}

func (k touKind) text(exe string) string {
	s := touUnitText(exe)
	if k.gre {
		s = strings.NewReplacer("TCP-over-UDP", "TCP-over-"+k.word, "%i.json", map[bool]string{false: "%i.gre.json", true: "%i.gre6.json"}[k.v6], "CAP_NET_ADMIN ", "CAP_NET_ADMIN CAP_NET_RAW ").Replace(s)
	}
	return s
}

// wanted: config b has something for this carrier to do.
func (k touKind) wanted(b []byte) bool {
	var fc fileConfig
	return json.Unmarshal(b, &fc) == nil && lbOn(fc) && (fc.LB.UDPListen != nil && (!k.gre || fc.LB.UDPListen.GRE) ||
		fc.Mode == "dial" && slices.ContainsFunc(fc.LB.Iran, func(e lbIP) bool {
			if !k.gre {
				return e.Via == "udp" || e.Via == "auto"
			}
			a, err := netip.ParseAddr(e.IP)
			v6 := err != nil || !a.Unmap().Is4() // auto6 is no address
			return v6 == k.v6 && (e.Via == "gre" || e.Via == "auto" && viaAuto3 && (!v6 || viaGRE6))
		}))
}

// touRelease ends what `lb via` and `lb udp-listen` installed once the config
// in force (confirmed, or rolled back to) does not use it: the service no
// longer starts at boot, and stops now unless a carrier is still in its file
// (links over UDP whose users have not ended; it idles after them). Before the
// confirm nothing is taken away: the rollback needs it.
func touRelease(cfg string) {
	b, err := os.ReadFile(cfg)
	if err != nil || filepath.Dir(cfg) != "/etc/hs2" {
		return
	}
	for _, k := range touKinds {
		unit := k.unit(cfg)
		if k.wanted(b) || exec.Command("systemctl", "is-enabled", "-q", unit).Run() != nil {
			continue
		}
		args := []string{"disable", unit}
		if _, err := os.Stat(k.conf(cfg)); errors.Is(err, os.ErrNotExist) {
			args = []string{"disable", "--now", unit}
		}
		exec.Command("systemctl", args...).Run()
	}
}

// touSync fits the carrier's service to the config in force.
func touSync(ops sysOps, cfg string) {
	if _, real := ops.(realOps); !real {
		return
	}
	touUnit(cfg)
	touRelease(cfg)
}

// touUnit installs and starts the carrier's service for the tunnel of config
// cfg. It idles until hs2 writes paths for it, and a running one is not
// restarted.
func touUnit(cfg string) {
	b, err := os.ReadFile(cfg)
	if err != nil {
		return
	}
	for _, k := range touKinds {
		if k.wanted(b) { // else the last address went back to tcp: see touRelease
			k.install(cfg)
		}
	}
}

func (k touKind) install(cfg string) {
	name := strings.TrimSuffix(filepath.Base(cfg), ".json")
	exe, err := os.Executable()
	if err != nil || filepath.Dir(cfg) != "/etc/hs2" {
		conf := k.conf(cfg)
		fmt.Printf(tr("start the carrier yourself: hs2 tou run -watch -c %s\n", "حامل را خودتان اجرا کنید: hs2 tou run -watch -c %s\n"), conf)
		return
	}
	f := filepath.Join(systemdDir, k.name+"@.service")
	if old, _ := os.ReadFile(f); string(old) != k.text(exe) {
		if err := writeFileAtomicMode(f, []byte(k.text(exe)), 0o644); err != nil {
			fmt.Println("ERROR: " + err.Error())
			return
		}
		exec.Command("systemctl", "daemon-reload").Run()
	}
	if out, err := exec.Command("systemctl", "enable", "--now", k.unit(cfg)).CombinedOutput(); err != nil {
		fmt.Printf("ERROR: %s@%s: %v %s\n", k.name, name, err, out)
		return
	}
	fmt.Printf(tr("carrier service %s@%s is running\n", "سرویس حامل %s@%s در حال اجراست\n"), k.name, name)
}
