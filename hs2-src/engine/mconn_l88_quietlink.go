package engine

import (
	"fmt"
	"sync/atomic"
)

// l88 HS2_L88_QUIETLINK (default on, =0 off; Iran, no wire change): a raw
// connection whose link died waits for a link that is heard.
//
// With one Iran IP left the rescue takes only a link that read something in
// the last l590Fresh (200 ms): the others may share the dead link's fate. In a
// quiet tunnel no link reads that often, so all l597Tries tries were given up
// before an open, 0.9 s after the death, and every raw connection of the link
// ended with three healthy links beside it (TestL82LinkDeath: 27-38 of 100
// runs on rc15p36 and rc15p37; l590Stat.none was 3 x the connections lost).
//
// A given-up try now costs nothing: Iran looks again every l590Fresh until a
// link is heard (its own pings and the l559 probes see to that) or l597Hold/2
// is over; the exit already holds the connection for l597Hold. A tunnel with
// another live Iran IP never comes here.
//
// HS2_L88_UPFIRST (default on, =0 off; Iran, no wire change): an upload whose
// raw first sub went onto a link that had just died. The exit never saw the
// connection, so the rescue has to open it there (role 4, "fresh"), and that
// needs every byte written. A fast upload fills the stream's first window,
// 256 KB, at once: the ring held the last 128 KB of it, and the writer, blocked
// on the full window, kept wmu, which alone read as "not fresh". The rescue
// went out as a plain join, waited mconnJoinWait (5 s) at the exit for a first
// sub that never came and got an RST (lab st88: no line of the connection at
// the exit, Iran "RESCUE(262132,0)" 0.2 s and "reset by peer" 5.28 s after the
// open; 2 in 1000 uploads of a run with a path cut).
// Now the ring covers that first window while the exit has read nothing of it
// (from ul268's budget; refused: as before), and a blocked writer is asked by
// the ring's own count. The exit opens the destination once: a connection it
// knows is joined, a first sub that comes later is turned away by its id.
var l88Quiet, l88Up atomic.Bool

// l88UpCap: the peer's first stream window (smux v2): what can be written before
// the exit reads anything.
const l88UpCap = 256 << 10

var l88Stat struct {
	waited atomic.Uint64 // connections that found no heard link at first
	saved  atomic.Uint64 // of them: rescued later
	grown  atomic.Uint64 // UPFIRST: rings that were given the first window
	fresh  atomic.Uint64 // UPFIRST: rescues that open the connection although the writer blocks
}

func init() {
	l88Quiet.Store(envBoolDefault("HS2_L88_QUIETLINK", true))
	l88Up.Store(envBoolDefault("HS2_L88_UPFIRST", true))
}

func l88LogPart() string {
	return fmt.Sprintf(" · l88 quietlink %v waited %d saved %d upfirst %v grown %d fresh %d", l88Quiet.Load(), l88Stat.waited.Load(), l88Stat.saved.Load(),
		l88Up.Load(), l88Stat.grown.Load(), l88Stat.fresh.Load()) + l88RingLogPart() + l88ReplyLogPart()
}

// l88UpKeep (writeRaw, under wmu, before the write: it may block until the
// rescue): n more bytes go out.
func (m *mConn) l88UpKeep(n int) {
	r := &m.ring
	if !r.u268 || !r.on || r.kWant >= l88UpCap || !l88Up.Load() || m.rawRecvd.Load() != 0 {
		return
	}
	sent := int(m.rawSent.Load())
	if sent >= l88UpCap || sent+n <= rescueRingCap() || r.n < sent {
		return
	}
	if _, c, ok := darkcallMarks(m.raw1); ok && c != 0 {
		return // the exit read some: it knows the connection
	}
	r.kWant = l88UpCap
	l88Stat.grown.Add(1)
}

// l88UpWhole (rescueStart, the writer holds wmu): the ring holds every byte
// written so far; what the blocked write still counts is added before the
// rescue reads the ring (cutRaw).
func (m *mConn) l88UpWhole() bool {
	if sent := m.rawSent.Load(); !l88Up.Load() || sent > l88UpCap || m.ring.uHeld.Load() < sent {
		return false
	}
	l88Stat.fresh.Add(1)
	return true
}
