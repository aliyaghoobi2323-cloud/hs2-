package engine

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
)

// l527 (always on, counters only; no behaviour change, no wire change): why
// conns end with an RST. "sent": every end that resets the peer (on the exit:
// the RST Iran's user sees as "reset by peer"), by cause, conn size (bytes
// both ways) and class (heavy: m.heavy, detected heavy by rate or standing
// queue on this side's sending direction — the exit's is the download; else
// lite. Not the HS2_MCONN=lite mode, which every conn has, nor b461's
// > hedge3Bytes, which the size bucket already says). "recv": ends by the peer's
// RST (errMConnReset); the peer's cause is not on the wire, so the only hint
// is whether this side had already sent its FIN (wfin: the user half-closed
// its upload, so the peer's abort was in its half-closed wait or a
// destination error after it) or not (open). Logged with "b461 ends:" as
// "l527 rstcause:" (non-zero cells only) and in the status JSON.
//
// The relay's cause (relayStreamHC) on the exit, where local is the
// destination (xray): dst_reset (ECONNRESET reading it), dst_timeout (a read
// deadline), dst_err (any other read error), half_idle (half-closed, no
// progress for halfCloseIdle), half_cut (half-closed, the other direction cut
// or the stream died). Without a relay cause: close_wait (closeWaitEnd, the
// edge), and the tunnel's own: tun_lost, tun_subs (every sub died), tun_gap,
// tun_unsent (closed with bytes unsent), tun_other (a bad record, ...).
const (
	l527None = iota
	l527DstReset
	l527DstTimeout
	l527DstErr
	l527HalfIdle
	l527HalfCut
	l527CloseWait
	l527TunLost
	l527TunSubs
	l527TunGap
	l527TunUnsent
	l527TunOther
	l527TunFinRace // l528: tun_lost from a sub EOF after both FINs (the peer ended clean first)
	l527NCause
)

var l527CauseName = [l527NCause]string{"none", "dst_reset", "dst_timeout", "dst_err", "half_idle", "half_cut",
	"close_wait", "tun_lost", "tun_subs", "tun_gap", "tun_unsent", "tun_other", "tun_finrace"}

// size buckets: bytes both ways
var l527SizeName = [4]string{"lt4k", "lt64k", "lt1m", "ge1m"}

var l527ClassName = [2]string{"lite", "heavy"}

var l527HintName = [2]string{"open", "wfin"}

var l527Stat struct {
	sent [l527NCause][4][2]atomic.Uint64
	recv [2][4][2]atomic.Uint64
}

func l527Size(n uint64) int {
	switch {
	case n < 4<<10:
		return 0
	case n < 64<<10:
		return 1
	case n < 1<<20:
		return 2
	}
	return 3
}

// l527ReadErrKind: a relay read error (not io.EOF) as a cause.
func l527ReadErrKind(err error) int32 {
	if errors.Is(err, syscall.ECONNRESET) {
		return l527DstReset
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return l527DstTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return l527DstTimeout
	}
	return l527DstErr
}

// noteRstCause (relayStreamHC, before abort): the relay's cause for the RST.
func (m *mConn) noteRstCause(c int32) { m.l527Cause.Store(c) }

// l527EndLocked (end, under m.mu).
func (m *mConn) l527EndLocked(err error, rst bool) {
	if !rst && err != errMConnReset {
		return
	}
	n := m.sendOff
	r := &m.r
	r.mu.Lock()
	n += r.next
	r.mu.Unlock()
	sz, cl := l527Size(n), 0
	if m.heavy {
		cl = 1 // detected heavy (rate / standing queue) on this side's sending direction
	}
	if !rst {
		h := 0
		if m.wclosed {
			h = 1
		}
		l527Stat.recv[h][sz][cl].Add(1)
		return
	}
	c := m.l527Cause.Load()
	if c == l527None || err != errMConnAborted {
		switch err {
		case errMConnAborted:
			c = l527CloseWait
		case errMConnLost:
			c = l527TunLost
			if m.l528FinRace {
				c = l527TunFinRace // l528 (mconn_l528_rstflush.go)
			}
		case errMConnSubsDied:
			c = l527TunSubs
		case errMConnGap:
			c = l527TunGap
		case errMConnClosed:
			c = l527TunUnsent
		default:
			c = l527TunOther
		}
	}
	l527Stat.sent[c][sz][cl].Add(1)
}

// l527Snap: the non-zero cells, "cause/size/class" (recv: "hint/size/class");
// nil when all are zero.
func l527Snap() (sent, recv map[string]uint64) {
	for c := range l527Stat.sent {
		for s := range l527Stat.sent[c] {
			for k := range l527Stat.sent[c][s] {
				if v := l527Stat.sent[c][s][k].Load(); v != 0 {
					if sent == nil {
						sent = map[string]uint64{}
					}
					sent[l527CauseName[c]+"/"+l527SizeName[s]+"/"+l527ClassName[k]] = v
				}
			}
		}
	}
	for h := range l527Stat.recv {
		for s := range l527Stat.recv[h] {
			for k := range l527Stat.recv[h][s] {
				if v := l527Stat.recv[h][s][k].Load(); v != 0 {
					if recv == nil {
						recv = map[string]uint64{}
					}
					recv[l527HintName[h]+"/"+l527SizeName[s]+"/"+l527ClassName[k]] = v
				}
			}
		}
	}
	return
}

// l527Line: "sent k=n ... · recv k=n ..." in a fixed order, non-zero only;
// "" when all are zero.
func l527Line() string {
	var b strings.Builder
	part := func(name string, f func(w io.Writer) bool) {
		var p strings.Builder
		if !f(&p) {
			return
		}
		if b.Len() > 0 {
			b.WriteString(" · ")
		}
		b.WriteString(name)
		b.WriteString(p.String())
	}
	part("sent", func(w io.Writer) bool {
		got := false
		for c := range l527Stat.sent {
			for s := range l527Stat.sent[c] {
				for k := range l527Stat.sent[c][s] {
					if v := l527Stat.sent[c][s][k].Load(); v != 0 {
						fmt.Fprintf(w, " %s/%s/%s=%d", l527CauseName[c], l527SizeName[s], l527ClassName[k], v)
						got = true
					}
				}
			}
		}
		return got
	})
	part("recv", func(w io.Writer) bool {
		got := false
		for h := range l527Stat.recv {
			for s := range l527Stat.recv[h] {
				for k := range l527Stat.recv[h][s] {
					if v := l527Stat.recv[h][s][k].Load(); v != 0 {
						fmt.Fprintf(w, " %s/%s/%s=%d", l527HintName[h], l527SizeName[s], l527ClassName[k], v)
						got = true
					}
				}
			}
		}
		return got
	})
	return b.String()
}
