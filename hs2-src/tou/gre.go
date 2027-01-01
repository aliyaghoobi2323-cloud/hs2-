package tou

import "encoding/binary"

const (
	protoGRE = "gre"
	greType  = 0x6558 // flags and version 0
	greLen   = 4
)

func greHead(b []byte) []byte { return binary.BigEndian.AppendUint32(b, greType) }

// greStrip is the datagram inside a received packet, nil when it is not one of
// ours by form. A raw IPv4 socket gives the IP header too, an IPv6 one never.
func greStrip(b []byte, v4 bool) []byte {
	if !v4 {
		if len(b) < greLen || binary.BigEndian.Uint32(b) != greType {
			return nil
		}
		return b[greLen:]
	}
	if len(b) < 20 || b[0]>>4 != 4 {
		return nil
	}
	h := int(b[0]&15) * 4
	if h < 20 || len(b) < h+greLen || binary.BigEndian.Uint32(b[h:]) != greType {
		return nil
	}
	return b[h+greLen:]
}
