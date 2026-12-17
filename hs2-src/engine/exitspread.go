package engine

import (
	"errors"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
)

// l552 (HS2_L552_SRCSPREAD=N; on by default since rc15p13 with N=16, `=0` off): a dial to a loopback IPv4
// target (xray on this server, 127.0.0.1:port) goes out from one of N sources
// 127.0.0.1..127.0.0.N in turn, instead of always 127.0.0.1, and with
// IP_BIND_ADDRESS_NO_PORT so the bind takes no port and connect() picks one by
// the full 4-tuple.
//
// Why: every exit connection to one panel port shares src IP, dst IP and dst
// port, so in a storm (the hourly xray restart: ~16k conns at 4x users)
// connect() walks the ephemeral range past every port held by an established
// or TIME_WAIT connection to the same target before it finds a free one; the
// lab measured ~26% of the exit's CPU in that walk. With N sources each port
// is free for N-1 others, so the walk ends almost at once, and the cap on
// conns per panel port is N x (range) instead of one range.
//
// Cost: the panel sees N loopback source IPs instead of one. A panel that
// limits IPs per user (limitIp) would count up to N IPs for one user; leave it
// off there. A failure for want of a port moves on to the next source.
var exitSpreadN = func() int {
	v, set := os.LookupEnv("HS2_L552_SRCSPREAD")
	if !set || v == "" {
		return 16 // rc15p13: on by default with the default pool (`=0` off)
	}
	n, _ := strconv.Atoi(v)
	if n == 1 {
		n = 16 // "1" = on with the default pool
	}
	if n < 2 {
		return 0
	}
	if n > 254 {
		n = 254
	}
	return n
}()

var exitSpreadNext atomic.Uint32

// exitSpreadSrc: the next source of a pool of n, 127.0.0.1..127.0.0.n.
func exitSpreadSrc(n int) net.IP {
	return net.IPv4(127, 0, 0, byte(1+int(exitSpreadNext.Add(1)%uint32(n))))
}

// dialExitSpread dials target from the pool of n sources; on EADDRNOTAVAIL it
// tries the next ones (each such failure is immediate: no packet leaves).
func dialExitSpread(target string, n int) (net.Conn, error) {
	var err error
	tries := n
	if tries > exitSrcTries+1 {
		tries = exitSrcTries + 1
	}
	for i := 0; i < tries; i++ {
		d := net.Dialer{Timeout: exitDialTimeout, LocalAddr: &net.TCPAddr{IP: exitSpreadSrc(n)}, Control: bindNoPort}
		var c net.Conn
		c, err = d.Dial("tcp", target)
		if err == nil {
			obs.exitSpread.Add(1)
			if i > 0 {
				obs.exitRotated.Add(1)
			}
			noteExitDial(nil)
			return c, nil
		}
		if !errors.Is(err, syscall.EADDRNOTAVAIL) {
			break
		}
	}
	noteExitDial(err)
	return nil, err
}
