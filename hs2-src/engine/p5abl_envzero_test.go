package engine

import "testing"

// TestP5ablEnvZeroOff: the rollback "=0" of HS2_L499_WAITMS and HS2_L496_UPDCALL
// reads as 0 (off); unset or garbage keeps the default; a positive value wins.
func TestP5ablEnvZeroOff(t *testing.T) {
	for _, c := range []struct {
		v    string
		want int
	}{{"", 1000}, {"x", 1000}, {"0", 0}, {"-5", 0}, {" 0 ", 0}, {"250", 250}} {
		t.Setenv("HS2_P5ABL_T", c.v)
		if got := envIntDefZero("HS2_P5ABL_T", 1000); got != c.want {
			t.Fatalf("%q: got %d want %d", c.v, got, c.want)
		}
	}
}
