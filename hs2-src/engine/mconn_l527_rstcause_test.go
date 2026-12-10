package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestL527ReadErrKind(t *testing.T) {
	rst := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	if k := l527ReadErrKind(rst); k != l527DstReset {
		t.Fatalf("reset: %d", k)
	}
	tmo := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	if k := l527ReadErrKind(tmo); k != l527DstTimeout {
		t.Fatalf("timeout: %d", k)
	}
	if k := l527ReadErrKind(fmt.Errorf("w: %w", errors.New("other"))); k != l527DstErr {
		t.Fatalf("other: %d", k)
	}
}

func l527Get(sent bool, key string) uint64 {
	s, r := l527Snap()
	if sent {
		return s[key]
	}
	return r[key]
}

// Each RST end lands in its cause / size / class cell; clean ends and ends
// without an RST are not counted; the peer's RST goes to recv by hint.
func TestL527EndCause(t *testing.T) {
	mk := func(lite bool, sent uint64) *mConn {
		mc := newMConnExit(527)
		mc.mu.Lock()
		mc.lite, mc.heavy, mc.sendOff = true, !lite, sent
		mc.mu.Unlock()
		return mc
	}
	type tc struct {
		cause   int32
		err     error
		lite    bool
		size    uint64
		key     string
		wclosed bool
		recv    bool
	}
	cases := []tc{
		{l527DstReset, errMConnAborted, true, 100, "dst_reset/lt4k/lite", false, false},
		{l527DstTimeout, errMConnAborted, false, 5000, "dst_timeout/lt64k/heavy", false, false},
		{l527HalfIdle, errMConnAborted, true, 70 << 10, "half_idle/lt1m/lite", false, false},
		{l527HalfCut, errMConnAborted, false, 2 << 20, "half_cut/ge1m/heavy", false, false},
		{l527None, errMConnAborted, true, 0, "close_wait/lt4k/lite", false, false},
		{l527DstReset, errMConnLost, true, 0, "tun_lost/lt4k/lite", false, false}, // the tunnel's end wins over a stale cause
		{l527None, errMConnSubsDied, true, 0, "tun_subs/lt4k/lite", false, false},
		{l527None, errMConnGap, true, 0, "tun_gap/lt4k/lite", false, false},
		{l527None, errMConnClosed, true, 0, "tun_unsent/lt4k/lite", false, false},
		{l527None, errMConnProto, true, 0, "tun_other/lt4k/lite", false, false},
		{l527None, errMConnReset, true, 10, "open/lt4k/lite", false, true},
		{l527None, errMConnReset, false, 1 << 20, "wfin/ge1m/heavy", true, true},
	}
	for _, c := range cases {
		before := l527Get(!c.recv, c.key)
		mc := mk(c.lite, c.size)
		mc.mu.Lock()
		mc.wclosed = c.wclosed
		mc.mu.Unlock()
		if c.cause != l527None {
			mc.noteRstCause(c.cause)
		}
		mc.end(c.err, !c.recv)
		if got := l527Get(!c.recv, c.key) - before; got != 1 {
			t.Fatalf("%s: +%d", c.key, got)
		}
	}
	// not counted: a clean close, an error end without an RST
	s0, r0 := l527Snap()
	mk(true, 0).end(errMConnClosed, false)
	mk(true, 0).end(errMConnSubsDied, false)
	s1, r1 := l527Snap()
	if fmt.Sprint(s0) != fmt.Sprint(s1) || fmt.Sprint(r0) != fmt.Sprint(r1) {
		t.Fatalf("counted: %v -> %v / %v -> %v", s0, s1, r0, r1)
	}
	line := l527Line()
	if !strings.Contains(line, "sent ") || !strings.Contains(line, " dst_reset/lt4k/lite=") ||
		!strings.Contains(line, " · recv ") || !strings.Contains(line, " wfin/ge1m/heavy=") || strings.Contains(line, "=0") {
		t.Fatalf("line %q", line)
	}
	b, _ := json.Marshal(MConnObserved())
	if !strings.Contains(string(b), `"RstSent":{`) || !strings.Contains(string(b), `"half_cut/ge1m/heavy":`) {
		t.Fatalf("snap %s", b)
	}
}

// l527Fake is a stream that records the relay's cause and its abort.
type l527Fake struct {
	mu      sync.Mutex
	cause   int32
	aborted bool
	closed  chan struct{}
	once    sync.Once
}

func (f *l527Fake) Read(p []byte) (int, error) { <-f.closed; return 0, io.EOF }
func (f *l527Fake) Write(p []byte) (int, error) {
	return len(p), nil
}
func (f *l527Fake) Close() error { f.once.Do(func() { close(f.closed) }); return nil }
func (f *l527Fake) noteRstCause(c int32) {
	f.mu.Lock()
	f.cause = c
	f.mu.Unlock()
}
func (f *l527Fake) abort() {
	f.mu.Lock()
	f.aborted = true
	f.mu.Unlock()
}

type l527Local struct {
	err  error
	once sync.Once
	c    chan struct{}
}

func (l *l527Local) Read(p []byte) (int, error) { return 0, l.err }
func (l *l527Local) Write(p []byte) (int, error) {
	return len(p), nil
}
func (l *l527Local) Close() error { return nil }

// relayStreamHC hands the destination's read error to the stream as the
// cause, before the abort.
func TestL527RelayCause(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int32
	}{
		{&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, l527DstReset},
		{&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, l527DstTimeout},
		{errors.New("boom"), l527DstErr},
	} {
		st := &l527Fake{closed: make(chan struct{})}
		done := make(chan struct{})
		go func() {
			relayStreamHC(&l527Local{err: c.err}, st, nil, hcOff)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("relay stuck")
		}
		st.mu.Lock()
		got, ab := st.cause, st.aborted
		st.mu.Unlock()
		if got != c.want || !ab {
			t.Fatalf("%v: cause %d aborted %v", c.err, got, ab)
		}
	}
}
