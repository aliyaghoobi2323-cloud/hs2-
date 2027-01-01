package tlscarrier

import (
	"bytes"
	"sync/atomic"
)

// A probe connection measures a path without becoming a link: it is an
// ordinary dial whose key proof is made with a key derived from the shared
// key. The listener takes it only while AcceptProbes is set (a load balancer
// path set to auto); otherwise, like on an older hs2, it is a stranger and
// gets the cover site.

// AcceptProbes is set by the Iran side while a path of it needs probes.
var AcceptProbes atomic.Bool

// ProbeKey is the key a probe proves.
func ProbeKey(shared []byte) []byte { return mac(shared, []byte("hs2-path-probe-v1")) }

// An up relay (cmd/hs2/lb_split.go) is made known the same way: what one GRE
// carrier sends goes over it where the route lets only TCP out. Iran takes it
// only while AcceptUps is set.
var AcceptUps atomic.Bool

// UpKey is the key an up relay proves.
func UpKey(shared []byte) []byte { return mac(shared, []byte("hs2-up-relay-v1")) }

// kindOf is the connection's kind by the key that was proven.
func (c *Carrier) kindOf(key, shared, nonce []byte) *Carrier {
	if bytes.Equal(key, SplitKey(shared)) {
		c.half = append([]byte(nil), nonce...)
		return c
	}
	c.up = bytes.Equal(key, UpKey(shared))
	c.probe = !c.up && !bytes.Equal(key, shared)
	return c
}

// IsUp reports whether the peer proved the up relay's key.
func (c *Carrier) IsUp() bool { return c.up }

// authKeyOf is the key the client's first record proves: the shared one, or
// the probe key while probes are taken.
func authKeyOf(shared, ekm, first []byte) (key, nonce []byte, more int, ok bool) {
	if nonce, more, ok = parseClientAuth(shared, ekm, first); ok {
		return shared, nonce, more, ok
	}
	if AcceptUps.Load() {
		key = UpKey(shared)
		if n, m, ok := parseClientAuth(key, ekm, first); ok {
			return key, n, m, ok
		}
	}
	if AcceptSplit.Load() {
		key = SplitKey(shared)
		if n, m, ok := parseClientAuth(key, ekm, first); ok {
			return key, n, m, ok
		}
	}
	if !AcceptProbes.Load() {
		return shared, nonce, more, false
	}
	key = ProbeKey(shared)
	nonce, more, ok = parseClientAuth(key, ekm, first)
	return key, nonce, more, ok
}

// IsProbe reports whether the peer proved the probe key: the connection is a
// measurement, not a link.
func (c *Carrier) IsProbe() bool { return c.probe }
