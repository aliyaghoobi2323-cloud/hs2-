package tlscarrier

import (
	"bytes"
	"context"
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What the opener sends until its half is ready fits in 5 data packets on a
// 1500-byte path, over either front, whatever HS2_AUTH_PAD says.
func TestSplitOpenerPackets(t *testing.T) {
	old := AuthPad
	AuthPad = true
	AcceptSplit.Store(true)
	defer func() { AuthPad = old; AcceptSplit.Store(false) }()
	key := bytes.Repeat([]byte{7}, 32)
	priv, pub, err := RealityKeygen()
	if err != nil {
		t.Fatal(err)
	}
	rt := newRawTarget(t, "TARGET", 0)
	rs, err := NewRealityServer(&FrontProfile{Kind: FrontReality, Target: rt.ln.Addr().String(), ServerNames: []string{"www.target.test"}, PrivateKey: priv, ShortIDs: []string{"a1b2c3d4"}}, &Server{SharedKey: key})
	if err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]struct {
		srv Acceptor
		p   *FrontProfile
	}{
		FrontTLS:     {&Server{SharedKey: key, Cert: testCert(t, "k.example.com"), BackendAddr: "127.0.0.1:1"}, nil},
		FrontReality: {rs, &FrontProfile{Kind: FrontReality, ServerNames: []string{"www.target.test"}, PublicKey: pub, ShortIDs: []string{"a1b2c3d4"}}},
	} {
		lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) { unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_MAXSEG, 1448) })
		}}
		ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		got := make(chan *Carrier, 1)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go x.srv.AcceptFront(context.Background(), c, func(c *Carrier) { got <- c })
			}
		}()
		most := uint32(0)
		for range 20 {
			c, err := DialPathFront(context.Background(), DialPath{Addr: ln.Addr().String(), SNI: "k.example.com", Key: SplitKey(key), Nonce: NewSplitID(), Tight: true, Profile: x.p, Connect: 2 * time.Second})
			if err != nil {
				t.Fatal(name, err)
			}
			a := recvC(t, got)
			rc, _ := c.TCPConn().SyscallConn()
			rc.Control(func(fd uintptr) {
				if i, e := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); e == nil {
					most = max(most, i.Data_segs_out)
				}
			})
			a.Close()
			c.Close()
		}
		t.Logf("%s: at most %d data packets from the opener", name, most)
		if most == 0 || most > 5 {
			t.Errorf("%s: the opener sent %d data packets, want 1..5", name, most)
		}
	}
}
