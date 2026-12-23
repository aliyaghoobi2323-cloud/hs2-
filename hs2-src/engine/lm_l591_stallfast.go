package engine

import (
	"sync/atomic"
	"time"
)

// l591 HS2_L591_STALLFAST (default on, no wire change).
//
// b399's rule 6 marks a path that cleared within the last 60 s again only
// after 3 s of unbroken silence. It was put there against flapping: sk401 and
// sk402 saw recovering paths marked every 0.1-1 s on two leftover links in
// RTO backoff. But one 100 ms mark is enough to start it, and with loss every
// busy path has one each minute (production 2026-12-23: 413 marks on one path
// in two hours). A real dark of such a path was then marked after 3.3 s
// instead of 0.3 s, and new connections kept going to it (l589: 91 and 84
// failed probes against 5 and 1).
//
// The two cases differ in how many links are silent together. With the key a
// path skips the 3 s when the evidence is strong (l591Strong): most of all
// its links were reading until just now and have writes unanswered, or half
// of the links of every path of the same Iran IP at once. Rules 1-5 and 7
// hold as before; weak evidence (a few links) waits its 3 s as before.
//
// The share is of all live links of the path, not of those that read lately:
// under loss only 2-6 of a path's 11 links may have read in the last 2 s, and
// a share of those flapped (lab l591 G1, G2: 32 marks -> 88). In a dark
// 12-16 of 15-17 links were unanswered 0.4 s after it began.
var l591On atomic.Bool

// l591Dbg (HS2_L591_DBG=1, lab only): one line per tick for a path that rule
// 6 holds back.
var l591Dbg = envBoolDefault("HS2_L591_DBG", false)

func init() {
	l591On.Store(envBoolDefault("HS2_L591_STALLFAST", true))
	l591Never.Store(envBoolDefault("HS2_L591_NEVERREAD", true))
}

// l591Never (HS2_L591_NEVERREAD, default on, Iran, no wire change): a new connection does
// not start on a link that has read nothing yet while another link has. A
// link that joined the pool just before its path went dark owes no answer and
// has no users, so the pick sent every new connection to it; and as the
// exit's info had not come over it either, none of them could be rescued. In
// l589 D1 and D2 all 91 and 83 of the 84 failed probes sat on one such link
// each. A live link has read within one RTT, so on a sound net the key moves a
// first sub for that long only.
var l591Never atomic.Bool

// l591Moved: first subs moved off a link that never read (l573FirstPick).
var l591Moved atomic.Uint64

// l591Unread: the key is on and ml has not read a byte yet.
func l591Unread(ml *managedLink) bool {
	return l591Never.Load() && rescueOn.Load() && ml.mtr != nil && ml.mtr.lastRd.Load() == 0
}

// l591Fast counts the marks that skipped rule 6's hold.
var l591Fast atomic.Uint64

const (
	l591MinPend = 6  // silent links with unanswered writes on one path, at least
	l591Pct     = 60 // ... and this share of the path's links
	l591IPMin   = 8  // or on all paths of the Iran IP together, at least
	l591IPPct   = 50 // ... and this share of their links
)

// l591Strong sets strong on the candidates whose evidence is wide. Only links
// that read within b399Live of now count (fresh): what is left of an older
// cut never makes it strong. st is b399Judge's result, so every path in it is
// silent as a whole.
func l591Strong(st map[string]b399PathSt, obs []b399Obs) {
	if len(st) == 0 {
		return
	}
	type ipSt struct {
		paths, fresh, links int
		up                  bool // some path of the IP is not a candidate
	}
	seen := map[string]bool{}
	ips := map[string]*ipSt{}
	for _, o := range obs {
		if o.path == "" || seen[o.path] {
			continue
		}
		seen[o.path] = true
		ip := pathHost(o.path)
		v := ips[ip]
		if v == nil {
			v = &ipSt{}
			ips[ip] = v
		}
		s, cand := st[o.path]
		v.paths++
		v.fresh += s.fresh
		v.links += s.links
		v.up = v.up || !cand || s.fresh < 2
	}
	for p, s := range st {
		v := ips[pathHost(p)]
		s.strong = s.fresh >= l591MinPend && s.fresh*100 >= s.links*l591Pct ||
			v != nil && v.paths >= 2 && !v.up && v.fresh >= l591IPMin && v.fresh*100 >= v.links*l591IPPct
		st[p] = s
	}
}

func (m *LinkManager) l591Trace(p string, s b399PathSt, now int64) {
	m.log("l591 dbg held %s pend %d fresh %d live %d links %d quiet %s strong %v",
		p, s.pend, s.fresh, s.live, s.links, time.Duration(now-s.maxRd).Round(time.Millisecond), s.strong)
}
