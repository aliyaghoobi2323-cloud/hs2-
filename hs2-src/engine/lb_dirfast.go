package engine

import (
	"os"
	"time"
)

// l103 HS2_L103_FASTDIR (default on, =0 off; Kharej only): dir=auto leaves a
// reverse direction that died.
//
// Until now only a failed dial said so (Failed). Established links hold their
// places while they are dead, and no dial is made, until smux gives them up
// after 20 s; then the dial fails after another 8 s: 28 s. Only when a dial
// happened to be under way at the cut did it take 8 s.
//
// Here the links say it themselves: data waits on the path's links and not one
// of them had anything acknowledged for DirQuiet. That is a suspicion, no more:
// a pause of the route looks the same. Kharej then sends two transfers at once
// (ProbeFall, 4 s) in reverse, and, when Iran takes a probe on its parked
// connections, one the other way. The path changes only when both failed, the
// other one did not, and the links still stand.
//
// A path whose carrier is closed is not looked at here: DirFall does that.
var dirFast = os.Getenv("HS2_L103_FASTDIR") != "0"

const (
	DirQuiet = 2500 * time.Millisecond // HS2_L103_FASTDIR: quiet for this long is a suspicion
	DirAgain = 5 * time.Second         // after a suspicion that was wrong
)

// DirFast reports whether the early look is on.
func DirFast() bool { return dirFast }

type ackSeen struct {
	acked uint64
	at    time.Time // when it last moved, or nothing waited
}

// AckWatch follows what the exit's plain links have had acknowledged. One
// goroutine uses it.
type AckWatch struct{ m map[any]ackSeen }

// quietLink is one link's reading.
type quietLink struct {
	key   any
	path  string
	acked uint64
	waits bool
}

// Quiet reads the links: "exitIP>iranIP" -> for how long data has waited on
// the path's reverse links with nothing acknowledged on any of them. Paths
// where something moved, or nothing waits, are not in it.
func (w *AckWatch) Quiet(b *LB, now time.Time) map[string]time.Duration {
	type one struct {
		quietLink
		f func() (tcpStat, bool)
	}
	var ls []one
	b.mu.Lock()
	for k, h := range b.hooks {
		if _, ok := b.held[k]; ok && h.mtr != nil && h.stats != nil && !h.mtr.udp && !h.mtr.split && !h.mtr.direct {
			ls = append(ls, one{quietLink{key: k, path: h.mtr.path}, h.stats})
		}
	}
	b.mu.Unlock()
	rs := make([]quietLink, 0, len(ls))
	for _, l := range ls {
		if st, ok := l.f(); ok {
			l.acked, l.waits = st.bytesAcked, st.unacked > 0 || st.notsent > 0 || st.backoff > 0
			rs = append(rs, l.quietLink)
		}
	}
	return w.step(rs, now)
}

func (w *AckWatch) step(rs []quietLink, now time.Time) map[string]time.Duration {
	next := make(map[any]ackSeen, len(rs))
	out := map[string]time.Duration{}
	moved := map[string]bool{}
	for _, r := range rs {
		o, had := w.m[r.key]
		if !had || !r.waits || r.acked != o.acked {
			if had && r.acked != o.acked {
				moved[r.path] = true
			}
			o = ackSeen{r.acked, now}
		}
		next[r.key] = o
		if d := now.Sub(o.at); r.waits && d > out[r.path] {
			out[r.path] = d
		}
	}
	// a link that stands beside one that moves is that link's own trouble
	for k := range moved {
		delete(out, k)
	}
	for _, r := range rs { // ... also when it moved a moment ago
		if o := next[r.key]; r.waits && out[r.path] > now.Sub(o.at) && now.Sub(o.at) > 0 {
			out[r.path] = now.Sub(o.at)
		}
	}
	w.m = next
	return out
}

// FastCan: path local>remote is on auto, runs in reverse for a while and has a
// connection from Iran to change to. probe: Iran takes a probe on it.
func (h *DirectHub) FastCan(local, remote string) (can, probe bool) {
	if h == nil {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p == nil || p.want != DirAuto || p.direct || p.udp || len(p.q) == 0 || h.now().Sub(p.since) < directBackMax {
		return false, false
	}
	return true, p.q[len(p.q)-1].probe
}

// FastTurn changes the path to direct, if FastCan still holds.
func (h *DirectHub) FastTurn(local, remote, why string) bool {
	if can, _ := h.FastCan(local, remote); !can {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	k, p := h.pathLocked(local, remote)
	if p == nil || p.want != DirAuto || p.direct {
		return false
	}
	p.autoState(h.now())
	h.flipLocked(k, p, h.now(), why)
	return true
}

// HasAuto: some path is on auto.
func (h *DirectHub) HasAuto() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.m {
		if p.want == DirAuto {
			return true
		}
	}
	return false
}

// PathKey is "exitIP>iranIP", also for a path by the default route.
func (h *DirectHub) PathKey(local, remote string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	k, _ := h.pathLocked(local, remote)
	return k
}
