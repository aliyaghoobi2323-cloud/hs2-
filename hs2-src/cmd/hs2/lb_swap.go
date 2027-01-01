package main

import (
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// Every pair (registered Kharej address x Iran address) has a carrier of its
// own, UDP and GRE alike, whose outer address on Kharej is that same Kharej
// address. "ip"/"ip6" of udp_listen name one address for all paths only with
// "fixed": true (hs2 lb udp-listen --ip IP); without it they are what an hs2
// before this wrote, and serve an Iran side that is that old.
//
// A carrier whose outer address (port, mtu) changes is never cut: the new one
// comes up beside it as a spare, takes the path's new links once it is proven,
// and the old one, now the spare, is taken down when its last link has ended.
// Spares are in lists of their own (touState, TouBlock): an older hs2 or state
// reader sees none of them, and the carriers' services just find one path more
// or less in their files. Nothing here restarts a service.

const (
	touPairsMax = 128 // carriers of a kind (the first of each path; the GRE ones beside)
	touPairsOld = 32  // ... an older hs2 takes
	touSwapRest = 30 * time.Second
)

// touSwapAfter: a new carrier works this long without a break before it takes over.
var touSwapAfter = 5 * time.Second

// touSwapOn: HS2_TOU_SWAP=0 (either side): one outer address as udp_listen
// says, and a changed one waits for the last link, as before.
var touSwapOn = os.Getenv("HS2_TOU_SWAP") != "0"

// touSwapState is this part of touState.
type touSwapState struct {
	Spare     []engine.TouPair `json:"spare,omitempty"`
	PeerPairs int              `json:"peer_pairs,omitempty"` // how many carriers of a kind the other side takes; 0: an older hs2
}

func spareKeyOf(p engine.TouPair) string {
	return pathKey(p) + "@" + strings.ToLower(protoWord(p.Proto))
}

// swaps: both sides can have a spare carrier.
func (s *touSwapState) swaps() bool { return touSwapOn && s.PeerPairs > 0 }

// pairsMax: carriers of a kind this tunnel may have.
func (s *touSwapState) pairsMax() int {
	if !s.swaps() {
		return touPairsOld
	}
	return min(s.PeerPairs, touPairsMax)
}

func pairsSay() int {
	if touSwapOn {
		return touPairsMax
	}
	return 0
}

// allLocked: the paths' carriers and the spare ones.
func (m *touMgr) allLocked() []engine.TouPair { return allPairs(m.st) }

func allPairs(s touState) []engine.TouPair {
	return slices.Concat(s.Pairs, s.Spare)
}

// outerFor: the outer address of Kharej for the carriers of its address k, and
// another one that is as good when a carrier has it already ("": none).
func (m *touMgr) outerFor(u *lbUDPListen, k string, v4 bool) (out, also string) {
	ip := u.IP6
	if v4 {
		ip = u.IP
	}
	switch {
	case ip == "" || ip == k:
		return k, ""
	case touSwapOn && u.Fixed:
		return ip, ""
	case m.st.swaps():
		return k, ""
	}
	return ip, k // an older Iran side: nothing is moved under it
}

// swapTick (Kharej, m.mu held) brings up, switches to and takes down the spare
// carriers. to: pairKey -> what the path's carrier in keep should become;
// links: links by the inner address of this side.
func (m *touMgr) swapTick(now time.Time, keep []engine.TouPair, to map[string]engine.TouPair, links map[string]int, old func(engine.TouPair) int, used map[string]bool) (note string, beside int) {
	var left []engine.TouPair
	has := map[string]bool{}
	for _, s := range m.st.Spare {
		key := pairKey(s)
		r := m.run[key]
		if r == nil {
			r = &touRun{sw: newSwitch(s)}
			m.run[key] = r
		}
		r.links = links[s.KIn]
		i := slices.IndexFunc(keep, func(p engine.TouPair) bool {
			w, ok := to[pairKey(p)]
			return ok && spareKeyOf(p) == key && w.UDP == s.UDP && w.MTU == s.MTU
		})
		coming := i >= 0
		if coming {
			p := &keep[i]
			pk := pairKey(*p)
			mr := m.run[pk]
			r.path = mr.path
			if ok, bad := m.swapReady(now, *p, s, r); ok {
				m.logf("lb via: path %s: %s moves from Kharej's %s to %s; the links on the old one stay until their users end", pathKey(s), protoWord(s.Proto), outerOf(*p), outerOf(s))
				n, o := s, *p
				n.Alt, n.On, n.Why, n.At, n.Loss, n.Shut, n.Flaps, n.TCPShut, n.Spare = o.Alt, o.On, o.Why, o.At, o.Loss, o.Shut, o.Flaps, o.TCPShut, ""
				o.Alt, o.On, o.Spare = false, false, "old"
				*p, s = n, o
				mr.sent, r.sent = [2][2]uint64{}, [2][2]uint64{}
				mr.links, r.links = r.links, mr.links
				m.stat[pk], m.stat[key] = m.stat[key], m.stat[pk]
				r.okSince, coming = time.Time{}, false
				delete(to, pk)
			} else if bad && note == "" {
				note = fmt.Sprintf(tr("path %s: the carrier on %s loses more than the one on %s: it waits", "مسیر %s: افت حامل روی %s بیشتر از %s است: منتظر می‌ماند"), pathKey(s), outerOf(s), outerOf(*p))
			}
		} else if d := m.pairDeadLocked(s); d && r.links > 0 && touDeadLink {
			// its links still hold their slots: dial beside them
			for _, p := range keep {
				if spareKeyOf(p) == key && p.On {
					beside += max(0, r.links-m.run[pairKey(p)].links)
				}
			}
		}
		if coming || r.links+old(s) > 0 {
			r.idle = time.Time{}
		} else if r.idle.IsZero() {
			r.idle = now
		} else if now.Sub(r.idle) > touSwapRest {
			m.logf("lb via: path %s: carrier on Kharej's %s removed", pathKey(s), outerOf(s))
			delete(m.run, key)
			delete(m.stat, key)
			continue
		}
		has[key] = true
		if s.Spare = "old"; coming {
			s.Spare = "new"
		}
		left = append(left, s)
	}
	for _, p := range keep {
		w, ok := to[pairKey(p)]
		key := spareKeyOf(p)
		if !ok {
			continue
		}
		if has[key] { // one at a time
			if !slices.ContainsFunc(left, func(s engine.TouPair) bool { return pairKey(s) == key && s.UDP == w.UDP && s.MTU == w.MTU }) {
				note = tr("the new UDP address, port or mtu waits: links still use the one before the last", "نشانی، درگاه یا mtu تازهٔ UDP منتظر است: هنوز لینکی روی نشانی پیش از قبلی است")
			}
			continue
		}
		w.Alt, w.Spare = false, "new"
		if w.KIn, w.IIn = m.newInner(w.K, w.I+"@"+w.UDP, used); w.KIn == "" {
			continue
		}
		used[w.KIn], used[w.IIn], has[key] = true, true, true
		m.run[key] = &touRun{sw: newSwitch(w), path: m.run[pairKey(p)].path}
		left = append(left, w)
		m.logf("lb via: path %s: %s goes to Kharej's %s (now %s): the new carrier comes up beside, inner %s > %s", pathKey(w), protoWord(w.Proto), outerOf(w), outerOf(p), w.KIn, w.IIn)
	}
	m.st.Spare = left
	return note, beside
}

// swapReady: the spare carrier s can take over from p. bad: it works, and
// loses clearly more.
func (m *touMgr) swapReady(now time.Time, p, s engine.TouPair, r *touRun) (ok, bad bool) {
	n, o := m.stat[pairKey(s)], m.stat[pairKey(p)]
	if n == nil || n.State != "up" || !n.Usable {
		r.okSince = time.Time{}
		return false, false
	}
	if r.okSince.IsZero() {
		r.okSince = now
	}
	if o == nil || o.State != "up" || !o.Usable {
		return true, false // nothing to lose
	}
	// an idle carrier's number is of a few pings: one lost of them is 25 %, and
	// the next look may be clean
	if max(n.TxLossPct, m.peerLoss[pairKey(s)]) > max(10, 1.5*max(o.TxLossPct, m.peerLoss[pairKey(p)])) {
		return false, now.Sub(r.okSince) > time.Minute
	}
	return now.Sub(r.okSince) >= touSwapAfter, false
}

// outerWaits: p's outer address is not what it should be (w), and the change
// goes over a spare carrier.
func (m *touMgr) outerWaits(p, w engine.TouPair, busy bool) bool {
	if !m.st.swaps() || w.Proto != p.Proto || w.UDP == p.UDP && w.MTU == p.MTU {
		return false
	}
	s := m.stat[pairKey(p)]
	return busy || s != nil && s.State == "up" ||
		slices.ContainsFunc(m.st.Spare, func(s engine.TouPair) bool { return pairKey(s) == spareKeyOf(p) })
}

// fullNote: paths without a carrier because the other ones are as many as there
// can be.
func (m *touMgr) fullNote(n int) string {
	s := ""
	if n > 0 {
		s = fmt.Sprintf(tr("%d path(s) have no carrier: at most %d of a kind in one tunnel; they stay on TCP", "%d مسیر حامل ندارند: بیشینهٔ هر نوع در یک تونل %d است؛ روی TCP می‌مانند"), n, m.st.pairsMax())
		if m.st.pairsMax() < touPairsMax {
			s += tr(" (the Iran server runs an older hs2)", " (نسخهٔ hs2 سرور ایران قدیمی است)")
		}
	}
	if s != m.fullSaid {
		if m.fullSaid = s; s != "" {
			m.logf("lb via: %s", s)
		}
	}
	return s
}

// ---- both sides' exchange -----------------------------------------------------

// exitBlockAll is exitBlock with the spare carriers; an older Iran side gets
// no more pairs than it takes, and not one it does not know.
func (m *touMgr) exitBlockAll() *engine.TouBlock {
	b := m.exitBlock()
	if b == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b.MaxPairs = pairsSay()
	if m.st.swaps() {
		b.Spare = slices.Clone(m.st.Spare)
		if g := m.gone.Load(); g != nil {
			b.Gone = *g
		}
		return b
	}
	var n [2]int
	b.Pairs = slices.DeleteFunc(b.Pairs, func(p engine.TouPair) bool {
		n[b2n(p.Alt)]++
		return n[b2n(p.Alt)] > touPairsOld
	})
	return b
}

func b2n(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (m *touMgr) setGone(l []string) {
	l = slices.Clone(l)
	slices.Sort(l)
	m.gone.Store(&l)
}

// pathGone (Iran): Kharej no longer has the path.
func (m *touMgr) pathGone(path string) bool {
	l := m.gone.Load()
	if l == nil || len(*l) == 0 {
		return false
	}
	_, ok := slices.BinarySearch(*l, path)
	return ok
}

// edgeSpare (Iran, m.mu held): the other side's spare carriers, of the paths in next.
func (m *touMgr) edgeSpare(b *engine.TouBlock, next []engine.TouPair) {
	old := m.st.Spare
	m.st.Spare = nil
	if b == nil {
		if len(next) > 0 {
			m.st.Spare = old
		}
		return
	}
	if m.st.PeerPairs = b.MaxPairs; !touSwapOn {
		return
	}
	inner, path := map[string]bool{}, map[string]bool{}
	for _, p := range next {
		inner[p.KIn], inner[p.IIn], path[p.I] = true, true, true
	}
	for _, p := range b.Spare {
		if p.Alt, p.On = false, false; p.Spare == "" || len(m.st.Spare) >= 2*touPairsMax || !path[p.I] || checkTouPair(p) != nil || inner[p.KIn] || inner[p.IIn] {
			continue
		}
		inner[p.KIn], inner[p.IIn] = true, true
		m.st.Spare = append(m.st.Spare, p)
	}
}

// spareLoss adds the spare carriers' loss to Iran's block (m.mu held).
func (m *touMgr) spareLoss(b *engine.TouBlock) {
	for _, p := range m.st.Spare {
		if s := m.stat[pairKey(p)]; s != nil {
			b.Loss[pairKey(p)] = s.TxLossPct
		}
	}
}

// spareLink (either side): the link with this side's inner address in runs in
// a spare carrier; is that one down, and do new links take the other one.
func (m *touMgr) spareLink(in string) (dead, left, ok bool) {
	if m.spares.Load() == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.st.Spare {
		if m.edge && p.IIn != in || !m.edge && p.KIn != in {
			continue
		}
		on, used, _ := m.ofPathLocked(p.I, p.K)
		if used && m.edge {
			s := m.stat[pairKey(on)]
			used = s != nil && s.Usable
		}
		return m.pairDeadLocked(p), used, true
	}
	return
}

// ---- status ---------------------------------------------------------------------

// localAddr: ip is an address of this server.
func localAddr(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && isLocalIP(a.AsSlice())
}

// spareStatus adds the spare carriers' rows (m.mu held).
func (m *touMgr) spareStatus(out []touPairStatus) []touPairStatus {
	for _, p := range m.st.Spare {
		key := pairKey(p)
		x := touPairStatus{Path: p.K + " > " + p.I, Via: m.st.Want[p.I], UDP: outerOf(p), Proto: p.Proto, State: "no-service", Spare: p.Spare}
		if m.edge {
			x.Path, x.Via, x.Listen = p.I+" > "+p.K, "", m.lnErr[p.IIn]
		}
		if r := m.run[key]; r != nil {
			x.Links = r.links
		}
		if s := m.stat[key]; s != nil {
			x.State, x.RTT, x.Loss = s.State, s.RTTMs, max(s.TxLossPct, m.peerLoss[key])
			if s.State == "up" && !s.MTUOK {
				x.State = "mtu"
			}
		}
		out = append(out, x)
	}
	if !m.edge {
		for i := range out {
			h := out[i].UDP
			if a, err := netip.ParseAddrPort(h); err == nil {
				h = a.Addr().String()
			}
			if out[i].State == "no-service" && !localAddr(h) {
				out[i].State = "no-address"
			}
		}
	}
	return out
}

// goneText: why the carrier of a path that a reload removed is still there.
func goneText(p touPairStatus) string {
	s := tr(" · removed from Kharej's list: takes no new user", " · از فهرست خارج حذف شده: کاربر تازه نمی‌گیرد")
	if p.Links > 0 {
		return s + fmt.Sprintf(tr(", ends with its %d link(s); %d user stream(s) still on them", "، با پایان %d لینکش برچیده می‌شود؛ هنوز %d جریان کاربر روی آن‌هاست"), p.Links, p.Users)
	}
	return s + tr(", goes once it has no link", "، وقتی لینکی نداشته باشد برچیده می‌شود")
}
