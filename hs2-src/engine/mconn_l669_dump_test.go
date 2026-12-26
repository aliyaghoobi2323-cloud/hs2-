package engine

import (
	"bytes"
	"log"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

// l669Log: ردپای دو سوی یک جفت آزمون در حافظه (L669_TRACE=1)، تنها هنگام
// ماندن چاپ می‌شود.
type l669Log struct {
	mu sync.Mutex
	b  bytes.Buffer
	on bool
}

func (l *l669Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func l669TraceLog(t *testing.T) *l669Log {
	l := &l669Log{on: os.Getenv("L669_TRACE") == "1" && mtraceOn}
	if l.on {
		fl := log.Flags()
		log.SetFlags(fl | log.Lmicroseconds)
		log.SetOutput(l)
		t.Cleanup(func() { log.SetOutput(os.Stderr); log.SetFlags(fl) })
	}
	return l
}

func (l *l669Log) start(ms ...*mConn) {
	if !l.on {
		return
	}
	l.mu.Lock()
	l.b.Reset()
	l.mu.Unlock()
	for _, m := range ms {
		m.tr.mu.Lock()
		m.tr.enableLocked("l669")
		m.tr.mu.Unlock()
	}
}

// l669Dump: وضع دو سو، ردپا و پشتهٔ همهٔ گوروتین‌ها.
func l669Dump(t *testing.T, l *l669Log, ms ...*mConn) {
	for _, m := range ms {
		m.r.mu.Lock()
		t.Logf("iran=%v recv: next %d ready %d ooo %d fin %v@%d closed %v dead %v", m.iran, m.r.next, m.r.readyBytes, m.r.oooBytes, m.r.fin, m.r.finOff, m.r.closed, m.r.dead)
		m.r.mu.Unlock()
		m.mu.Lock()
		t.Logf("iran=%v: ended %v err %v closing %v wclosed %v peerFin %v sendOff %d mode %v lightOpening %v rstPhase %d rstHold %v grace %v orphan %d stN %d subs %d",
			m.iran, m.ended, m.err, m.closing, m.wclosed, m.peerFin, m.sendOff, m.mode, m.lightOpening, m.rstPhase, m.rstHold, m.graceUntil, len(m.orphan), m.stN, len(m.subs))
		for _, s := range m.subs {
			t.Logf("  sub %d dead %v retired %v closeHS %v closeDone %v closeAfter %v q %d (%d B) cur %v gated %v loops %d heard %v ago", s.idx, s.dead, s.retired, s.closeHS, s.closeDone, s.closeAfter, len(s.q), s.qBytes, s.cur != nil, s.gated, s.loops,
				time.Duration(monoNano(time.Now())-s.lastRecv.Load()))
		}
		m.mu.Unlock()
	}
	if l.on {
		l.mu.Lock()
		t.Logf("trace:\n%s", l.b.String())
		l.mu.Unlock()
	}
	b := make([]byte, 4<<20)
	t.Logf("stacks:\n%s", b[:runtime.Stack(b, true)])
}
