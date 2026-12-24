package engine

import (
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l603Stream: the link side of a relay; what is sent to in reaches local.
type l603Stream struct {
	in   chan []byte // closed: io.EOF
	die  chan struct{}
	once sync.Once
	here bool
}

func newL603Stream() *l603Stream {
	return &l603Stream{in: make(chan []byte, 8), die: make(chan struct{})}
}
func (s *l603Stream) Read(p []byte) (int, error) {
	select {
	case b, ok := <-s.in:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, b), nil
	case <-s.die:
		return 0, io.ErrClosedPipe
	}
}
func (s *l603Stream) Write(p []byte) (int, error) { return len(p), nil }
func (s *l603Stream) CloseWrite() error           { return nil }
func (s *l603Stream) Close() error                { s.once.Do(func() { close(s.die) }); return nil }
func (s *l603Stream) GetDieCh() <-chan struct{}   { return s.die }
func (s *l603Stream) ClosedHere() bool            { return s.here }

func l603Pair(t *testing.T) (app, local *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	l, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); l.Close() })
	return c.(*net.TCPConn), l.(*net.TCPConn)
}

func l603Key(t *testing.T, on bool) {
	t.Helper()
	o, se := l603StopOn.Load(), smux.SessEndErr.Load()
	l603StopOn.Store(on)
	t.Cleanup(func() { l603StopOn.Store(o); l603Stopping.Store(false); smux.SessEndErr.Store(se) })
}

func l603Read(t *testing.T, app net.Conn, want int) {
	t.Helper()
	app.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(app, make([]byte, want)); err != nil {
		t.Fatal(err)
	}
}

// l603Clean: how the app sees the end: true = a clean FIN.
func l603Clean(t *testing.T, app net.Conn) bool {
	t.Helper()
	app.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := app.Read(make([]byte, 1))
	switch {
	case n == 0 && err == io.EOF:
		return true
	case errors.Is(err, syscall.ECONNRESET):
		return false
	}
	t.Fatalf("read %d %v", n, err)
	return false
}

// The process stops with a relay in the middle of its data and the kernel
// closes the socket (here: Close behind the relay's back): key off, the app
// takes the cut transfer for a complete one.
func TestL603StopResetsPartial(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, mode := range []hcMode{hcOff, hcEdge, hcExit} {
			l603Key(t, on)
			l603Stopping.Store(false)
			app, local := l603Pair(t)
			st := newL603Stream()
			done := make(chan struct{})
			go func() { relayStreamHC(local, st, nil, mode); close(done) }()
			st.in <- make([]byte, 1000)
			l603Read(t, app, 1000)
			L603Stop()
			local.Close()
			if clean := l603Clean(t, app); clean == on {
				t.Fatalf("on=%v mode %v: clean end %v", on, mode, clean)
			}
			st.Close()
			<-done
		}
	}
}

// The relay's own close while stopping: also a stream closed on this side.
func TestL603StopRelayClose(t *testing.T) {
	for _, on := range []bool{false, true} {
		l603Key(t, on)
		l603Stopping.Store(false)
		app, local := l603Pair(t)
		st := newL603Stream()
		st.here = true
		st.in <- make([]byte, 1000)
		go relayStreamHC(local, st, nil, hcEdge)
		l603Read(t, app, 1000)
		L603Stop()
		st.Close()
		if clean := l603Clean(t, app); clean == on {
			t.Fatalf("on=%v: clean end %v", on, clean)
		}
	}
}

// A transfer whose end arrived, before or after the stop, never gets an RST,
// though the other direction is still open when the stream dies.
func TestL603StopKeepsComplete(t *testing.T) {
	for _, late := range []bool{false, true} {
		l603Key(t, true)
		l603Stopping.Store(false)
		app, local := l603Pair(t)
		st := newL603Stream()
		done := make(chan struct{})
		go func() { relayStreamHC(local, st, nil, hcEdge); close(done) }()
		st.in <- make([]byte, 1000)
		l603Read(t, app, 1000)
		if late {
			L603Stop()
		}
		st.in <- make([]byte, 500)
		close(st.in)
		if !late {
			l603Read(t, app, 500)
			if !l603Clean(t, app) {
				t.Fatal("no FIN on the stream's end")
			}
			L603Stop()
		}
		time.Sleep(50 * time.Millisecond)
		st.Close() // the link goes with the process
		<-done
		if late {
			l603Read(t, app, 500)
		}
		if !l603Clean(t, app) {
			t.Fatalf("late=%v: a complete transfer was reset", late)
		}
	}
}

// relay (two TCP sockets): each side on its own.
func TestL603StopTCPRelay(t *testing.T) {
	for _, on := range []bool{false, true} {
		l603Key(t, on)
		l603Stopping.Store(false)
		app, a := l603Pair(t)
		far, b := l603Pair(t)
		go relay(a, b)
		far.Write(make([]byte, 100))
		l603Read(t, app, 100)
		app.Write(make([]byte, 100))
		l603Read(t, far, 100)
		app.CloseWrite() // the upload is complete, the download is not
		if !l603Clean(t, far) {
			t.Fatal("no FIN")
		}
		L603Stop()
		a.Close()
		if clean := l603Clean(t, app); clean == on {
			t.Fatalf("on=%v: clean end %v", on, clean)
		}
	}
}

func l603Listed() (n int) {
	for i := range l603Shards {
		s := &l603Shards[i]
		s.mu.Lock()
		for e := s.head; e != nil; e = e.next {
			n++
		}
		s.mu.Unlock()
	}
	return
}

// The list holds a relay only while it runs; adds, removals and the stop race.
func TestL603ListRace(t *testing.T) {
	l603Key(t, true)
	n0 := l603Listed()
	var wg sync.WaitGroup
	for range 200 {
		app, local := l603Pair(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := newL603Stream()
			st.in <- make([]byte, 10)
			close(st.in)
			go io.Copy(io.Discard, app)
			time.AfterFunc(time.Millisecond, func() { app.CloseWrite() })
			relayStreamHC(local, st, nil, hcEdge)
		}()
	}
	L603Stop()
	wg.Wait()
	if n := l603Listed(); n > n0 {
		t.Fatalf("%d relays left on the list, %d before", n, n0)
	}
}

func BenchmarkL603Track(b *testing.B) {
	l603StopOn.Store(true)
	c := &net.TCPConn{}
	e := &relayEnd{}
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			l603Track(c, e).done()
		}
	})
}
