package tou

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"
)

// Real raw sockets on loopback, IPv4 and IPv6: the filter lets only the
// peer's packets of our form in, and greStrip finds the datagram.
func TestGRESocket(t *testing.T) {
	for _, a := range []struct{ me, other string }{{"127.0.0.1", "127.0.0.9"}, {"::1", "2001:db8::9"}} {
		me := netip.MustParseAddr(a.me)
		in, err := listenGRE(me, me)
		if err != nil {
			t.Skip(err) // no CAP_NET_RAW, or no IPv6
		}
		defer in.Close()
		no, err := listenGRE(me, netip.MustParseAddr(a.other))
		if err != nil {
			t.Fatal(err)
		}
		defer no.Close()
		want := []byte("0123456789abcdef")
		to := &net.IPAddr{IP: me.AsSlice()}
		in.WriteToIP([]byte{0x20, 0, 0x65, 0x58, 1, 2, 3, 4}, to) // GRE of another form
		in.WriteToIP([]byte{0, 0}, to)
		if err := in.send(want); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 2048)
		in.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, _, _, _, err := in.ReadMsgIP(b, nil)
		if err != nil {
			t.Fatal(a.me, err)
		}
		if got := greStrip(b[:n], me.Is4()); !bytes.Equal(got, want) {
			t.Fatalf("%s: got %x", a.me, b[:n])
		}
		no.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if n, _, _, _, err := no.ReadMsgIP(b, nil); err == nil {
			t.Fatalf("%s: a packet of a stranger: %x", a.me, b[:n])
		}
	}
}
