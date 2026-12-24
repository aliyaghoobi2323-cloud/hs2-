//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// l603: under a cut a half-born link makes the peer check fail too; the
// refusal names the cut (the script waits 15 s on "peers: ZDU-NO"), and
// UNIT.peers carries it. Key off, or no cut: the peers, as before.
func TestL603CutBeforePeers(t *testing.T) {
	old := l603CutFirst
	t.Cleanup(func() { l603CutFirst = old })
	for _, c := range []struct {
		on, ok    bool
		cut       string
		res, file string
	}{
		{true, false, "87% of the path weight is cut", "refused-links", "ZDU-NO links=76 zdu=75 cut: 87% of the path weight is cut\n"},
		{false, false, "87% of the path weight is cut", "refused-peers", "ZDU-NO links=76 zdu=75\n"},
		{true, false, "", "refused-peers", "ZDU-NO links=76 zdu=75\n"},
		{true, true, "87% of the path weight is cut", "ok", "ZDU-OK links=76 zdu=76\n"}, // startCheck decides then
	} {
		l603CutFirst = c.on
		r := newRig(t, okTime)
		r.behave = goodChild
		r.o.cutCheck = func() string { return c.cut }
		line := "ZDU-NO links=76 zdu=75"
		if c.ok {
			line = "ZDU-OK links=76 zdu=76"
		}
		r.o.peers = func() (bool, string) { return c.ok, line }
		r.o.writePeers()
		if b, _ := os.ReadFile(filepath.Join(r.dir, "u.peers")); string(b) != c.file {
			t.Fatalf("%+v: u.peers %q", c, b)
		}
		if got := r.o.handover(); got != c.res {
			t.Fatalf("%+v: %q\n%s", c, got, r.logText())
		}
		if !c.ok && strings.Contains(r.logText(), "handover refused: peers: ZDU-NO") != (c.res == "refused-peers") {
			t.Fatal(r.logText())
		}
	}
}
