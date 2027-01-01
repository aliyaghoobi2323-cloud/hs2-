package tlscarrier

import (
	"bytes"
	"testing"
)

// The three kinds are told apart by the key alone, and the up relay's is a
// stranger's unless it is taken.
func TestUpKey(t *testing.T) {
	shared, ekm := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	defer AcceptUps.Store(AcceptUps.Load())
	for _, on := range []bool{false, true} {
		AcceptUps.Store(on)
		rec, _ := makeClientAuth(UpKey(shared), ekm)
		key, _, _, ok := authKeyOf(shared, ekm, rec)
		if ok != on {
			t.Fatal("taken", ok, "while", on)
		}
		if on {
			if c := (&Carrier{}).kindOf(key, shared, nil); !c.IsUp() || c.IsProbe() {
				t.Fatal("kind")
			}
		}
		rec, _ = makeClientAuth(shared, ekm)
		if key, _, _, ok = authKeyOf(shared, ekm, rec); !ok {
			t.Fatal("link refused")
		} else if c := (&Carrier{}).kindOf(key, shared, nil); c.IsUp() || c.IsProbe() {
			t.Fatal("link's kind")
		}
	}
	if c := (&Carrier{}).kindOf(ProbeKey(shared), shared, nil); c.IsUp() || !c.IsProbe() {
		t.Fatal("probe's kind")
	}
}
