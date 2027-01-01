package engine

import "fmt"

// ZDU review F2: a handover is safe only when the peer side runs ZDU too.
// Without capExtZDU + an instance on the far end there is no generation pin
// there (a Kharej handover with a rel69p Iran, or one with HS2_ZDU off,
// lets mconn subs cross instances; an Iran handover with such a Kharej has
// no legacy slots or poolctl filter). So both sides refuse unless every live
// link's own kindInfo answer announced capExtZDU and an instance. A link
// whose answer has not arrived yet counts as not ZDU (refuse, retry later),
// unless it is half-born on a bad path (HS2_L78_HALFBORN, zdu_l78_halfborn.go).

// ZDUPeerCheck reports whether every live link of this process (Iran: every
// link pool's links; Kharej: the exit's link set) has a ZDU peer. links is
// the live link count, zdu the ones with a ZDU peer. No live link = ok (no
// peer to protect; the warm wait still needs a link before READY).
func ZDUPeerCheck() (ok bool, links, zdu int) {
	ok, links, zdu, _ = zduPeerCheck()
	return
}

// zduPeerCheck also returns half, the links left out as half-born (they are in
// links).
func zduPeerCheck() (ok bool, links, zdu, half int) {
	zduLMs.mu.Lock()
	ls := append([]*LinkManager(nil), zduLMs.l...)
	zduLMs.mu.Unlock()
	for _, m := range ls {
		if m.closing.Load() {
			continue
		}
		l, z, h := m.zduPeerCount()
		links += l
		zdu += z
		half += h
	}
	l, z, h := zduExitPeers.Load().zduPeerCount()
	links += l
	zdu += z
	half += h
	return zdu+half == links, links, zdu, half
}

// ZDUPeerLine is the check as one status line: "ZDU-OK links=N zdu=N" or
// "ZDU-NO links=N zdu=M" (M < N); " half=H" follows when H links are left out.
func ZDUPeerLine() string {
	ok, l, z, h := zduPeerCheck()
	w := "ZDU-NO"
	if ok {
		w = "ZDU-OK"
	}
	s := fmt.Sprintf("%s links=%d zdu=%d", w, l, z)
	if h > 0 {
		s += fmt.Sprintf(" half=%d", h)
	}
	return s
}

func (m *LinkManager) zduPeerCount() (links, zdu, half int) {
	now, cnow := m.now(), ctrlNow()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if !ml.link.Alive() {
			continue
		}
		links++
		if linkZDUInst(ml.link).known() {
			zdu++
		} else if ml.users.Load() == 0 && !ml.born.IsZero() {
			cut := false
			if st := m.steer; st != nil && st.judge != nil {
				q := st.judge.p[mlPath(ml)]
				cut = q != nil && q.cut
			}
			if l78HalfBorn(ml.mtr, cnow-int64(now.Sub(ml.born)), cnow, cut) {
				half++
			}
		}
	}
	return links, zdu, l78Excused(half, zdu)
}

func (p *linkPeers) zduPeerCount() (links, zdu, half int) {
	if p == nil {
		return
	}
	cut, now := l78CutMeters(), ctrlNow()
	p.mu.Lock()
	defer p.mu.Unlock()
	for m := range p.m {
		links++
		if pi := m.peerInfo.Load(); pi.zdu() {
			zdu++
		} else if l78Exit(m, now, cut) {
			half++
		}
	}
	return links, zdu, l78Excused(half, zdu)
}
