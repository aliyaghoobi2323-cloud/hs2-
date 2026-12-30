package tlscarrier

import "sync/atomic"

// A probe connection measures a path without becoming a link: it is an
// ordinary dial whose key proof is made with a key derived from the shared
// key. The listener takes it only while AcceptProbes is set (a load balancer
// path set to auto); otherwise, like on an older hs2, it is a stranger and
// gets the cover site.

// AcceptProbes is set by the Iran side while a path of it needs probes.
var AcceptProbes atomic.Bool

// ProbeKey is the key a probe proves.
func ProbeKey(shared []byte) []byte { return mac(shared, []byte("hs2-path-probe-v1")) }

// authKeyOf is the key the client's first record proves: the shared one, or
// the probe key while probes are taken.
func authKeyOf(shared, ekm, first []byte) (key, nonce []byte, more int, ok bool) {
	if nonce, more, ok = parseClientAuth(shared, ekm, first); ok || !AcceptProbes.Load() {
		return shared, nonce, more, ok
	}
	key = ProbeKey(shared)
	nonce, more, ok = parseClientAuth(key, ekm, first)
	return key, nonce, more, ok
}

// IsProbe reports whether the peer proved the probe key: the connection is a
// measurement, not a link.
func (c *Carrier) IsProbe() bool { return c.probe }
