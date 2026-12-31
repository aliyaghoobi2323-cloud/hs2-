package engine

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

// l517 HS2_L517_CALLDIV (default on since p8c; =0 off; Iran side; no wire change).
//
// lab3 p8pre IP-outage runs (fl.sh, 30 s cut of one Iran IP): a call stalled
// ~1.2 s at the cut (3 times in B, 2 in A) because BOTH of its subs rode the
// cut Iran IP; the l507 hedge and the b342 switch took ~800 ms. The call's
// pair copies only help when the two subs fail apart.
//
// CALLDIV: every extra light sub of a conn (call pair sub, lite hedge (b455),
// raw upgrade (rawTick: calls start raw), l507 hedge, rescues: any openLight
// while the conn already has live subs) first
// looks for a link whose Iran IP AND Kharej IP no live sub of the conn rides;
// then one whose Iran IP none rides; then today's pick. It works by widening
// the avoid list with every link that shares an IP with a live sub, so every
// placement branch (cs225/cs229/cs286/l491/l497/l507) keeps its own order
// inside the diverse set. The Kharej side keeps no path on its links (mtr.path
// is empty there): nothing changes there.
var l517Div atomic.Bool

func init() { l517Div.Store(envBoolDefault("HS2_L517_CALLDIV", true)) }

var l517Stat struct {
	marks atomic.Uint64 // light opens given the mark
	both  atomic.Uint64 // placed off both IPs of every live sub
	iran  atomic.Uint64 // placed off the Iran IPs only
	fall  atomic.Uint64 // no diverse link: today's pick
	none  atomic.Uint64 // the live subs' paths were unknown: no widening
}

func l517LogPart() string {
	if !l517Div.Load() {
		return ""
	}
	return fmt.Sprintf(" · l517 div marks %d both %d iran %d fall %d none %d",
		l517Stat.marks.Load(), l517Stat.both.Load(), l517Stat.iran.Load(), l517Stat.fall.Load(), l517Stat.none.Load()) + upDivLogPart() + l579LogPart()
}

// l517DivMark in an avoid list: the avoid keys of the conn's live subs.
// A pointer: avoid entries are compared with ==.
type l517DivMark struct{ keys []any }

func takeL517DivMark(avoid []any) ([]any, *l517DivMark) {
	for i, a := range avoid {
		if mk, ok := a.(*l517DivMark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), mk
		}
	}
	return avoid, nil
}

// l517DivAvoidLocked (m.mu held, Iran): avoid on light opens of a conn
// with live subs gets the mark.
func (m *mConn) l517DivAvoidLocked(avoid []any) []any {
	if !l517Div.Load() || !m.iran {
		return avoid
	}
	var keys []any
	for _, s := range m.subs {
		if !s.retired && !s.dead && !s.bulk.Load() {
			keys = append(keys, avoidKey(s.key))
		}
	}
	if m.raw1 != nil && !m.raw1.dead { // a raw conn's upgrade: the raw sub is the primary
		keys = append(keys, avoidKey(m.raw1.key))
	}
	if len(keys) == 0 {
		return avoid
	}
	l517Stat.marks.Add(1)
	return append(avoid, &l517DivMark{keys: keys})
}

// pathPeer: the far (other side's) IP of a path key "lh>rh".
func pathPeer(p string) string {
	if i := strings.IndexByte(p, '>'); i >= 0 {
		return p[i+1:]
	}
	return ""
}

// l517WidenLocked (m.mu held): avoid plus every link that shares the Iran
// IP (and, both, the Kharej IP) of a live sub in mk. nil: no path known.
func (m *LinkManager) l517WidenLocked(avoid []any, mk *l517DivMark, both bool) []any {
	out, _ := m.l517WidenNLocked(avoid, mk, both)
	return out
}

// l517WidenNLocked is l517WidenLocked, also returning how many links it
// added (l557: all of m.links added means the list covers the pool).
func (m *LinkManager) l517WidenNLocked(avoid []any, mk *l517DivMark, both bool) ([]any, int) {
	ir, kh := map[string]bool{}, map[string]bool{}
	for _, ml := range m.links {
		path := mlPath(ml)
		if path == "" || !avoided(ml.link, mk.keys) {
			continue
		}
		ir[pathHost(path)] = true
		if h := pathPeer(path); h != "" {
			kh[h] = true
		}
	}
	if len(ir) == 0 {
		return nil, 0
	}
	out := append(make([]any, 0, len(avoid)+len(m.links)), avoid...)
	n := 0
	for _, ml := range m.links {
		path := mlPath(ml)
		if path == "" {
			continue
		}
		if ir[pathHost(path)] || both && kh[pathPeer(path)] {
			out = append(out, avoidKey(ml.link))
			n++
		}
	}
	return out, n
}

// l517Pick (pickPlaneCallSkip): the diverse picks first, then pick(avoid).
func (m *LinkManager) l517Pick(avoid []any, mk *l517DivMark, pick func([]any) (Link, func(), bool)) (Link, func(), bool) {
	if lbUpLoss { // HS2_LB_UPLOSS (lb_uploss.go): not onto an upload-lossy path for the sake of its IP
		if l, rel, ok := m.upDivPick(avoid, mk, pick); ok {
			return l, rel, true
		}
	}
	rd := l663On.Load() && l668Cut() // l663: فهرست‌ها تنها خوانده می‌شوند
	var wb, wi []any
	var nb, ni int
	if rd {
		m.mu.RLock()
		wb, wi, nb, ni = m.l663WidenRLocked(avoid, mk)
	} else {
		m.mu.Lock()
		wb, nb = m.l517WidenNLocked(avoid, mk, true)
	}
	skipB, skipI := false, false
	if wb != nil {
		if !rd {
			wi, ni = m.l517WidenNLocked(avoid, mk, false)
		}
		if l557DivSkip.Load() { // l557 HS2_L557_DIVSKIP (mconn_l557_divskip.go)
			// every link added (each at most once): the list covers the pool
			skipB, skipI = nb == len(m.links), ni == len(m.links)
		}
	}
	if rd {
		m.mu.RUnlock()
	} else {
		m.mu.Unlock()
	}
	if wb == nil {
		l517Stat.none.Add(1)
		return pick(avoid)
	}
	if skipB {
		l557Stat.both.Add(1)
	} else if m.l579DarkStep(wb, avoid) { // l579 HS2_L579_LIVEDIV (mconn_l579_livediv.go)
	} else if l, rel, ok := pick(wb); ok {
		l517Stat.both.Add(1)
		return l, rel, true
	}
	if skipI {
		l557Stat.iran.Add(1)
	} else if m.l579DarkStep(wi, avoid) { // l579
	} else if l, rel, ok := pick(wi); ok {
		l517Stat.iran.Add(1)
		return l, rel, true
	}
	l517Stat.fall.Add(1)
	return pick(avoid)
}

// l517FirstApart (no locks held, pickFirstLite): a light open racing the
// first sub's open takes pickWait (no avoid list). With the mark and l on
// an IP of a live sub, a re-pick through pickPlaneCall; moved=false keeps l.
func (m *LinkManager) l517FirstApart(p mPlane, avoid []any, l Link) (Link, func(), bool) {
	if !l517Div.Load() || p != planeLight {
		return nil, nil, false
	}
	_, mk := takeL517DivMark(slices.Clone(avoid))
	if mk == nil {
		return nil, nil, false
	}
	m.mu.Lock()
	wb := m.l517WidenLocked(nil, mk, true)
	m.mu.Unlock()
	if wb == nil || !avoided(l, wb) {
		return nil, nil, false
	}
	l2, rel2, ok := m.pickPlaneCall(p, avoid)
	if !ok {
		return nil, nil, false
	}
	if l2 == l {
		rel2()
		return nil, nil, false
	}
	return l2, rel2, true
}
