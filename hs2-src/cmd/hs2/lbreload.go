package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// Multipath LB, stage 6: the listening side announces its own addresses
// (engine/lb_advert.go) and SIGHUP reloads the lb section without a restart.
//
//   - Listening side: listens on its own list and announces it; a reload adds
//     a listener for a new address, closes the one of a removed address (its
//     established links are not touched) and re-announces.
//   - Dialing side: its remote addresses come from the peer's announcement
//     when there is one (else its local list, stage 5); its source addresses
//     always from its local list. A reload (or a new announcement) replaces
//     the paths in place: no link is closed — the idle-link rebalance and the
//     normal growth/replacement move the shares.
//
// Only the lb section is taken from the file on a reload; turning lb on or
// off, or changing anything else, still needs a restart.

// lbRuntime is the running tunnel's lb state (one tunnel per process).
type lbRuntime struct {
	mu       sync.Mutex
	fc       fileConfig
	lb       *engine.LB         // dialing side
	ln       engine.ListenerSet // listening side
	adv      *engine.LBAdvert
	peer     []engine.LBAdvertIP // the peer's latest valid list (dialing side)
	loadedAt time.Time
	note     string // the local remote list differs from the announced one
	logf     func(string, ...any)
	// remembered fronts (dialing side, frontcache.go): the last announced
	// public profiles, used until the first announcement of this run.
	frontsPath string
	fronts     map[string]*tlscarrier.FrontProfile
	// targetNames (rel47): the reality server_names of the peer's fronts
	// (the announcement, else the remembered ones), for the plain tls paths'
	// certificate check (tlscarrier.DialPath.PeerTargetNames). Read lock-free.
	targetNames atomic.Pointer[[]string]
	// b333 (lbauto6.go): the lb section as written (with its auto6 specs;
	// nil = none), the specs' current addresses and the last auto6 line.
	raw        *lbConfig
	auto       map[string]string
	autoLogAt  time.Time
	autoNote   string // which interface the specs use and why (logged when it changes)
	autoNoteAt time.Time
	retrying   bool       // zdu391: a failed-listen retry runs (retryListenLocked)
	l90        peerMemory // the remembered address list (peerlist_l90.go)
}

var (
	lbRunMu sync.Mutex
	lbRun   *lbRuntime
)

func curLB() *lbRuntime {
	lbRunMu.Lock()
	defer lbRunMu.Unlock()
	return lbRun
}

// lbCur is the lb config in effect now (the reloaded one), for lookups made
// at dial time such as a path's SNI.
func lbCur(fc fileConfig) fileConfig {
	if rt := curLB(); rt != nil {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.fc
	}
	return fc
}

// lbOwnAdvert is the listening side's own list as announced: every address
// with its weight, the primary included. nil on the dialing side.
//
// A wildcard listen (addr 0.0.0.0:P / [::]:P / :P, what `hs2 tunnel create`
// writes) has no exact primary: it announces its explicit lb list instead
// (lbWildcardAdvert), so the per-IP fronts still reach the dialer. nil only
// when that list is empty (the peer keeps its local list, as before).
func lbOwnAdvert(fc fileConfig) []engine.LBAdvertIP {
	if !lbOn(fc) || dialing(fc) {
		return nil
	}
	local, _, lp, _ := lbLists(fc)
	var ips []string
	var w []int
	var err error
	// b333: an auto6 entry with no address now is not announced; the others
	// share its weight (scaled to 100).
	var kept []lbIP
	for _, e := range local {
		if !lbAutoUnresolved(e) {
			kept = append(kept, e)
		}
	}
	dropped := len(kept) != len(local)
	local = kept
	if lp == "" {
		ips, w, err = lbWildcardAdvert(local)
	} else if dropped {
		ips, w, err = lbSideWeights("local", local, lp, false)
		if err == nil {
			ips, w = scaleTo100(ips, w)
		}
	} else {
		ips, w, err = lbSideWeights("local", local, lp, true)
	}
	if err != nil || len(ips) == 0 {
		return nil
	}
	out := make([]engine.LBAdvertIP, 0, len(ips))
	for i, ip := range ips {
		out = append(out, engine.LBAdvertIP{IP: ip, Weight: w[i], Front: lbAnnouncedFront(local, ip)})
	}
	if engine.ValidateLBAdvert(out) != nil {
		return nil
	}
	return out
}

// lbWildcardAdvert is the announced list of a wildcard listener: exactly its
// explicit lb list (every listed IP is reachable through the wildcard). The
// weights are announced as written when they sum to 100 (what `hs2 lb
// add-ip` writes); otherwise they are scaled to 100 (largest remainder; all
// zero = equal shares), since an announcement must sum to 100.
func lbWildcardAdvert(list []lbIP) ([]string, []int, error) {
	ips, w, err := lbSideWeights("local", list, "", false)
	if err != nil {
		return nil, nil, err
	}
	oi, ow := scaleTo100(ips, w) // drops the unlisted wildcard member ""
	return oi, ow, nil
}

// scaleTo100 drops the unlisted member "" and scales the weights to sum to
// 100 (largest remainder; all zero = equal shares).
func scaleTo100(ips []string, w []int) ([]string, []int) {
	var oi []string
	var ow []int
	sum := 0
	for i, ip := range ips {
		if ip == "" {
			continue
		}
		oi, ow = append(oi, ip), append(ow, w[i])
		sum += w[i]
	}
	if len(oi) == 0 || sum == 100 {
		return oi, ow
	}
	if sum == 0 {
		for i := range ow {
			ow[i] = 1
		}
		sum = len(ow)
	}
	type rem struct{ i, r int }
	var rs []rem
	tot := 0
	for i, x := range ow {
		ow[i] = x * 100 / sum
		rs = append(rs, rem{i, x * 100 % sum})
		tot += ow[i]
	}
	sort.SliceStable(rs, func(a, b int) bool { return rs[a].r > rs[b].r })
	for k := 0; tot < 100; k++ {
		ow[rs[k%len(rs)].i]++
		tot++
	}
	return oi, ow
}

// lbPathsAdvert builds the dialing side's paths with the remote addresses
// from adv (nil: the local list). The remote primary (addr) always stays: if
// adv lacks it, it joins with an equal share.
func lbPathsAdvert(fc fileConfig, adv []engine.LBAdvertIP) ([]engine.LBPath, error) {
	if adv == nil {
		ps, err := lbPaths(fc)
		for i := range ps {
			ps[i].Source = "local"
		}
		return ps, err
	}
	if err := engine.ValidateLBAdvert(adv); err != nil {
		return nil, err
	}
	local, remote, lp, rp := lbLists(fc)
	_, port, err := net.SplitHostPort(fc.Addr)
	if err != nil {
		return nil, fmt.Errorf("addr %q: %v", fc.Addr, err)
	}
	lips, lw, err := lbSideWeights("local", local, lp, true)
	if err != nil {
		return nil, err
	}
	var rl []lbIP
	listed := false
	for _, a := range adv {
		e := lbIP{IP: a.IP, Weight: a.Weight, Front: a.Front}
		for _, x := range remote { // keep this side's per-address sni
			if ip := net.ParseIP(x.IP); ip != nil && ip.String() == a.IP {
				e.SNI = x.SNI
				// Precedence (phase 3): this side's explicit front > the
				// announced one > (later, pathFront) the tunnel's.
				if !x.Front.IsDefault() {
					e.Front = x.Front
				}
			}
		}
		if a.IP == rp {
			listed = true
		}
		rl = append(rl, e)
	}
	rips, rw, err := lbSideWeights("remote", rl, rp, listed)
	if err != nil {
		return nil, err
	}
	var out []engine.LBPath
	pw := lbPairWeights(lips, lw, rips, rw, fc.Mode == "dial") // HS2_L508_V6SHARE (lb_l508_v6share.go)
	for i, l := range lips {
		for j, r := range rips {
			if r == "" || !lbSameFamily(l, r) {
				continue
			}
			src := "advert"
			if r == rp && !listed {
				src = "local"
			}
			out = append(out, engine.LBPath{Local: l, Remote: r, Addr: net.JoinHostPort(r, port),
				Weight: pw[i][j], Primary: l == lp && r == rp, Source: src, Front: lbFrontOf(rl, r)})
		}
	}
	return out, nil
}

// lbAdvertNote compares this side's local remote list with the announced one;
// "" when the local list is empty or the same.
func lbAdvertNote(fc fileConfig, adv []engine.LBAdvertIP) string {
	_, remote, _, rp := lbLists(fc)
	if len(remote) == 0 || adv == nil {
		return ""
	}
	ips, w, err := lbSideWeights("remote", remote, rp, false)
	if err != nil {
		return ""
	}
	a := map[string]int{}
	for i, ip := range ips {
		if ip != "" {
			a[ip] = w[i]
		}
	}
	b := map[string]int{}
	for _, e := range adv {
		b[e.IP] = e.Weight
	}
	if reflect.DeepEqual(a, b) {
		return ""
	}
	fmtl := func(m map[string]int) string {
		var s []string
		for k, v := range m {
			s = append(s, fmt.Sprintf("%s %d", k, v))
		}
		sort.Strings(s)
		return strings.Join(s, ", ")
	}
	return fmt.Sprintf("the other server announces its addresses as [%s]; this config lists [%s] — the announcement is used (this side's list for the other server is ignored)", fmtl(b), fmtl(a))
}

// setupLB registers the running tunnel's lb parts and returns its advert.
// lb: the dialing side's balancer (nil on the listening side); ln: the
// listening side's listener (nil on the dialing side).
func setupLB(fc fileConfig, lb *engine.LB, ln net.Listener, logf func(string, ...any)) *engine.LBAdvert {
	if !lbOn(fc) {
		return nil
	}
	rt := &lbRuntime{fc: fc, lb: lb, loadedAt: time.Now(), logf: logf}
	if s, ok := ln.(engine.ListenerSet); ok {
		rt.ln = s
	}
	var onPeer func([]engine.LBAdvertIP)
	if lb != nil {
		onPeer = rt.applyAdvert
	}
	rt.adv = engine.NewLBAdvert(lbOwnAdvert(fc), onPeer, logf)
	if lb != nil {
		rt.startPeerMemory()
	}
	lbAutoMu.Lock()
	if lbAutoStartRaw != nil {
		rt.raw, rt.auto, rt.autoLogAt = lbAutoStartRaw, lbAutoStartRes, time.Now()
		rt.autoNote, rt.autoNoteAt = lbAutoStartNote, time.Now()
		if auto6Loop {
			go rt.runAuto6(nil)
		}
	}
	lbAutoMu.Unlock()
	if lb != nil {
		rt.frontsPath = peerFrontsPath(configPath)
		rt.loadFrontsLocked("start")
	}
	lbRunMu.Lock()
	lbRun = rt
	lbRunMu.Unlock()
	return rt.adv
}

// applyAdvert takes the peer's new list (dialing side).
func (rt *lbRuntime) applyAdvert(adv []engine.LBAdvertIP) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.peer = append([]engine.LBAdvertIP(nil), adv...)
	rt.rememberLocked()
	rt.rebuildLocked("the other server's announcement")
	rt.setTargetNames(advertFronts(adv))
	if m := advertFronts(adv); !frontsEqual(m, rt.fronts) {
		if err := savePeerFronts(rt.frontsPath, lbPeerKey(rt.fc), "announcement", m); err != nil {
			rt.logf("front: could not remember the announced fronts in %s: %v (a restart before the next announcement may not reach a pure reality IP)", rt.frontsPath, err)
		} else {
			rt.fronts = m
			if rt.frontsPath != "" {
				rt.logf("front: remembered %d announced front(s) in %s (used at the next start until the announcement arrives)", len(m), rt.frontsPath)
			}
		}
	}
}

// loadFrontsLocked reads the remembered fronts and, while no announcement has
// arrived yet, puts them on the paths.
func (rt *lbRuntime) loadFrontsLocked(why string) {
	m, err := loadPeerFronts(rt.frontsPath, lbPeerKey(rt.fc))
	if err != nil {
		rt.logf("front: remembered fronts: %v", err)
	}
	prev := rt.fronts
	rt.fronts = m
	if rt.peer == nil {
		rt.setTargetNames(m)
	}
	if rt.peer == nil && !frontsEqual(m, prev) {
		rt.rebuildLocked("remembered fronts (" + why + ")")
	}
}

// rebuildLocked recomputes the dialing side's paths from the current config
// and announcement, and swaps them in without touching a link.
func (rt *lbRuntime) rebuildLocked(why string) {
	if rt.lb == nil {
		return
	}
	paths, err := lbPathsAdvert(rt.fc, rt.peer)
	if rt.peer == nil && rt.l90.list != nil { // HS2_L90_PEERLIST: no announcement yet this run
		if ps, e := rt.l90.list.paths(rt.fc, rt.fronts); e == nil {
			paths, err = ps, nil
		}
	}
	if err != nil && rt.peer != nil {
		rt.logf("lb: the other server's address list does not fit this config (%v) — using the local list", err)
		paths, err = lbPathsAdvert(rt.fc, nil)
	}
	if err != nil {
		rt.logf("lb: %s: %v — keeping the current paths", why, err)
		return
	}
	if rt.peer == nil && len(rt.fronts) > 0 { // no announcement yet this run
		if n := overlayPeerFronts(paths, rt.fronts); n > 0 {
			rt.logf("front: %d path(s) dial the remembered front (reality first, tls fallback) until the announcement arrives", n)
		}
	}
	if err := rt.lb.SetPaths(paths); err != nil {
		rt.logf("lb: %s: %v — keeping the current paths", why, err)
		return
	}
	rt.lb.SetAuto(lbModeName(rt.fc) == "auto")
	if n := lbAdvertNote(rt.fc, rt.peer); n != rt.note {
		rt.note = n
		if n != "" {
			rt.logf("lb: warning: %s", n)
		}
	}
	rt.logf("lb: paths updated (%s), no link closed: %s", why, lbSummary(paths))
}

// reloadLB re-reads the lb section of the config file (SIGHUP).
func reloadLB(why string) {
	rt := curLB()
	if rt == nil || configPath == "" {
		return
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		rt.logf("lb: reload (%s): %v", why, err)
		return
	}
	var nf fileConfig
	if err := json.Unmarshal(raw, &nf); err != nil {
		rt.logf("lb: reload (%s): config: %v — keeping the current lb settings", why, err)
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.lb != nil && rt.peer == nil { // hs2 reality pin while waiting
		old := rt.fronts
		if m, _ := loadPeerFronts(rt.frontsPath, lbPeerKey(rt.fc)); !frontsEqual(m, old) {
			rt.loadFrontsLocked("reload, " + why)
		}
	}
	if !lbOn(nf) {
		rt.logf("lb: reload (%s): lb is off in the file — turning it off needs a restart; keeping the current paths", why)
		return
	}
	next := rt.fc
	next.LB = nf.LB
	if err := validateLB(next); err != nil {
		rt.logf("lb: reload (%s): %v — keeping the current lb settings", why, err)
		return
	}
	cur := rt.fc.LB
	if rt.raw != nil {
		cur = rt.raw
	}
	if reflect.DeepEqual(next.LB, cur) {
		rt.logf("lb: reload (%s): lb section unchanged", why)
		rt.loadedAt = time.Now()
		if rt.ln != nil && lbListenRetryOn() {
			rt.syncListenersLocked() // zdu391: retry a listen that failed before
		}
		return
	}
	// b333: resolve the auto6 specs of the new section (lbauto6.go)
	rawLB := next.LB
	if len(lbLocalAutos(next)) > 0 {
		res, note, err := resolveAutosNote(next, rt.auto)
		if err != nil {
			rt.logf("lb: auto6: cannot read this server's IPv6 addresses: %v", err)
		}
		startRes := rt.raw == nil
		rt.raw, rt.auto, rt.autoNote, rt.autoNoteAt = rawLB, res, note, time.Now()
		next = applyAutos(next, res)
		rt.logf("lb: auto6 (reload): %s (%s)", auto6Words(res), note)
		if startRes && auto6Loop {
			go rt.runAuto6(nil)
		}
	} else {
		rt.raw, rt.auto = nil, nil
	}
	rt.fc = next
	rt.loadedAt = time.Now()
	rt.rebuildLocked("reload, " + why)
	if rt.ln != nil {
		if rt.syncListenersLocked() > 0 && lbListenRetryOn() {
			rt.retryListenLocked()
		}
	}
	if m := curFrontMux.Load(); m != nil { // per-IP fronts: new links only
		m.rebuild(next)
	}
	if rt.adv != nil {
		rt.adv.SetMine(lbOwnAdvert(next))
	}
}

// zdu391 (lab1): a reload that reaches the new process during the ZDU
// probation (MAINPID is the new process from GO on) cannot bind an address
// the old process still holds (it drops its link listener copies only at the
// commit): "bind: address already in use", and the next reload said "lb
// section unchanged" and never retried, so the address stayed unlistened
// until a restart. Key on only: a failed listen is retried every
// lbListenRetryEvery (lbListenRetryN times, past the probation and the
// commit), and an unchanged reload retries the missing ones too.
var (
	lbListenRetryOn    = engine.ZDUEnabled
	lbListenRetryEvery = 10 * time.Second
	lbListenRetryN     = 18
)

// retryListenLocked starts (once) the bounded retry of failed listens.
func (rt *lbRuntime) retryListenLocked() {
	if rt.retrying {
		return
	}
	rt.retrying = true
	// gate fix: the goroutine works on a copy (a reload's caller sets the
	// knobs; the goroutine outlives it)
	n, every := lbListenRetryN, lbListenRetryEvery
	go func() {
		for i := 0; i < n; i++ {
			time.Sleep(every)
			rt.mu.Lock()
			n := rt.syncListenersLocked()
			rt.mu.Unlock()
			if n == 0 {
				break
			}
		}
		rt.mu.Lock()
		rt.retrying = false
		rt.mu.Unlock()
	}()
}

// syncListenersLocked opens a listener for every address added to this
// side's list and closes the one of every address removed (never addr's).
// It returns how many listens failed.
func (rt *lbRuntime) syncListenersLocked() (failed int) {
	want := map[string]bool{}
	for _, ip := range lbListenIPs(rt.fc) {
		want[ip] = true
	}
	for _, ip := range touInnerListen(rt.fc) { // lb_tou.go, which opens them itself
		if !want[ip] && !slices.Contains(rt.ln.ListenIPs(), ip) {
			continue
		}
		want[ip] = true
	}
	host, port, _ := net.SplitHostPort(rt.fc.Addr)
	prim := ""
	if ip := net.ParseIP(host); ip != nil {
		prim = ip.String()
	}
	unspec := func(s string) bool {
		p := net.ParseIP(s)
		return s == "" || (p != nil && p.IsUnspecified())
	}
	have := map[string]bool{}
	for _, ip := range rt.ln.ListenIPs() {
		have[ip] = true
		// addr's own listener stays; a wildcard addr ("0.0.0.0:P", ":P")
		// shows up as "::" or "0.0.0.0" — never close it on a reload.
		if ip != prim && !want[ip] && !(unspec(ip) && unspec(prim)) {
			rt.ln.RemoveListener(ip)
			rt.logf("lb: stopped listening on %s (removed from the list; its links end with their users)", ip)
		}
	}
	for ip := range want {
		if have[ip] {
			continue
		}
		x, err := engine.ListenLink(net.JoinHostPort(ip, port))
		if err != nil {
			rt.logf("lb: listen on %s: %v", ip, err)
			failed++
			continue
		}
		rt.ln.AddListener(x)
		rt.logf("lb: now also listening on %s (port %s)", ip, port)
	}
	return failed
}

// lbStatus is the lb part of the status file.
type lbStatus struct {
	Reload     bool   `json:"lb_reload,omitempty"`      // this hs2 reloads lb on SIGHUP
	Source     string `json:"lb_source,omitempty"`      // advert | remembered | local | announces
	LoadedAt   int64  `json:"lb_loaded_at,omitempty"`   // last (re)load, unix seconds
	Note       string `json:"lb_note,omitempty"`        // announced list differs from the local one
	PeerAdvert *bool  `json:"lb_peer_advert,omitempty"` // the peer runs stage 6 (nil: not known yet)
	// Live advert state: the last exchange with the other server (unix s), this
	// side's announced list and the other side's (the effective lists).
	PeerAt   int64               `json:"lb_peer_at,omitempty"`
	Mine     []engine.LBAdvertIP `json:"lb_mine,omitempty"`
	PeerList []engine.LBAdvertIP `json:"lb_peer_list,omitempty"`
	Rejected string              `json:"lb_rejected,omitempty"`
	Tou      []touPairStatus     `json:"lb_tou,omitempty"`      // the TCP-over-UDP carriers (lb_tou.go)
	Dirs     map[string]string   `json:"lb_dirs,omitempty"`     // dir=auto: "local>remote" -> numbers and why (engine/lb_dirauto.go)
	TouNote  string              `json:"lb_tou_note,omitempty"` // why a wished carrier is not there
	Light    *engine.P33Light    `json:"light,omitempty"`       // the last minute's first-byte times (engine/p33_seen.go)
}

func lbStatusNow() lbStatus {
	rt := curLB()
	if rt == nil {
		return lbStatus{Light: engine.P33Last()}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	st := rt.adv.State()
	s := lbStatus{Reload: true, LoadedAt: rt.loadedAt.Unix(), Note: rt.note, Rejected: st.Rejected, PeerList: st.Peer}
	if !st.LastAt.IsZero() {
		s.PeerAt = st.LastAt.Unix()
	}
	if rt.adv != nil {
		s.Mine = rt.adv.Mine()
	}
	switch {
	case rt.lb == nil:
		s.Source = "announces"
	case rt.peer != nil:
		s.Source = "advert"
	case rt.l90.list != nil:
		s.Source = "remembered"
	default:
		s.Source = "local"
	}
	s.Tou, s.TouNote = touStatusNow()
	s.Dirs = dirStatusNow(rt.fc) // (not lbCur: rt.mu is held)
	s.Light = engine.P33Last()
	if st.PeerHas {
		t := true
		s.PeerAdvert = &t
	}
	return s
}

// lbStatusLine is the status text line about the lb source.
func lbStatusLine(s lbStatus) string {
	if !s.Reload {
		return ""
	}
	src := map[string]string{
		"advert":     "the other server's announcement",
		"local":      "this config (the other server announces nothing)",
		"remembered": "the other server's last announcement, kept on disk (no live one yet)",
		"announces":  "this config — announced to the other server",
	}[s.Source]
	line := "addresses from " + src
	if s.LoadedAt > 0 {
		line += " · loaded " + time.Unix(s.LoadedAt, 0).Format("2006-01-02 15:04:05")
	}
	if s.PeerAdvert == nil {
		line += " · other server: not known yet"
	} else {
		line += " · other server reads announcements"
	}
	return line
}

// checkLBAdvert (doctor): the running tunnel's announced list differs from
// this config's list for the other server, or an announcement was rejected.
func checkLBAdvert(d *doctorReport, cfgPath string) {
	b, err := os.ReadFile(statusPath(cfgPath))
	if err != nil {
		return
	}
	var ls liveStatus
	if json.Unmarshal(b, &ls) != nil || time.Now().Unix()-ls.Updated > 6 {
		return
	}
	if ls.lbStatus.Note != "" {
		d.warn("lb addresses", ls.lbStatus.Note)
	}
	if ls.lbStatus.Rejected != "" {
		d.warn("lb addresses", "the other server's announcement was rejected: "+ls.lbStatus.Rejected)
	}
}

// setTargetNames keeps the reality/both server_names of m (rel47).
func (rt *lbRuntime) setTargetNames(m map[string]*tlscarrier.FrontProfile) {
	var n []string
	seen := map[string]bool{}
	for _, f := range m {
		if f == nil {
			continue
		}
		if k := f.NormKind(); k != tlscarrier.FrontReality && k != tlscarrier.FrontBoth {
			continue
		}
		for _, s := range f.ServerNames {
			if s != "" && !seen[strings.ToLower(s)] {
				seen[strings.ToLower(s)] = true
				n = append(n, s)
			}
		}
	}
	rt.targetNames.Store(&n)
}

// lbPeerTargetNames: the current peer's reality server_names (nil: none known).
func lbPeerTargetNames() []string {
	rt := curLB()
	if rt == nil {
		return nil
	}
	if p := rt.targetNames.Load(); p != nil {
		return *p
	}
	return nil
}
