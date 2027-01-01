package tlscarrier

import (
	"net"
	"testing"
	"time"
)

func tcpPair(t *testing.T) (a, b net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if a, err = net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if b, err = ln.Accept(); err != nil {
		t.Fatal(err)
	}
	return
}

// TellHalfDead reaches the peer on the half the teller never writes on; what
// the peer sends there still arrives, and the pair closes splitLinger later.
func TestTellHalfDead(t *testing.T) {
	a1, a2 := tcpPair(t) // opened by x
	b1, b2 := tcpPair(t) // opened by y
	x := JoinSplit(&Carrier{conn: a1}, &Carrier{conn: b2}).RawConn()
	y := JoinSplit(&Carrier{conn: b1}, &Carrier{conn: a2}).RawConn()
	defer x.Close()
	px, _ := SplitOf(x)
	py, ok := SplitOf(y)
	if !ok || px.SendSock() == nil {
		t.Skip("no raw socket under a bare carrier here")
	}
	px.TellHalfDead()
	px.TellHalfDead()
	select {
	case <-py.PeerHalfDead():
	case <-time.After(2 * time.Second):
		t.Fatal("the peer was not told")
	}
	y.Write([]byte("late"))
	var b [4]byte
	x.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := x.Read(b[:]); err != nil || string(b[:n]) != "late" {
		t.Fatalf("read %q, %v", b[:n], err)
	}
	select {
	case <-py.Done():
		t.Fatal("closed at once")
	case <-time.After(splitLinger / 2):
	}
	select {
	case <-py.Done():
	case <-time.After(splitLinger):
		t.Fatal("not closed after the linger")
	}
}
