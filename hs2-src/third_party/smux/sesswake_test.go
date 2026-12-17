package smux

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// SMUX_L542_ALL=1: the whole package suite runs with the per-stream wake on
func init() {
	if os.Getenv("SMUX_L542_ALL") == "1" {
		SetSessWake(true)
	}
}

func l542Pair(t *testing.T) (cli, srv *Session, cc, sc net.Conn) {
	t.Helper()
	cc, sc = net.Pipe()
	var err error
	if cli, err = Client(cc, DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if srv, err = Server(sc, DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	return
}

func l542With(t *testing.T, on bool) {
	old := SessWake()
	SetSessWake(on)
	t.Cleanup(func() { SetSessWake(old) })
}

// every blocked reader of a session ends with the session's read error, on
// both paths, and data still flows before it
func TestL542SessWakeReadError(t *testing.T) {
	for _, on := range []bool{false, true} {
		l542With(t, on)
		cli, srv, _, sc := l542Pair(t)
		const n = 32
		var sts []*Stream
		for i := 0; i < n; i++ {
			st, err := cli.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			if (st.sessErr != nil) != on {
				t.Fatalf("on=%v sessErr=%v", on, st.sessErr != nil)
			}
			sts = append(sts, st)
			ss, err := srv.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ss.Write([]byte{byte(i)}); err != nil {
				t.Fatal(err)
			}
		}
		errs := make(chan error, n)
		for i, st := range sts {
			go func(i int, st *Stream) {
				b := make([]byte, 8)
				if k, err := st.Read(b); err != nil || k != 1 || b[0] != byte(i) {
					errs <- errors.New("first read")
					return
				}
				_, err := st.Read(b)
				errs <- err
			}(i, st)
		}
		time.Sleep(100 * time.Millisecond)
		sc.Close() // the client's recvLoop reads EOF
		for i := 0; i < n; i++ {
			select {
			case err := <-errs:
				if err != io.ErrUnexpectedEOF {
					t.Fatalf("on=%v reader err %v", on, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("on=%v reader %d not woken", on, i)
			}
		}
		// a read after the error returns it at once
		if _, err := sts[0].Read(make([]byte, 1)); err != io.ErrUnexpectedEOF {
			t.Fatalf("on=%v late read %v", on, err)
		}
		cli.Close()
		srv.Close()
	}
}

// a protocol error (bad version) wakes readers with ErrInvalidProtocol
func TestL542SessWakeProtoError(t *testing.T) {
	for _, on := range []bool{false, true} {
		l542With(t, on)
		cc, sc := net.Pipe()
		srv, err := Server(sc, DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		// a raw SYN for stream 3, then a frame of a foreign version
		syn := make([]byte, headerSize)
		syn[0] = byte(DefaultConfig().Version)
		syn[1] = cmdSYN
		syn[4] = 3
		go func() {
			cc.Write(syn)
			time.Sleep(100 * time.Millisecond)
			bad := make([]byte, headerSize)
			bad[0] = 99
			cc.Write(bad)
			io.Copy(io.Discard, cc)
		}()
		st, err := srv.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := st.Read(make([]byte, 4)); done <- err }()
		select {
		case err := <-done:
			if err != ErrInvalidProtocol {
				t.Fatalf("on=%v err %v", on, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("on=%v reader not woken", on)
		}
		srv.Close()
		cc.Close()
	}
}

// streams opened while the session errors: no reader stays blocked (run
// with -race)
func TestL542SessWakeOpenRace(t *testing.T) {
	l542With(t, true)
	for round := 0; round < 20; round++ {
		cli, srv, _, sc := l542Pair(t)
		go func() {
			for {
				if _, err := srv.AcceptStream(); err != nil {
					return
				}
			}
		}()
		var wg sync.WaitGroup
		stuck := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					st, err := cli.OpenStream()
					if err != nil {
						return
					}
					go func() {
						_, err := st.Read(make([]byte, 1))
						if err == nil {
							close(stuck) // no data is ever sent
						}
					}()
					st.SetReadDeadline(time.Now().Add(5 * time.Second))
					r := make(chan error, 1)
					go func() { _, err := st.Read(make([]byte, 1)); r <- err }()
					select {
					case <-r:
					case <-time.After(10 * time.Millisecond):
					}
				}
			}()
		}
		time.Sleep(time.Duration(round%5) * time.Millisecond)
		sc.Close()
		w := make(chan struct{})
		go func() { wg.Wait(); close(w) }()
		select {
		case <-w:
		case <-time.After(5 * time.Second):
			t.Fatal("openers did not end")
		}
		// every stream left in the map was woken
		cli.streamLock.Lock()
		for _, st := range cli.streams {
			select {
			case <-st.sessErr.ch:
			default:
				t.Fatalf("round %d: stream %d not woken", round, st.id)
			}
		}
		cli.streamLock.Unlock()
		cli.Close()
		srv.Close()
	}
}

func BenchmarkL542ParallelReadWake(b *testing.B) {
	for _, on := range []bool{false, true} {
		name := "off"
		if on {
			name = "on"
		}
		b.Run(name, func(b *testing.B) {
			old := SessWake()
			SetSessWake(on)
			defer SetSessWake(old)
			cc, sc := net.Pipe()
			cli, _ := Client(cc, DefaultConfig())
			srv, _ := Server(sc, DefaultConfig())
			defer cli.Close()
			defer srv.Close()
			const n = 64
			var sts []*Stream
			for i := 0; i < n; i++ {
				st, _ := cli.OpenStream()
				ss, _ := srv.AcceptStream()
				sts = append(sts, st)
				_ = ss
			}
			// readers park/wake on per-stream events, as the select does
			b.ResetTimer()
			var wg sync.WaitGroup
			per := b.N / n
			for _, st := range sts {
				wg.Add(1)
				go func(st *Stream) {
					defer wg.Done()
					for i := 0; i < per; i++ {
						st.notifyReadEvent()
						st.waitRead()
					}
				}(st)
			}
			wg.Wait()
		})
	}
}
