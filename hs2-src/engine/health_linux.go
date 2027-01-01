//go:build linux

package engine

import (
	"net"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// tcpStats reads one TCP_INFO snapshot of a link socket: the cumulative
// retransmits (path loss, used by the degrade logic) and the kernel's "chrono"
// counters (Linux ≥ 4.10), which say how long the socket was busy sending and
// how much of that it was limited by the peer's receive window or by its own
// send buffer. The pool uses the receive-window share to tell "the network will
// not take more" (more links may help) from "the receiver is slow" (they won't).
func tcpStats(tc *net.TCPConn) (tcpStat, bool) {
	if tc == nil {
		return tcpStat{}, false
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return tcpStat{}, false
	}
	var st tcpStat
	var ok bool
	rc.Control(func(fd uintptr) {
		info, e := tcpInfo(int(fd))
		if e != nil {
			return
		}
		st = tcpStat{
			retrans:      uint64(info.Total_retrans),
			busyUs:       info.Busy_time,
			rwndUs:       info.Rwnd_limited,
			sndbufUs:     info.Sndbuf_limited,
			deliveryRate: info.Delivery_rate,
			notsent:      info.Notsent_bytes,
			chronoValid:  info.Busy_time > 0,
			segsOut:      info.Data_segs_out,
			segsIn:       info.Data_segs_in,
			oooIn:        info.Rcv_ooopack,
			rttUs:        info.Rtt,
			minRttUs:     info.Min_rtt,
			bytesAcked:   info.Bytes_acked,
			bytesRcvd:    info.Bytes_received,
			backoff:      info.Backoff,
			unacked:      info.Unacked,
			cwnd:         info.Snd_cwnd,
			caState:      info.Ca_state,
			rtoUs:        info.Rto,
			lastAck:      time.Duration(info.Last_ack_recv) * time.Millisecond,
			lastAckOK:    true,
			pmtu:         info.Pmtu,
			sndMss:       info.Snd_mss,
			advMss:       info.Advmss,
		}
		ok = true
	})
	if r := tlscarrier.ReadHalf(tc); ok && r != nil { // a split link: what arrives is on the other socket
		if rs, rok := tcpStats(r); rok {
			st.segsIn, st.oooIn, st.bytesRcvd = rs.segsIn, rs.oooIn, rs.bytesRcvd
			st.split, st.rxAge = true, rs.lastAck
		}
	}
	if ok {
		a, _ := tc.LocalAddr().(*net.TCPAddr)
		st.kpmtu = st.pmtu
		st.pmtu = effMtu(st.kpmtu, st.sndMss, a != nil && a.IP.To4() == nil)
	}
	return st, ok
}

// retransmits is kept for the exit's control-channel pong.
func retransmits(tc *net.TCPConn) (uint64, bool) {
	st, ok := tcpStats(tc)
	return st.retrans, ok
}
