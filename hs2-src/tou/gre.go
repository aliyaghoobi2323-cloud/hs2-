package tou

import "encoding/binary"

const (
	protoGRE = "gre"
	greType  = 0x6558 // flags and version 0
	greLen   = 4
)

func greHead(b []byte) []byte { return binary.BigEndian.AppendUint32(b, greType) }

// greStrip is the datagram inside a received IPv4 packet, nil when it is not
// one of ours by form.
func greStrip(b []byte) []byte {
	if len(b) < 20 || b[0]>>4 != 4 {
		return nil
	}
	h := int(b[0]&15) * 4
	if h < 20 || len(b) < h+greLen || binary.BigEndian.Uint32(b[h:]) != greType {
		return nil
	}
	return b[h+greLen:]
}
