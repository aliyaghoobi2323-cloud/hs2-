//go:build linux

package mmsg

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// UDP segmentation offload: datagrams of one size that follow each other go
// through the kernel's send path as one packet, cut at the end of it (by the
// network card, or just before it). The wire carries the same datagrams.
const (
	gsoSegs  = 64    // UDP_MAX_SEGMENTS of every kernel that has it
	gsoBytes = 65000 // an IP packet's length, less the headers
)

type gsoCtl struct {
	hdr unix.Cmsghdr
	seg uint16
	_   [6]byte
}

// HasUDPSegment reports whether the kernel knows UDP_SEGMENT (4.18+).
func HasUDPSegment(rc syscall.RawConn) bool {
	ok := false
	rc.Control(func(fd uintptr) {
		_, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_UDP, unix.UDP_SEGMENT)
		ok = err == nil
	})
	return ok
}

// gsoRun is how many of bufs, from the first, may go as one packet: all of the
// first one's size, but the last may be shorter.
func gsoRun(bufs [][]byte) int {
	size, total, n := len(bufs[0]), 0, 0
	for _, b := range bufs {
		if n == gsoSegs || len(b) > size || len(b) == 0 || total+len(b) > gsoBytes {
			break
		}
		total += len(b)
		n++
		if len(b) < size {
			break
		}
	}
	return max(n, 1)
}

// SendGSO is SendTo with runs of equal datagrams merged. On an error the first
// `sent` datagrams went out and the next `failed` ones were refused together:
// more than one means the merged form was refused, and the caller should send
// those by SendTo.
func (b *Batch) SendGSO(rc syscall.RawConn, bufs [][]byte, to *Sockaddr) (sent, failed int, err error) {
	bufs = bufs[:min(len(bufs), len(b.hdrs))]
	if b.ctl == nil {
		b.ctl, b.run = make([]gsoCtl, len(b.hdrs)), make([]int, len(b.hdrs))
	}
	m := 0
	for i := 0; i < len(bufs); m++ {
		k := gsoRun(bufs[i:])
		for j := i; j < i+k; j++ {
			b.iovs[j].Base = nil
			if len(bufs[j]) > 0 {
				b.iovs[j].Base = &bufs[j][0]
			}
			b.iovs[j].SetLen(len(bufs[j]))
		}
		h := &b.hdrs[m]
		*h = mmsghdr{}
		h.hdr.Name, h.hdr.Namelen = (*byte)(unsafe.Pointer(&to.sa)), to.n
		h.hdr.Iov = &b.iovs[i]
		h.hdr.SetIovlen(k)
		if k > 1 {
			c := &b.ctl[m]
			c.hdr.Level, c.hdr.Type, c.seg = unix.IPPROTO_UDP, unix.UDP_SEGMENT, uint16(len(bufs[i]))
			c.hdr.SetLen(unix.CmsgLen(2))
			h.hdr.Control = (*byte)(unsafe.Pointer(c))
			h.hdr.SetControllen(unix.CmsgSpace(2))
		}
		b.run[m] = k
		i += k
	}
	done, err := b.sendFilled(rc, m)
	b.merged = 0
	for _, k := range b.run[:done] {
		sent += k
		if k > 1 {
			b.merged += k
		}
	}
	if err != nil && done < m {
		failed = b.run[done]
	}
	return sent, failed, err
}

// Merged is how many datagrams of the last SendGSO went out merged.
func (b *Batch) Merged() int { return b.merged }
