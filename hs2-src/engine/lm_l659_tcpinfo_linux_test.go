//go:build linux

package engine

import (
	"net"
	"testing"
)

// هزینهٔ یک TCP_INFO: حلقهٔ l655 هر ۲۰۰ ms یکی به ازای هر لینک می‌خواند (۱۶۰ لینک: ۸۰۰ در ثانیه).
func BenchmarkL659TCPInfo(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	tc := c.(*net.TCPConn)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, ok := tcpStats(tc); !ok {
			b.Fatal("خوانده نشد")
		}
	}
}
