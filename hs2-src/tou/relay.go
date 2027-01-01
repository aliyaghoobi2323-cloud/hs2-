package tou

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// The TCP ways of split.go. Each side's carrier process talks to its hs2 over
// unix stream sockets in the status directory; between the two hs2 the frames
// go over an authenticated connection (cmd/hs2/lb_split.go). A frame is
//
//	length(2) pair(4) sealed datagram
//
// It is opened by the other carrier's keys only; the relays know none.

const relayHead = 6

// RelaySocket: hs2 on the sending side listens there for relay i.
func RelaySocket(dir string, i int) string { return filepath.Join(dir, fmt.Sprintf("up%d.sock", i)) }

// RelayInSocket: the carrier of pair id takes what came over TCP.
func RelayInSocket(dir string, id uint32) string {
	return filepath.Join(dir, fmt.Sprintf("tou%08x.sock", id))
}

func (l *link) relayID() uint32 { return relayID(l.p.Tun) }

// relayID: the interface's name follows the inner pair on both sides.
func relayID(tun string) uint32 {
	if len(tun) != 11 {
		return 0
	}
	n, _ := strconv.ParseUint(tun[3:], 16, 32)
	return uint32(n)
}

func appendRelay(b []byte, id uint32, d []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(d)))
	b = binary.BigEndian.AppendUint32(b, id)
	return append(b, d...)
}

// ReadRelay reads one whole frame, header included, into buf (2054 bytes).
func ReadRelay(r io.Reader, buf []byte) (id uint32, frame []byte, err error) {
	if _, err = io.ReadFull(r, buf[:relayHead]); err != nil {
		return
	}
	n := int(binary.BigEndian.Uint16(buf))
	if n > len(buf)-relayHead {
		return 0, nil, errFrame
	}
	if _, err = io.ReadFull(r, buf[relayHead:relayHead+n]); err != nil {
		return
	}
	return binary.BigEndian.Uint32(buf[2:]), buf[:relayHead+n], nil
}

var errRelayDown = errors.New("tou: no TCP relay")

// relayOut hands datagrams to this side's hs2. When that does not take them
// for relayStall the connection starts again: late acks are worth nothing.
type relayOut struct {
	path string
	mu   sync.Mutex
	c    net.Conn
	rest time.Time
	buf  []byte
}

const relayStall = 150 * time.Millisecond

func (o *relayOut) write(id uint32, ds ...[]byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.c == nil {
		if now.Before(o.rest) {
			return errRelayDown
		}
		c, err := net.DialTimeout("unix", o.path, 100*time.Millisecond)
		if err != nil {
			o.rest = now.Add(500 * time.Millisecond)
			return errRelayDown
		}
		c.(*net.UnixConn).SetWriteBuffer(256 << 10)
		o.c = c
	}
	o.buf = o.buf[:0]
	for _, d := range ds {
		o.buf = appendRelay(o.buf, id, d)
	}
	o.c.SetWriteDeadline(now.Add(relayStall))
	if _, err := o.c.Write(o.buf); err != nil {
		o.c.Close()
		o.c, o.rest = nil, now.Add(200*time.Millisecond)
		return errRelayDown
	}
	return nil
}
