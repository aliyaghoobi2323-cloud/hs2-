package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l90 HS2_L90_PEERLIST (default on, =0 off; dialing side, no wire change): the
// other server's last announced address list is kept on disk and dialed at the
// next start until a live announcement arrives.
//
// The fault (production 2027-01-01): a Kharej whose config lists one Iran
// address was upgraded while that path was dead one way. The new process knew
// no other address, the announcement could not reach it, and it had no stable
// link for ten minutes although another path was healthy.
//
// The file is <config>.peer-list.json beside .peer-fronts.json (0600, atomic,
// bound to the tunnel's addr). Both the cold start and the new process of a
// zero-downtime upgrade read it. The first live announcement replaces the list
// entirely, so an address Iran removed is gone then. A missing, damaged, too
// old or foreign file changes nothing: the local list is dialed, as before.
// The carriers (UDP, GRE) of these paths come from their own state file
// (lb_tou.go) and fit as soon as the paths are there.
//
// A version without this file wrote the same list into its status file; that
// is read when there is no file, so the upgrade to this version is covered too.

var peerListOn = os.Getenv("HS2_L90_PEERLIST") != "0"

const (
	peerListVer     = 1
	peerListMaxAge  = 7 * 24 * time.Hour
	peerListRenew   = 6 * time.Hour // Saved is renewed this often while announcements arrive
	peerListTick    = 10 * time.Second
	peerListDirKeep = 3 * time.Minute // direct marks of the process before stay this long
	peerListStatAge = 10 * time.Minute
	peerListMaxLen  = 256 << 10
)

type peerList struct {
	Ver   int                 `json:"ver"`
	Peer  string              `json:"peer"`
	Saved int64               `json:"saved"` // unix s
	Addrs []engine.LBAdvertIP `json:"addrs"`
	// Direct: the paths ("exitIP>iranIP") only the Iran side dials; they are
	// left out until the announcement is here.
	Direct map[string]bool `json:"direct,omitempty"`
}

// peerMemory is an lbRuntime's part (under its mu).
type peerMemory struct {
	path  string
	list  *peerList // used while there is no announcement; nil: none
	disk  *peerList // what the file holds
	start time.Time
	err   string
}

func peerListPath(cfgPath string) string {
	if cfgPath == "" {
		return ""
	}
	return strings.TrimSuffix(cfgPath, ".json") + ".peer-list.json"
}

func (l *peerList) check(peer string, now time.Time) error {
	if l.Ver != peerListVer {
		return fmt.Errorf("unknown version %d", l.Ver)
	}
	if l.Peer != peer {
		return fmt.Errorf("saved for %s, this tunnel dials %s", l.Peer, peer)
	}
	if age := now.Sub(time.Unix(l.Saved, 0)); age > peerListMaxAge {
		return fmt.Errorf("%d days old", int(age.Hours()/24))
	}
	if len(l.Addrs) == 0 {
		return errors.New("empty")
	}
	for _, a := range l.Addrs {
		if f := publicFront(a.Front); f != nil && f.PublicKey != "" {
			if err := f.Validate(); err != nil {
				return fmt.Errorf("%s: %v", a.IP, err)
			}
		}
	}
	return engine.ValidateLBAdvert(l.Addrs)
}

// loadPeerList reads the remembered list of fc's peer (nil, nil: none).
func loadPeerList(cfgPath string, fc fileConfig, now time.Time) (*peerList, error) {
	path := peerListPath(cfgPath)
	if !peerListOn || path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return peerListOfStatus(cfgPath, fc, now), nil
	}
	if err != nil {
		return nil, err
	}
	var l peerList
	if len(b) > peerListMaxLen {
		err = errors.New("too long")
	} else if err = json.Unmarshal(b, &l); err == nil {
		err = l.check(lbPeerKey(fc), now)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %v — ignored", path, err)
	}
	return &l, nil
}

// peerListOfStatus is the list in the status file of the process before, when
// that had it from an announcement and wrote it just now.
func peerListOfStatus(cfgPath string, fc fileConfig, now time.Time) *peerList {
	b, err := os.ReadFile(statusPath(cfgPath))
	if err != nil {
		return nil
	}
	var s liveStatus
	if json.Unmarshal(b, &s) != nil || s.lbStatus.Source != "advert" || s.Endpoint != endpointLabel(fc) ||
		now.Unix()-s.Updated > int64(peerListStatAge/time.Second) {
		return nil
	}
	l := &peerList{Ver: peerListVer, Peer: lbPeerKey(fc), Saved: s.Updated, Addrs: s.PeerList, Direct: map[string]bool{}}
	for _, p := range s.LBPaths {
		if p.Dir == engine.DirDirect || p.Dir == engine.DirSplit {
			l.Direct[p.Local+">"+p.Remote] = true
		}
	}
	if l.check(l.Peer, now) != nil {
		return nil
	}
	return l
}

// paths is the dialing side's path set from the remembered list. Its fronts
// are dialed like remembered ones ("both", frontcache.go), pinned first.
func (l *peerList) paths(fc fileConfig, pinned map[string]*tlscarrier.FrontProfile) ([]engine.LBPath, error) {
	adv := append([]engine.LBAdvertIP(nil), l.Addrs...)
	for i := range adv {
		adv[i].Front = nil
	}
	ps, err := lbPathsAdvert(fc, adv)
	if err != nil {
		return nil, err
	}
	out := ps[:0]
	for _, p := range ps {
		k := p.Local
		if k == "" {
			k = "*"
		}
		direct := l.Direct[k+">"+p.Remote]
		if p.Local == "" && !direct { // the default route: the hub knows the real address
			for x := range l.Direct {
				direct = direct || strings.HasSuffix(x, ">"+p.Remote)
			}
		}
		if direct && !p.Primary {
			continue
		}
		if p.Source == "advert" {
			p.Source = "remembered"
		}
		out = append(out, p)
	}
	overlayPeerFronts(out, pinned)
	m := advertFronts(l.Addrs)
	for ip, f := range m {
		if f.PublicKey == "" {
			delete(m, ip)
		}
	}
	overlayPeerFronts(out, m)
	return out, nil
}

// rememberedPaths is what newLB starts with (nil: the local list).
func rememberedPaths(fc fileConfig, logf func(string, ...any)) []engine.LBPath {
	l, err := loadPeerList(configPath, fc, time.Now())
	if err != nil {
		logf("lb: remembered address list: %v", err)
	}
	if l == nil {
		return nil
	}
	fronts, _ := loadPeerFronts(peerFrontsPath(configPath), lbPeerKey(fc))
	ps, err := l.paths(fc, fronts)
	if err != nil {
		logf("lb: the remembered address list does not fit this config (%v) — using the local list", err)
		return nil
	}
	var ips []string
	for _, a := range l.Addrs {
		ips = append(ips, a.IP)
	}
	logf("lb: %d address(es) of the other server remembered from its announcement %v ago, dialed until a live one arrives: %s",
		len(ips), time.Since(time.Unix(l.Saved, 0)).Round(time.Second), strings.Join(ips, ", "))
	return ps
}

// startPeerMemory (setupLB, before the tunnel runs).
func (rt *lbRuntime) startPeerMemory() {
	if !peerListOn || configPath == "" {
		return
	}
	rt.l90.path, rt.l90.start = peerListPath(configPath), time.Now()
	rt.l90.list, _ = loadPeerList(configPath, rt.fc, time.Now())
	if _, err := os.Stat(rt.l90.path); err == nil {
		rt.l90.disk = rt.l90.list
	}
	rt.adv.SetOnNone(rt.forgetPeer)
	go func() {
		for {
			time.Sleep(peerListTick)
			if engine.ZDUDraining() {
				return // the new process writes the file
			}
			rt.mu.Lock()
			rt.rememberLocked()
			rt.mu.Unlock()
		}
	}()
}

// forgetPeer: the other server announces nothing (any more).
func (rt *lbRuntime) forgetPeer() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.peer != nil || rt.l90.list == nil {
		return
	}
	rt.l90.list, rt.l90.disk = nil, nil
	if err := os.Remove(rt.l90.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		rt.logf("lb: remembered address list: %v", err)
	}
	rt.rebuildLocked("the other server announces no addresses, the remembered ones are dropped")
}

// rememberLocked writes the current announcement to disk when the file does
// not say it, and now and then so it does not get old.
func (rt *lbRuntime) rememberLocked() {
	m := &rt.l90
	if m.path == "" || rt.peer == nil || engine.ZDUDraining() {
		return
	}
	now := time.Now()
	l := &peerList{Ver: peerListVer, Peer: lbPeerKey(rt.fc), Saved: now.Unix(), Direct: map[string]bool{}}
	for _, a := range rt.peer {
		a.Front = publicFront(a.Front)
		l.Addrs = append(l.Addrs, a)
	}
	for k := range curDirect.Load().get().DirectOnly() {
		l.Direct[k] = true
	}
	if now.Sub(m.start) < peerListDirKeep { // Iran has not offered them all to this process yet
		for _, o := range []*peerList{m.list, m.disk} {
			if o == nil {
				continue
			}
			for k := range o.Direct {
				if i := strings.IndexByte(k, '>'); i >= 0 && hasAddr(l.Addrs, k[i+1:]) {
					l.Direct[k] = true
				}
			}
		}
	}
	if d := m.disk; d != nil && reflect.DeepEqual(d.Addrs, l.Addrs) && len(d.Direct) == len(l.Direct) &&
		(len(l.Direct) == 0 || reflect.DeepEqual(d.Direct, l.Direct)) && now.Unix()-d.Saved < int64(peerListRenew/time.Second) {
		return
	}
	var b []byte
	err := l.check(l.Peer, now) // not what the next start would refuse
	if err == nil {
		b, err = json.MarshalIndent(l, "", "  ")
	}
	if err == nil {
		err = writeFileAtomic(m.path, append(b, '\n'))
	}
	if err != nil {
		if err.Error() != m.err {
			rt.logf("lb: could not remember the announced addresses in %s: %v (the next start dials only this config's list until the announcement arrives)", m.path, err)
		}
		m.err = err.Error()
		return
	}
	m.disk, m.err = l, ""
}

func hasAddr(l []engine.LBAdvertIP, ip string) bool {
	p := net.ParseIP(ip)
	for _, a := range l {
		if x := net.ParseIP(a.IP); x != nil && p != nil && x.Equal(p) {
			return true
		}
	}
	return false
}
