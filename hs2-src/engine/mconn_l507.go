package engine

import (
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"
)

// HS2_L507_HEDGE (Iran, rc15p7 default on, =0 off): a call whose live subs ALL sit on one
// Iran IP, when that IP looks bad, gets one extra sub on another Iran IP.
//
// lab2 l506b f4H: call conn 40593a2c5062d30 had both subs on 192.168.91.3
// when that IP was cut; darkcall marked both dark ~1 s later, the new sub
// came on 192.168.91.4 at +1.5 s and the switch found the bytes written in
// between on the dead subs only ("covered false"): the call stalled ~20 s
// until TCP gave up. HS2_L491_CALL (first subs apart) fixed that shape but
// made ordinary faults worse (l491c: call max +3.7 s), so first-sub
// placement is left alone here: only when (a) every live sub's Iran IP is
// the same and (b) that IP shows trouble on a sub — its link is lowered/cut
// by the LB (PINGSIL ping-silence or an LB cut pending: rescueLowKey), or a
// sub is dark/txDark, or every sub is stalled (darkcall's fresh evidence) —
// one sub is opened through the call opener on a fresh link whose Iran IP
// differs (l507c: the IP is suspicious only by an LB low mark or with
// every live sub (>= 2) dark/txDark/stalled; at most once per HS2_L507_EVERY_MS per conn). Darkcall's own
// switch (cs194 prefers the sub sharing fewer endpoint IPs) then moves the
// call to it when the primary goes dark; nothing is closed here.
var l507On atomic.Bool

var l507Every = time.Second

func init() {
	l507On.Store(envBoolDefault("HS2_L507_HEDGE", true)) // rc15p7: default on (=0 off)
	if v := envIntDefault("HS2_L507_EVERY_MS", 1000); v >= 100 {
		l507Every = time.Duration(v) * time.Millisecond
	}
}

var l507Stat struct {
	same   atomic.Uint64 // call visits with every live sub on one Iran IP
	sus    atomic.Uint64 // ... and that IP suspicious
	opened atomic.Uint64 // hedge opens asked
	busy   atomic.Uint64 // suspicious, but an open in progress / rate bound
	picked atomic.Uint64 // opener found a link on another Iran IP
	nocand atomic.Uint64 // opener found none
}

func l507LogPart() string {
	if !l507On.Load() {
		return ""
	}
	return fmt.Sprintf(" · l507 hedge same %d sus %d opened %d busy %d picked %d nocand %d",
		l507Stat.same.Load(), l507Stat.sus.Load(), l507Stat.opened.Load(), l507Stat.busy.Load(), l507Stat.picked.Load(), l507Stat.nocand.Load())
}

// l507Mark in an avoid list asks the opener for a link off Iran IP host.
type l507Mark struct{ host string }

// takeL507Mark removes the mark from avoid; its host and true if it was there.
func takeL507Mark(avoid []any) ([]any, string, bool) {
	for i, a := range avoid {
		if mk, ok := a.(l507Mark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), mk.host, true
		}
	}
	return avoid, "", false
}

// l507OneIPLocked: the Iran IP every live sub rides ("" if they differ or a
// path is unknown) and whether that IP looks bad now.
func l507OneIPLocked(live []*msub, now time.Time) (string, bool) {
	host, low, badAll := "", false, true
	for _, s := range live {
		h := pathHost(s.dc.path)
		if h == "" || host != "" && h != host {
			return "", false
		}
		host = h
		if rescueLowKey(s.key) {
			low = true // l507c: PINGSIL / LB cut — an IP-wide verdict
		}
		if !(s.dc.isDark || s.dc.txDark || s.dc.stalled(now)) {
			badAll = false
		}
	}
	// l507c (lab2 l507b links: one dark sub moved calls off a healthy IP,
	// call300 +50 n.s.): one dark sub is no longer enough; every live sub
	// (>= 2) must be dark/txDark/stalled, or the LB marked a link low.
	return host, low || badAll && len(live) >= 2
}

// l507CallLikeLocked: a call by the looser rules too (lab2 l507 a1/b1: every
// darkcall switch of the lab's calls ran as a cs226 lite visit, "call false":
// callLikeAt older than callFreeTTL), as HS2_LB_CALL_RESCUE counts calls
// (callRescueTTL) or l487 registered it.
func (m *mConn) l507CallLikeLocked(now time.Time) bool {
	return m.callOn || m.callUp || m.l487Reg || !m.callLikeAt.IsZero() && now.Sub(m.callLikeAt) < callRescueTTL
}

// l507HedgeLocked (Iran, a call visit, under m.mu, after dcLookLocked).
func (m *mConn) l507HedgeLocked(live []*msub, now time.Time) {
	if !l507On.Load() || !m.iran || m.ended || m.closing || m.peerFin || m.wclosed || m.handshaking || len(live) == 0 {
		return
	}
	host, sus := l507OneIPLocked(live, now)
	if host == "" {
		return
	}
	l507Stat.same.Add(1)
	if !sus {
		return
	}
	l507Stat.sus.Add(1)
	if m.lightOpening || now.Before(m.lightRetryAt) || now.Before(m.l507At) || m.open == nil {
		l507Stat.busy.Add(1)
		return
	}
	m.l507At = now.Add(l507Every)
	m.lightOpening = true
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+1)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(append(avoid, m.deadAvoidLocked()...), l507Mark{host: host})
	if l512LiveOpen.Load() {
		avoid = append(avoid, l512LiveMark{}) // l512 HS2_L512_LIVEOPEN
	}
	l507Stat.opened.Add(1)
	m.tr.ev("l507: every call sub on one suspicious Iran IP: open a hedge off it")
	if n := l507Stat.opened.Load(); n <= 200 || n%100 == 0 {
		log.Printf("%x l507 hedge iran=true host %s subs %d · %s", m.id, host, len(live), strings.TrimPrefix(l507LogPart(), " · "))
	}
	go m.openLight(avoid)
}
