package engine

import (
	"errors"
	"io"
	"sync/atomic"

	"github.com/xtaci/smux"
)

// l528 (HS2_L528_RSTFLUSH, default on; "0" = the rc15p8 behaviour): an exit
// connection that ends with an RST (end(err, true): the destination reset
// it, a lost copy, a gap) queues the RST record on each live sub and lets
// that sub's writer close it once the record is out (closeAfter, at most
// mRSTWait). But end() then ran b322Died, which closed the smux stream of
// every registered sub not closed yet — the RST-pending ones included —
// from its own goroutine, racing the writer. When the close won, the RST
// was never written: Iran read a bare EOF on every sub and logged "every
// sub died" (and could start a rescue-rst join) instead of "reset by
// peer". Lab l527/l528 (destination resetting ~20 conns/s): Iran 638 "every
// sub died" vs 544 "reset by peer" with the exit sending an RST for all
// 1198; trace: exit "end err=mconn: aborted rst=true", its two subs dead
// with "read/write on closed pipe" 0.1 ms later, Iran's subs EOF, no RST.
// (The pre-b322 watcher goroutine closed the stream on the conn's death
// the same way.)
//
// With the key on, end() hands b322Died the streams of the subs whose RST
// is pending: b322Died leaves them registered-and-unfired; they close from
// their writer after the RST (or from end's mRSTWait timer), and the
// close's onClose runs their bookkeeping exactly once (b322Ent.fire). The
// user's outcome is unchanged (a reset either way); Iran now sees why.
// No wire change: mRecRst is a base record every peer reads.
var l528RstFlush atomic.Bool

func init() { l528RstFlush.Store(envBoolDefault("HS2_L528_RSTFLUSH", true)) }

var l528Stat struct {
	kept atomic.Uint64 // exit subs left to their RST writer instead of closed by b322Died
}

// l528Keep: the RST-pending exit streams end() hands b322Died.
type l528Keep []*smux.Stream

// l528RstStream: the exit smux stream under an RST-pending sub (nil: not
// an exit stream, or the key off).
func l528RstStream(s *msub) *smux.Stream {
	if !l528RstFlush.Load() {
		return nil
	}
	if ec, ok := s.rw.(exitCountedStream); ok {
		return ec.Stream
	}
	return nil
}

// l528 finding 2 (counter only, no behaviour change): the exit's tun_lost on
// the 2-4 MB burst downloads of a fault-free lab is not data loss. Lab l528 E
// (HS2_L480C_DBG + trace on 2091): all 12 were "cause=EOF lost=false
// hole=true subs=1 rfin=true peerFin=true wclosed=true": the user had read
// every byte and closed, Iran ended clean (errMConnClosed, rst=false) and
// closed its two subs bare; the exit read the first sub's EOF while the
// second, its hedge sub with a recent hole, was still attached, and took
// the "only copy lost" branch (errMConnLost, RST to an Iran conn already
// gone). With the other sub's EOF first the same end is "peer closed
// (every sub ended after its FIN)". l527's counter now files these as
// tun_finrace instead of tun_lost, so tun_lost keeps meaning a real loss.

// l528FinRaceLocked (subDied's lost branch, under m.mu): the dead sub ended
// with a plain EOF after both FINs and the peer's whole stream was read.
func (m *mConn) l528FinRaceLocked(cause error) bool {
	if !m.peerFin || !m.wclosed || !errors.Is(cause, io.EOF) {
		return false
	}
	r := &m.r
	r.mu.Lock()
	fin := r.fin
	r.mu.Unlock()
	return fin
}
