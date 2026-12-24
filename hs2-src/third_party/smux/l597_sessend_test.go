package smux

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
)

// l597: a stream ended by its session is not the peer's end; the peer's FIN
// and our own Close still read as io.EOF.
func TestL597SessEndNotEOF(t *testing.T) {
	old := SessEndErr.Load()
	defer SessEndErr.Store(old)
	pair := func() (*Session, *Stream, *Stream) {
		a, b := net.Pipe()
		cs, err := Client(a, nil)
		if err != nil {
			t.Fatal(err)
		}
		ss, err := Server(b, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close(); ss.Close() })
		c, err := cs.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		s, err := ss.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		return ss, c, s
	}
	for _, on := range []bool{false, true} {
		SessEndErr.Store(on)
		ss, _, s := pair()
		ss.Close()
		if _, err := s.Read(make([]byte, 1)); (err == io.EOF) == on || err == nil {
			t.Fatalf("on=%v: session end read as %v", on, err)
		}
		_, c, s := pair()
		c.Close()
		if _, err := s.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("on=%v: the peer's FIN read as %v", on, err)
		}
		_, _, s = pair()
		s.Close()
		if _, err := s.Read(make([]byte, 1)); err != io.EOF && err != io.ErrClosedPipe {
			t.Fatalf("on=%v: own close read as %v", on, err)
		}
	}
}

// deadLink: خواندن لینک با err تمام می‌شود (ETIMEDOUT هسته، مهلت نوشتن، FIN لینک).
type deadLink struct {
	net.Conn
	dead chan struct{}
	err  error
}

func (d *deadLink) Read(p []byte) (int, error) { <-d.dead; return 0, d.err }

// l597: خطای لینک از نوع مهلت، هر بار که خوانده شود، نه مهلت خواننده است نه EOF؛
// پیش از بستن نشست و پس از آن. وگرنه readRaw موتور بی‌پایان می‌چرخد.
func TestL597LinkTimeoutFinal(t *testing.T) {
	old := SessEndErr.Swap(true)
	defer SessEndErr.Store(old)
	for _, e := range []error{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}, os.ErrDeadlineExceeded, ErrTimeout, io.EOF} {
		a, b := net.Pipe()
		go io.Copy(io.Discard, b)
		d := &deadLink{Conn: a, dead: make(chan struct{}), err: e}
		s, err := Client(d, nil)
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		close(d.dead)
		for i := range 40 {
			if i == 20 {
				s.Close()
			}
			_, err := st.Read(make([]byte, 1))
			var to interface{ Timeout() bool }
			if err == nil || err == io.EOF || errors.Is(err, ErrTimeout) || errors.As(err, &to) && to.Timeout() {
				t.Fatalf("%v: خواندن %d: %v", e, i, err)
			}
		}
		b.Close()
	}
}
