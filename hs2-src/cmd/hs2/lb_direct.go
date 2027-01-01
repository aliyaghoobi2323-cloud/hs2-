package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l689: the direction of each load-balancing address (engine/lb_direct.go).
//
// Iran's own list says it, per address (IPv4, IPv6 or auto6):
//
//	{"ip": "A", "weight": 50, "dir": "direct", "direct_host": "k.example.com"}
//
// dir is "reverse" (default), "direct", "auto" or "split" (each side sends on
// the connection the other one opened: engine/lb_split.go). All but reverse need the
// domain of the Kharej server (its A record for an IPv4 address, AAAA for an
// IPv6 one), optionally ":port" (default: the tunnel's port). Several, comma
// separated, when each Kharej address has a domain of its own: the paths to all
// of them are kept, each with its own TLS name.
//
// Kharej's lb section opens the listener they dial, with that domain's
// certificate:
//
//	"direct": {"cert_file": "...", "key_file": "...", "port": 2082}
//
// or with the REALITY front, which needs neither domain nor certificate
// (lb_directfront.go); direct_host is then an address, or absent.
//
// Both are read again on SIGHUP: no restart, no link closed.

type lbDirectListen struct {
	Port     int    `json:"port,omitempty"` // 0 = the tunnel's port
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
	// Front: reality instead of the certificate (lb_directfront.go)
	Front *tlscarrier.FrontProfile `json:"front,omitempty"`
}

func lbTunnelPort(fc fileConfig) int {
	_, p, _ := net.SplitHostPort(fc.Addr)
	n, _ := strconv.Atoi(p)
	return n
}

// directHostPort splits direct_host; the port defaults to the tunnel's.
func directHostPort(fc fileConfig, s string) (string, int, error) {
	h, err := parseDirectHost(fc, s)
	if err == nil && h.ip.IsValid() {
		return "", 0, fmt.Errorf("%q is an IP address: a domain is needed (the TLS name)", h.host)
	}
	return h.host, h.port, err
}

// parseDirectHost is directHostPort that takes an IP address too.
func parseDirectHost(fc fileConfig, s string) (directHost, error) {
	host, port, own := strings.TrimSpace(s), lbTunnelPort(fc), false
	if h, p, err := net.SplitHostPort(host); err == nil {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return directHost{}, fmt.Errorf("port %q is not 1..65535", p)
		}
		host, port, own = h, n, true
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return directHost{}, errors.New("a domain is needed")
	}
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if a.Zone() != "" || a.IsUnspecified() {
			return directHost{}, fmt.Errorf("%q is not a usable address", host)
		}
		return directHost{a.Unmap().String(), port, own, a.Unmap()}, nil
	}
	if len(host) > 253 || !strings.Contains(host, ".") {
		return directHost{}, fmt.Errorf("%q is not a domain", host)
	}
	for _, l := range strings.Split(host, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' || strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return directHost{}, fmt.Errorf("%q is not a domain", host)
		}
	}
	return directHost{host, port, own, netip.Addr{}}, nil
}

type directHost struct {
	host string
	port int
	own  bool       // the port was given with it
	ip   netip.Addr // it is an address: for a reality listener only
}

// directHosts is direct_host's comma-separated list, each checked. None: the
// addresses a reality listener is known by (lb_directfront.go).
func directHosts(fc fileConfig, s string) ([]directHost, error) {
	var out []directHost
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	for _, x := range strings.Split(s, ",") {
		h, err := parseDirectHost(fc, x)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	if len(out) > 8 {
		return nil, errors.New("more than 8 domains or addresses")
	}
	return out, nil
}

// validateLBDirect checks the directions of an lb section.
func validateLBDirect(fc fileConfig) error {
	for name, list := range map[string][]lbIP{"iran": fc.LB.Iran, "kharej": fc.LB.Kharej} {
		for _, e := range list {
			d, err := engine.NormDir(e.Dir)
			if err != nil {
				return fmt.Errorf(`"lb.%s": %s: %v`, name, e.IP, err)
			}
			if d == engine.DirReverse {
				continue
			}
			if name != "iran" || fc.Mode != "dial" {
				return fmt.Errorf(`"lb.%s": %s: "dir" is set on the Iran server, for its own addresses`, name, e.IP)
			}
			if !fc.Reverse {
				return fmt.Errorf(`"lb.iran": %s: "dir" is for a reverse tunnel (this one is direct on every path)`, e.IP)
			}
			if _, err := directHosts(fc, e.DirectHost); err != nil {
				return fmt.Errorf(`"lb.iran": %s: dir %q: "direct_host": %v`, e.IP, d, err)
			}
		}
	}
	if d := fc.LB.Direct; d != nil {
		if fc.Mode != "listen" || !fc.Reverse {
			return errors.New(`"lb.direct" is the Kharej server's listener for direct paths of a reverse tunnel`)
		}
		if err := validateDirectListen(d); err != nil {
			return err
		}
	}
	return nil
}

// ---- Iran: the parked dials --------------------------------------------------

type directResolver struct {
	mu   sync.Mutex
	m    map[string]*directAnswer
	look func(ctx context.Context, host string) ([]netip.Addr, error)
	logf func(string, ...any)
}

type directAnswer struct {
	ips  []netip.Addr
	at   time.Time
	busy bool
}

const directDNSEvery = time.Minute

// get returns the last known addresses and refreshes them in the background;
// a failed lookup keeps the old ones.
func (r *directResolver) get(host string) []netip.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.m[host]
	if a == nil {
		a = &directAnswer{}
		r.m[host] = a
	}
	if !a.busy && time.Since(a.at) >= directDNSEvery {
		a.busy = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			ips, err := r.look(ctx, host)
			r.mu.Lock()
			defer r.mu.Unlock()
			a.busy, a.at = false, time.Now()
			if err != nil || len(ips) == 0 {
				r.logf("lb direct: %s does not resolve: %v (keeping %v)", host, err, a.ips)
				if len(a.ips) == 0 {
					a.at = a.at.Add(10*time.Second - directDNSEvery) // soon again
				}
				return
			}
			a.ips = ips
		}()
	}
	return a.ips
}

// directTargets is the parked connections the lb section asks for now.
func directTargets(fc fileConfig, r *directResolver) []engine.DirectTarget {
	if !lbOn(fc) {
		return nil
	}
	var out []engine.DirectTarget
	say := knownReality(fc) // lb_directfront.go
	for _, e := range fc.LB.Iran {
		d, err := engine.NormDir(e.Dir)
		src, perr := netip.ParseAddr(e.IP) // an auto6 entry holds its current address here
		if err != nil || d == engine.DirReverse || perr != nil {
			continue
		}
		hosts, err := directHosts(fc, e.DirectHost)
		if err != nil {
			continue
		}
		src = src.Unmap()
		seen := map[netip.Addr]bool{}
		if say != nil {
			add := func(ip netip.Addr, port int) {
				if ip.Is4() != src.Is4() || seen[ip] || len(seen) >= directRealityIPs {
					return
				}
				seen[ip] = true
				engine.NoteDirectPort(port)
				out = append(out, engine.DirectTarget{Local: src.String(), Addr: netip.AddrPortFrom(ip, uint16(port)).String(), Host: say.Front.ServerNames[0], Front: say.Front, Auto: d == engine.DirAuto, Split: d == engine.DirSplit})
			}
			for _, h := range hosts {
				port, ips := say.Port, []netip.Addr{h.ip}
				if h.own {
					port = h.port
				}
				if !h.ip.IsValid() {
					ips = r.get(h.host)
				}
				for _, ip := range ips {
					add(ip.Unmap(), port)
				}
			}
			if len(hosts) == 0 {
				for _, s := range say.IPs {
					if ip, err := netip.ParseAddr(s); err == nil {
						add(ip, say.Port)
					}
				}
			}
			continue
		}
		for _, h := range hosts {
			if h.ip.IsValid() { // no TLS name for a certificate: directWhy says so
				continue
			}
			engine.NoteDirectPort(h.port)
			for _, ip := range r.get(h.host) {
				ip = ip.Unmap()
				if ip.Is4() != src.Is4() || seen[ip] || len(seen) >= 4 {
					continue
				}
				seen[ip] = true
				out = append(out, engine.DirectTarget{Local: src.String(), Addr: netip.AddrPortFrom(ip, uint16(h.port)).String(), Host: h.host, Auto: d == engine.DirAuto, Split: d == engine.DirSplit})
			}
		}
	}
	return out
}

func newDirectKeeper(fc fileConfig, key []byte, logf func(string, ...any)) *engine.DirectKeeper {
	r := &directResolver{m: map[string]*directAnswer{}, logf: logf, look: func(ctx context.Context, h string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	}}
	k := &engine.DirectKeeper{
		Log: logf,
		Targets: func() []engine.DirectTarget {
			now := lbCur(fc)
			return curTou.Load().fallTargets(now, r, directTargets(now, r)) // lb_dirfall.go
		},
		Dial: func(ctx context.Context, t engine.DirectTarget) (*tlscarrier.Carrier, error) {
			c, err := tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: t.Addr, SNI: t.Host, BindIP: t.Local, Key: key, Tight: t.Split, Profile: t.Front})
			if err != nil && ctx.Err() == nil {
				curTou.Load().askDirect(time.Now())
			}
			return c, err
		},
	}
	curKeeper.Store(k)
	return k
}

// ---- Kharej: the listener and the choice per dial ------------------------------

// directExit runs the direct listener while the lb section has one.
type directExit struct {
	mu   sync.Mutex
	hub  *engine.DirectHub
	told string    // "domain:port" of the listener (lb_dirfall.go)
	used bool      // run loop only
	born time.Time // run loop only: when the listener started

	saved   string // run loop only: what the file holds
	savedAt time.Time
}

// The directions of the auto paths go to the next process in a file beside the
// status file: written on a change and every 30 s, believed for two minutes.
type dirsFile struct {
	At   int64           `json:"at"`
	Dirs map[string]bool `json:"direct"`
	// Wish: the paths Iran wants split or direct (engine/lb_hand103.go)
	Wish map[string]string `json:"wish,omitempty"`
}

const dirsFresh = 2 * time.Minute

func dirsPath() string {
	if configPath == "" {
		return ""
	}
	return strings.TrimSuffix(statusPath(configPath), ".status.json") + ".dirs.json"
}

func (x *directExit) saveDirs(d map[string]bool, w map[string]string, now time.Time) {
	f := dirsPath()
	js, err := json.Marshal(dirsFile{0, d, w})
	if len(d)+len(w) == 0 && x.saved == "" {
		return
	}
	if f == "" || err != nil || string(js) == x.saved && now.Sub(x.savedAt) < 30*time.Second {
		return
	}
	x.saved, x.savedAt = string(js), now
	if b, err := json.Marshal(dirsFile{now.Unix(), d, w}); err == nil && os.WriteFile(f+".tmp", b, 0o600) == nil {
		os.Rename(f+".tmp", f)
	}
}

func loadDirs(now time.Time) (map[string]bool, map[string]string) {
	f := dirsPath()
	if f == "" {
		return nil, nil
	}
	var d dirsFile
	b, err := os.ReadFile(f)
	if err != nil || json.Unmarshal(b, &d) != nil || now.Unix()-d.At > int64(dirsFresh/time.Second) || d.At > now.Unix()+5 {
		return nil, nil
	}
	return d.Dirs, d.Wish
}

// curDirect is the exit's (lb_tou.go passes Iran's counts to it).
var curDirect atomic.Pointer[directExit]

func (x *directExit) get() *engine.DirectHub {
	if x == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.hub
}

// turn moves idle links to the direction their path wants (one every 2 s).
func (x *directExit) turn(lb *engine.LB, logf func(string, ...any)) {
	if x.get() == nil && !x.used {
		return
	}
	x.used = true // after the listener is turned off, the direct links go too
	x.get().SetUDP(lb.CarrierPaths())
	if hub := x.get(); hub.Scored() {
		hub.Count(lb.LinkCounts())
	}
	if hub := x.get(); hub != nil {
		x.saveDirs(hub.Directions(), hub.Wishes(), time.Now())
	}
	if n := lb.TurnLinksOK(func(p engine.LBPath) (bool, bool) {
		hub := x.get()
		if hub == nil {
			return false, true
		}
		if x.unheard(hub, p) {
			return false, false
		}
		if s, _ := hub.SplitWish(p.Local, p.Remote); s {
			return false, false
		}
		return hub.Turn(p.Local, p.Remote, lb.PathCut(p))
	}); n != "" {
		if hub := x.get(); hub != nil {
			hub.Turned(pathCut(n))
		}
		logf("lb direct: path %s: an idle link closed to come back in the path's direction", n)
	} else if hub := x.get(); hub.Scored() && hub.Lacks() {
		lb.SpareLinks(1)
	}
	if n := lb.TurnSplit(func(p engine.LBPath) (bool, bool) {
		hub := x.get()
		s, _ := hub.SplitWish(p.Local, p.Remote)
		return s, !x.unheard(hub, p)
	}); n != "" {
		logf("lb direct: path %s: an idle link closed to come back as the path is set (split or not)", n)
	}
}

// unheard: the listener has just (re)started, with another front or port say,
// and Iran has parked nothing on this path yet. Its links stay as they are
// until it had the time to.
func (x *directExit) unheard(hub *engine.DirectHub, p engine.LBPath) bool {
	return hub != nil && time.Since(x.born) < directRelearn && hub.Wish(p.Local, p.Remote) == ""
}

const directRelearn = 30 * time.Second

func (x *directExit) run(ctx context.Context, fc fileConfig, lb *engine.LB, key []byte, logf func(string, ...any)) {
	var cur lbDirectListen
	stop := func() {}
	defer func() { stop() }()
	var lastErr string
	var next time.Time
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		var want lbDirectListen
		if now := lbCur(fc); lbOn(now) && now.LB.Direct != nil {
			want = *now.LB.Direct
			if want.Port == 0 {
				want.Port = lbTunnelPort(now)
			}
		}
		if engine.ZDUDraining() {
			return // Serve closed the listener; the new process has its own
		}
		if !reflect.DeepEqual(want, cur) && !time.Now().Before(next) {
			stop()
			stop = func() {}
			x.mu.Lock()
			x.hub, x.told = nil, ""
			x.mu.Unlock()
			cur = lbDirectListen{}
			if want.Port != 0 {
				hub, told, cancel, err := startDirect(ctx, fc, want, key, logf)
				if err != nil {
					if err.Error() != lastErr {
						lastErr = err.Error()
						logf("lb direct: listener on port %d: %v (tried again every 5s; every path stays reverse)", want.Port, err)
					}
					next = time.Now().Add(5 * time.Second)
				} else {
					lastErr = ""
					cur, stop = want, cancel
					x.born = time.Now()
					x.mu.Lock()
					x.hub, x.told = hub, told
					x.mu.Unlock()
					with := "certificate"
					if want.reality() {
						with = "REALITY front, site " + want.Front.Target
					}
					logf("lb direct: listening on port %d for the paths Iran dials (%s)", want.Port, with)
				}
			}
		}
		x.turn(lb, logf)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func startDirect(ctx context.Context, fc fileConfig, d lbDirectListen, key []byte, logf func(string, ...any)) (*engine.DirectHub, string, func(), error) {
	if d.reality() {
		srv, err := directRealityAcceptor(fc, d, key, logf)
		if err != nil {
			return nil, "", nil, err
		}
		hub, c, stop, err := listenDirect(ctx, d, logf)
		if err != nil {
			return nil, "", nil, err
		}
		srv.StartSizeMirror(c, 0, logf)
		hub.serve(srv)
		return hub.DirectHub, directPortText(d.Port), stop, nil
	}
	cert, err := newCertReloader(d.CertFile, d.KeyFile)
	if err != nil {
		return nil, "", nil, fmt.Errorf("certificate: %w", err)
	}
	seed := fc.CoverSeed
	if seed == "" { // an exit has no cover seed of its own: a stable one per tunnel
		h := sha256.Sum256(append([]byte("hs2 direct cover "), key...))
		seed = hex.EncodeToString(h[:16])
	}
	backend, err := startBuiltinBackendLabel(seed, "direct")
	if err != nil {
		return nil, "", nil, fmt.Errorf("cover site: %w", err)
	}
	hub, _, stop, err := listenDirect(ctx, d, logf)
	if err != nil {
		return nil, "", nil, err
	}
	srv := &tlscarrier.Server{SharedKey: key, GetCertificate: cert.getCertificate, BackendAddr: backend, Logf: logf}
	hub.serve(srv)
	return hub.DirectHub, fallTold(cert, d.Port), stop, nil
}

type directHub struct {
	*engine.DirectHub
	serve func(tlscarrier.Acceptor)
}

// listenDirect opens the port; serve starts taking connections.
func listenDirect(ctx context.Context, d lbDirectListen, logf func(string, ...any)) (directHub, context.Context, func(), error) {
	ln, err := engine.ListenLink(":" + strconv.Itoa(d.Port))
	if err != nil {
		return directHub{}, nil, nil, err
	}
	engine.NoteDirectPort(d.Port)
	c, cancel := context.WithCancel(ctx)
	hub := engine.NewDirectHub(logf)
	dirs, wishes := loadDirs(time.Now())
	hub.Restore(dirs)
	hub.RestoreWishes(wishes)
	return directHub{hub, func(a tlscarrier.Acceptor) { go hub.Serve(c, ln, a) }}, c, func() { cancel(); ln.Close(); hub.Close() }, nil
}

// dialPath wraps the reverse dial of a path with the direct one, and the split
// one: half is the dial of Kharej's own half, for the pair id.
func (x *directExit) dialPath(ctx context.Context, lb *engine.LB, rev func(engine.LBPath, bool) (*tlscarrier.Carrier, error), half func(p engine.LBPath, scout bool, id []byte) (*tlscarrier.Carrier, error)) func(engine.LBPath, bool) (*tlscarrier.Carrier, error) {
	curDirect.Store(x)
	return func(p engine.LBPath, scout bool) (*tlscarrier.Carrier, error) {
		hub := x.get()
		if hub == nil {
			return rev(p, scout)
		}
		split := func() (*tlscarrier.Carrier, error) {
			wait := 4 * time.Second
			if scout {
				wait = 2 * time.Second
			}
			return hub.DialSplit(ctx, p.Local, p.Remote, wait, func(from string, id []byte) (*tlscarrier.Carrier, error) {
				p.Local = from
				return half(p, scout, id)
			})
		}
		if hub.Split(p.Local, p.Remote) {
			return split()
		}
		direct := func() (*tlscarrier.Carrier, error) {
			wait := 4 * time.Second
			if scout {
				wait = 2 * time.Second
			}
			c, err := hub.Take(ctx, p.Local, p.Remote, wait)
			if err != nil {
				hub.Failed(p.Local, p.Remote, true)
			}
			return c, err
		}
		if hub.Use(p.Local, p.Remote, lb.PathCut(p)) {
			return direct()
		}
		c, err := x.fallRev(hub, p, func() (*tlscarrier.Carrier, error) { return rev(p, scout) })
		if c == nil && err == nil {
			if hub.Split(p.Local, p.Remote) {
				return split()
			}
			return direct()
		}
		if err != nil {
			hub.Failed(p.Local, p.Remote, false)
		}
		return c, err
	}
}

// ---- status -------------------------------------------------------------------

// lbDirSet is the configured direction of a row, on either side: Iran reads
// its lb list, Kharej what Iran wished for.
func lbDirSet(fc fileConfig, x *directExit) func(local, remote string) string {
	return func(local, remote string) string {
		if fc.Mode == "dial" {
			now := lbCur(fc)
			if !lbOn(now) {
				return ""
			}
			ip := net.ParseIP(local)
			for _, e := range now.LB.Iran {
				if o := net.ParseIP(e.IP); o != nil && ip != nil && o.Equal(ip) {
					d, _ := engine.NormDir(e.Dir)
					return d
				}
			}
			return engine.DirReverse
		}
		if x != nil {
			if hub := x.get(); hub != nil {
				if w := hub.Wish(local, remote); w != "" {
					return w
				}
			}
		}
		return engine.DirReverse
	}
}

// lbDirText is a row's direction in words: what is set and, when the live
// links differ from it, what runs.
func lbDirText(p engine.LBPathView) string {
	n := func(d string) string {
		switch d {
		case engine.DirDirect:
			return tr("direct", "دایرکت")
		case engine.DirAuto:
			return tr("auto", "خودکار")
		case engine.DirSplit:
			return tr("split", "دوتکه")
		}
		return tr("reverse", "ریورس")
	}
	live := engine.DirReverse
	if p.Direct > 0 {
		live = engine.DirDirect
	}
	if p.Split > 0 {
		live = engine.DirSplit
	}
	if p.Dir == "" { // an older status file, or a link pool without directions
		if p.Direct == 0 && p.Split == 0 {
			return "-"
		}
		return n(live)
	}
	switch {
	case p.Links == 0:
		return n(p.Dir)
	case p.Split > 0 && p.Split < p.Links:
		return fmt.Sprintf("%s (%s %d/%d)", n(p.Dir), n(engine.DirSplit), p.Split, p.Links)
	case p.Direct > 0 && p.Direct < p.Links:
		return fmt.Sprintf("%s (%s %d/%d)", n(p.Dir), n(engine.DirDirect), p.Direct, p.Links)
	case p.Dir != live:
		return n(p.Dir) + " (" + n(live) + ")"
	}
	return n(p.Dir)
}

// setDirIP: `hs2 lb dir` on this side's list. host "" keeps the address's
// domain, else the one another address uses. reality: the Kharej listener is
// known to have that front, so no domain is needed.
func setDirIP(fc fileConfig, l []lbIP, ip, dir, host string, reality ...bool) ([]lbIP, error) {
	d, err := engine.NormDir(dir)
	if err != nil {
		return nil, err
	}
	key := lbEntryKey(ip)
	at := -1
	other := ""
	for i, e := range l {
		if lbEntryKey(e.IP) == key {
			at = i
		}
		if other == "" {
			other = e.DirectHost
		}
	}
	if at < 0 {
		return nil, fmt.Errorf(tr("%s is not in the list", "%s در فهرست نیست"), ip)
	}
	if d == engine.DirReverse {
		l[at].Dir = "" // the domain stays for the next time
		return l, nil
	}
	for _, h := range []string{l[at].DirectHost, other} {
		if host == "" {
			host = h
		}
	}
	hosts, err := directHosts(fc, host)
	if known := len(reality) > 0 && reality[0]; err == nil && !known {
		if len(hosts) == 0 {
			err = errors.New("none is set, and no REALITY direct listener of the Kharej server is known here (there: hs2 lb direct-listen --front reality --site HOST)")
		}
		for _, h := range hosts {
			if h.ip.IsValid() {
				err = fmt.Errorf("%s is an IP address, which needs the REALITY front there (hs2 lb direct-listen --front reality --site HOST); this side has not heard of it yet", h.host)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf(tr("this direction needs the Kharej server's domain (--host): %v", "این جهت دامنهٔ سرور خارج را لازم دارد (--host): %v"), err)
	}
	l[at].Dir, l[at].DirectHost = d, strings.TrimSpace(host)
	return l, nil
}

// dirStatusNow is what decides the dir=auto paths, "local>remote" -> text; on
// Iran as Kharej told it.
func dirStatusNow(fc fileConfig) map[string]string {
	if x := curDirect.Load(); x != nil {
		out := map[string]string{}
		for k, v := range x.get().Infos() {
			i, e := pathCut(k)
			out[e+">"+i] = v
		}
		for k, v := range curTou.Load().fallTexts() {
			i, e := pathCut(k)
			out[e+">"+i] = joinText(v, out[e+">"+i])
		}
		return out
	}
	m := curTou.Load()
	if m == nil {
		return nil
	}
	return m.dirsNow(fc) // lb_menuopen.go
}
