package engine

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

func r55TCP(tc *net.TCPConn) string {
	rc, err := tc.SyscallConn()
	if err != nil {
		return ""
	}
	o := ""
	rc.Control(func(fd uintptr) {
		i, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		if err != nil {
			return
		}
		outq, _ := unix.IoctlGetInt(int(fd), unix.TIOCOUTQ)
		o = fmt.Sprintf("ack=%d una=%d rto=%d bo=%d rx=%d la=%d ns=%d oq=%d srtt=%d cw=%d lost=%d", i.Bytes_acked, i.Unacked, i.Rto/1000, i.Backoff, i.Last_data_recv, i.Last_ack_recv,
			i.Notsent_bytes, outq, i.Rtt/1000, i.Snd_cwnd, i.Lost)
	})
	return o
}
