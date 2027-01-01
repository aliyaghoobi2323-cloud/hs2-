package engine

// l525 latency budget trace (HS2_L525_TRACE=1, lab only, default off): for the
// mConns of one port (HS2_L525_TRACE_PORT, default 2090 = the lab probe), the
// wall-clock (UnixNano) time of each stage of the first request/response, one
// line per side:
//
//	Iran: a accept (serveUserMConn), o first sub open, w first app Write (the
//	request), x0/x1 before/after the first data write to a sub (raw or records:
//	x0-w = sub writer queue, x1-x0 = smux/TLS write), r first data received
//	(the response); logged at r.
//	Exit: s first sub served (before the hedge8 wait), h mConn made, R first
//	request data received, D target dialed, w first target bytes (the
//	response), x0/x1 as on Iran; logged at x1.
//
// via = the remote address of the sub link that carried x1 (the path).
// Lab netns put both ends on one host, so the two sides share the clock.

import (
	"log"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

var (
	l525On   = os.Getenv("HS2_L525_TRACE") == "1"
	l525Port = func() int {
		if p, err := strconv.Atoi(os.Getenv("HS2_L525_TRACE_PORT")); err == nil && p > 0 {
			return p
		}
		return 2090
	}()
)

type l525T struct {
	id                       uint64
	iran                     bool
	role                     byte
	a, o, s, h, w, x0, x1, r atomic.Int64
	reqR, dial               atomic.Int64
	via                      atomic.Value // string
	logged                   atomic.Bool
	l80                      *l80Rec  // the l559 probe's record: no l525 line (l80_slowprobe.go)
	l80x                     *l80Conn // ... on the exit
}

func l525Now() int64 { return time.Now().UnixNano() }

// l525Start turns the trace on for mc (port matches); t0 is the accept (Iran)
// or the first sub served (exit).
func (m *mConn) l525Start(port int, t0 time.Time, role byte) *l525T {
	if !l525On || port != l525Port || m == nil {
		return nil
	}
	t := &l525T{id: m.id, iran: m.iran, role: role}
	if m.iran {
		t.a.Store(t0.UnixNano())
		t.o.Store(l525Now())
	} else {
		t.s.Store(t0.UnixNano())
		t.h.Store(l525Now())
	}
	m.l5.Store(t)
	return t
}

func l525Mark(t *l525T, p *atomic.Int64) {
	if t != nil {
		p.CompareAndSwap(0, l525Now())
	}
}

func (m *mConn) l525Write() {
	if t := m.l5.Load(); t != nil {
		l525Mark(t, &t.w)
	}
}

func (m *mConn) l525Dial() {
	if t := m.l5.Load(); t != nil {
		l525Mark(t, &t.dial)
	}
}

// l525On0 is l525Now when the trace runs for m (0 otherwise, no clock read).
func (m *mConn) l525On0() int64 {
	if m.l5.Load() == nil {
		return 0
	}
	return l525Now()
}

// l525Wire brackets the first data write to a sub's stream rw.
func (m *mConn) l525Wire(t0 int64, rw any) {
	t := m.l5.Load()
	if t == nil || t0 == 0 || t.w.Load() == 0 { // off, or control records before the app wrote anything
		return
	}
	if !t.x1.CompareAndSwap(0, l525Now()) {
		return
	}
	t.x0.Store(t0)
	if t.l80 != nil {
		t.l80.sent()
		return
	}
	if t.l80x != nil {
		t.l80x.sent(t, rw)
		return
	}
	if a, ok := rw.(interface{ RemoteAddr() net.Addr }); ok && a.RemoteAddr() != nil {
		t.via.Store(a.RemoteAddr().String())
	}
	if !t.iran {
		t.emit()
	}
}

// l525Rx marks the first data received.
func (m *mConn) l525Rx() {
	t := m.l5.Load()
	if t == nil {
		return
	}
	if t.iran {
		if t.r.CompareAndSwap(0, l525Now()) {
			t.emit()
		}
	} else {
		t.reqR.CompareAndSwap(0, l525Now())
	}
}

func (t *l525T) emit() {
	if t.l80 != nil || t.l80x != nil {
		return
	}
	if !t.logged.CompareAndSwap(false, true) {
		return
	}
	v, _ := t.via.Load().(string)
	if t.iran {
		log.Printf("l525 ir id=%d a=%d o=%d w=%d x0=%d x1=%d r=%d via=%s", t.id, t.a.Load(), t.o.Load(), t.w.Load(), t.x0.Load(), t.x1.Load(), t.r.Load(), v)
	} else {
		log.Printf("l525 kh id=%d role=%d s=%d h=%d R=%d D=%d w=%d x0=%d x1=%d via=%s", t.id, t.role, t.s.Load(), t.h.Load(), t.reqR.Load(), t.dial.Load(), t.w.Load(), t.x0.Load(), t.x1.Load(), v)
	}
}
