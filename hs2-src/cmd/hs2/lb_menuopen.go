package main

import (
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// Two waits of the Paths screen.
//
// A path set from udp straight to gre (or back) had no new carrier until the
// last link on the former one had ended, and its new links went over plain TCP
// meanwhile. The GRE carrier now takes the place auto has for it, beside the
// UDP one (TouPair.Alt): it comes up at once, the former carrier keeps the
// path's new links until it is open, and it becomes the path's only carrier,
// the same one, once the UDP links are gone.
//
// A path set to dir auto had no text on Iran until the next exchange with
// Kharej, 15 s apart, and never one when Kharej has no direct listener.

// besideOn: HS2_L81_BESIDE=0 (Kharej): the former carrier's links end first, as before.
var besideOn = os.Getenv("HS2_L81_BESIDE") != "0"

// dirAskOn: HS2_L81_DIRASK=0 (Iran): only the regular exchange brings Kharej's numbers.
var dirAskOn = os.Getenv("HS2_L81_DIRASK") != "0"

const (
	dirAskGap = 3 * time.Second
	dirAskMax = 10 // in a row without an answer
)

var curKeeper atomic.Pointer[engine.DirectKeeper]

// beside81 (Kharej, m.mu held) adds to want the GRE carrier beside a path's
// other one while the path goes from udp to gre or from gre to udp. busy: the
// carrier works and links still run in it.
func (m *touMgr) beside81(want map[string]engine.TouPair, u *lbUDPListen, busy func(engine.TouPair) bool) {
	if !besideOn || !viaAuto3 || u == nil || !u.GRE {
		return
	}
	for i := 0; i < len(m.st.Pairs); i++ {
		p := m.st.Pairs[i]
		key := pathKey(p)
		w, ok := want[key]
		if p.Alt || !ok || w.Proto == p.Proto || m.st.Want[p.I] == "auto" || !m.st.auto3(p.I) {
			continue
		}
		alt := key + altKey
		j := slices.IndexFunc(m.st.Pairs, func(x engine.TouPair) bool { return pairKey(x) == alt })
		switch {
		case busy(p) && p.Proto == "": // udp to gre
			w.Alt = true
			want[alt] = w
		case busy(p) && j < 0: // gre to udp: this one steps aside (exitTick)
			p.Alt = true
			want[alt] = p
		case p.Proto == "" && j >= 0 && m.run[alt] != nil: // the UDP links are gone
			m.st.Pairs[j].Alt = false
			m.run[key], m.stat[key] = m.run[alt], m.stat[alt]
			delete(m.run, alt)
			delete(m.stat, alt)
			m.st.Pairs = slices.Delete(m.st.Pairs, i, i+1)
			i--
			m.logf("lb via: path %s: the last link over UDP has ended: GRE is its only carrier", key)
		}
	}
}

// besideNote (Iran, m.mu held): paths whose former carrier works on while the
// one asked for is not open yet.
func (m *touMgr) besideNote(w map[string]string) string {
	var l []string
	for _, p := range m.st.Pairs {
		if v := w[p.I]; (v == "gre" || v == "udp") && p.On && p.Proto != protoOf(v) {
			l = append(l, fmt.Sprintf(tr("%s: %s is not open yet, the links stay on %s until it is", "%s: %s هنوز باز نشده، تا آن هنگام لینک‌ها روی %s می‌مانند"), p.I, strings.ToUpper(v), protoWord(p.Proto)))
		}
	}
	slices.Sort(l)
	return strings.Join(slices.Compact(l), "; ")
}

// autoDirIPs: this side's addresses whose direction Kharej decides.
func autoDirIPs(cfg fileConfig) (l []string) {
	if !lbOn(cfg) {
		return nil
	}
	for _, e := range cfg.LB.Iran {
		if e.Dir == engine.DirAuto {
			if a, err := netip.ParseAddr(e.IP); err == nil {
				l = append(l, a.Unmap().String())
			}
		}
	}
	return l
}

func dirOf(dirs map[string]string, ip string) bool {
	for k := range dirs {
		if i, _, _ := strings.Cut(k, ">"); i == ip {
			return true
		}
	}
	return false
}

// askDirs (Iran) asks for an exchange as soon as Kharej keeps a connection of
// an auto path it has said nothing of.
func (m *touMgr) askDirs(cfg fileConfig, now time.Time) {
	k := curKeeper.Load()
	if !dirAskOn || k == nil || m.adv == nil {
		return
	}
	ask, miss := false, false
	m.mu.Lock()
	for _, ip := range autoDirIPs(cfg) {
		if !dirOf(m.dirs, ip) {
			miss = true
			ask = ask || k.Taken(ip)
		}
	}
	if !miss {
		m.dirAsked = 0
	}
	ask = ask && m.dirAsked < dirAskMax && now.Sub(m.dirAskAt) >= dirAskGap
	if ask {
		m.dirAsked, m.dirAskAt = m.dirAsked+1, now
	}
	m.mu.Unlock()
	if ask {
		m.adv.Kick()
	}
}

// dirsNow (Iran): what Kharej says of the auto paths, and for one it has said
// nothing of, why.
func (m *touMgr) dirsNow(cfg fileConfig) map[string]string {
	m.mu.Lock()
	out := maps.Clone(m.dirs)
	m.mu.Unlock()
	for p, s := range directWhy(cfg, knownReality(cfg)) { // lb_directfront.go
		if out == nil {
			out = map[string]string{}
		}
		out[p] = s
	}
	k := curKeeper.Load()
	if k == nil {
		return out
	}
	for p, s := range k.SplitInfo() { // engine/lb_split.go: this side knows better why not
		if out == nil {
			out = map[string]string{}
		}
		if out[p] == "" || !strings.HasPrefix(s, "split: in use") {
			out[p] = s
		}
	}
	for _, ip := range autoDirIPs(cfg) {
		if dirOf(out, ip) {
			continue
		}
		s := "auto: reverse; measuring: waiting for the Kharej server's first reading"
		if !k.Taken(ip) {
			s = "auto: reverse; the Kharej server takes no connection from here yet (there: hs2 lb direct-listen)"
		}
		if out == nil {
			out = map[string]string{}
		}
		out[ip+">kharej"] = s
	}
	return out
}
