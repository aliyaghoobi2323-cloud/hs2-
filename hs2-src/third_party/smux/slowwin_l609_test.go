package smux

import (
	"bytes"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func slowPair(t *testing.T) (cli, srv *Session) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); ch <- c }()
	a, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	c.Version, c.MaxFrameSize, c.MaxReceiveBuffer, c.MaxStreamBuffer = 2, 16<<10, 8<<20, 2<<20
	c.AutoWindow = &AutoWindow{Max: 16 << 20, UpdateDiv: 32, Budget: NewWindowBudget(64 << 20), Rel: true}
	if cli, err = Client(a, c); err != nil {
		t.Fatal(err)
	}
	if srv, err = Server(<-ch, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close(); srv.Close() })
	return
}

func slowOn(t *testing.T, on bool) {
	o := SlowWin.Load()
	SlowWin.Store(on)
	t.Cleanup(func() { SlowWin.Store(o) })
}

// slowUser: a stream whose sender never stops; the byte at place i is i%251.
func slowUser(t *testing.T, cli, srv *Session) *Stream {
	t.Helper()
	x, err := srv.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		b := make([]byte, 251*64)
		for i := range b {
			b[i] = byte(i % 251)
		}
		for {
			if _, err := x.Write(b); err != nil {
				return
			}
		}
	}()
	s, err := cli.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type patReader struct {
	t *testing.T
	s *Stream
	n int
}

func (p *patReader) read(b []byte) int {
	n, err := p.s.Read(b)
	if err != nil {
		p.t.Error(err)
		return 0
	}
	for i := range b[:n] {
		if b[i] != byte((p.n+i)%251) {
			p.t.Errorf("byte %d wrong", p.n+i)
			return 0
		}
	}
	p.n += n
	return n
}

// Six slow users (1 MB/s) and a light one: off, the bucket runs empty and
// recvLoop waits; on, their windows shrink to what they read, the link never
// stops, they lose no speed and no byte, and one that then reads fast gets its
// whole window back.
func TestL609SlowWin(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			slowOn(t, on)
			cli, srv := slowPair(t)
			w0, now0 := recvWaits.Load(), slowNow.Load()
			var stop, fast atomic.Bool
			done := make(chan int, 6)
			var us []*Stream
			for i := 0; i < 6; i++ {
				s := slowUser(t, cli, srv)
				us = append(us, s)
				go func() {
					p := &patReader{t: t, s: s}
					b := make([]byte, 16<<10)
					t0 := time.Now()
					for !stop.Load() {
						if p.read(b) == 0 {
							break
						}
						if !fast.Load() {
							time.Sleep(time.Until(t0.Add(time.Duration(p.n) * time.Microsecond)))
						}
					}
					done <- p.n
				}()
			}
			time.Sleep(time.Second)
			w1 := recvWaits.Load()
			time.Sleep(time.Second)
			if on {
				if recvWaits.Load() != w1 {
					t.Error("the link still stops")
				}
				if slowNow.Load() == now0 {
					t.Error("nothing capped")
				}
			} else if recvWaits.Load() == w0 {
				t.Error("the bucket never ran empty: nothing tested")
			}
			fast.Store(true)
			if on {
				waitFor(t, func() bool { return slowNow.Load() == now0 }, "every window back")
			}
			stop.Store(true)
			for range us {
				if n := <-done; n < 1500<<10 {
					t.Errorf("a slow user got %d B in 2 s", n)
				}
			}
		})
	}
}

// Frozen users hold about slowMin and not 2 MiB each once half the bucket is
// out: twelve of them (24 MiB of windows) leave the link running, with a loan
// only for what was on its way when the bucket got half full.
func TestL609Frozen(t *testing.T) {
	slowOn(t, true)
	o := LendMax.Load()
	LendMax.Store(16 << 20)
	t.Cleanup(func() { LendMax.Store(o) })
	cli, srv := slowPair(t)
	now0 := slowNow.Load()
	for i := 0; i < 12; i++ {
		s := slowUser(t, cli, srv)
		io.ReadFull(s, make([]byte, 64<<10))
		time.Sleep(20 * time.Millisecond)
	}
	x, _ := srv.OpenStream()
	go x.Write([]byte("light"))
	got := make(chan []byte, 1)
	go func() {
		s, err := cli.AcceptStream()
		if err != nil {
			return
		}
		b := make([]byte, 5)
		io.ReadFull(s, b)
		got <- b
	}()
	select {
	case b := <-got:
		if !bytes.Equal(b, []byte("light")) {
			t.Fatal(b)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the light stream waits; bucket %d", atomic.LoadInt32(&cli.bucket))
	}
	cli.Close()
	waitFor(t, func() bool { return slowNow.Load() == now0 }, "the gauge back at the end")
}
