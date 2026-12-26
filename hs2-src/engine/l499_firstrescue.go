package engine

import "sync/atomic"

// l499b first rescue (HS2_L499_FIRSTRESCUE, default on since rc15p5, =0 off; Iran only, no
// wire change: it reuses b459's hedge role).
//
// Lab l499b (lab3, HS2_MCONN_TRACE on the probe port, ordinary fault): every
// ~5 s light sample is a probe opened 0.2-0.45 s after a blackhole began
// whose first sub AND hedge both landed on blackholed links (at open already
// rdAge 226-414 ms, unacked 7-25, lost > 0). At 1.2 s b449's dark open
// ("receive silent, every sub's link dark: open one") put a third sub on a
// live link and resent the 5-byte request there — but as a plain JOIN: the
// exit had never seen the connection (its first and hedge subs were inside
// the blackhole), so the join waited for them and the exit opened the
// connection only when the blackhole ended (Kharej "tracing" at 4.8-5.2 s);
// one probe ended in a reset at 6.3 s.
//
// With the key, a dark open of a connection that has received nothing yet
// and whose hedge made the exit first-or-join capable (m.h3: the exit
// announces capExtLiteHedge) goes with the hedge role (hedgeMark): the exit
// creates the connection from it when it does not know the id (b459/b466
// machinery; the late first/hedge subs then join), and the early buffer
// replays the request from byte 0 on it.

var l499FirstRescueOn atomic.Bool

func init() { l499FirstRescueOn.Store(envBoolDefault("HS2_L499_FIRSTRESCUE", true)) }

var l499FirstRescueN atomic.Uint64 // dark opens sent as first-or-join

// l499FirstRescueLocked (b449DarkOpenLocked, under m.mu): avoid plus the
// hedge mark when the key is on, the connection is hedge3-capable and has
// received nothing.
func (m *mConn) l499FirstRescueLocked(avoid []any) []any {
	if !l499FirstRescueOn.Load() || !m.h3 || !m.iran {
		return avoid
	}
	if _, ok := takeHedgeMark(avoid); ok {
		return avoid
	}
	r := &m.r
	r.mu.Lock()
	recvd := r.next
	r.mu.Unlock()
	if recvd != 0 {
		return avoid
	}
	l499FirstRescueN.Add(1)
	l499LogStart()
	m.tr.ev("l499: nothing received yet: the dark open goes as first-or-join (hedge role)")
	return m.l666MarkAvoid(append(avoid, hedgeMark{})) // HS2_L666_EARLYLANE
}
