package main

import (
	"os"
	"testing"
)

// TestRC15p7V6ShareDefault: rc15p7 turns HS2_L508_V6SHARE on by default;
// only an explicit 0 turns it off.
func TestRC15p7V6ShareDefault(t *testing.T) {
	if _, ok := os.LookupEnv("HS2_L508_V6SHARE"); ok {
		t.Skip("HS2_L508_V6SHARE set in the environment")
	}
	if !l508V6Share() {
		t.Fatal("HS2_L508_V6SHARE unset: want on")
	}
	t.Setenv("HS2_L508_V6SHARE", "0")
	if l508V6Share() {
		t.Fatal("HS2_L508_V6SHARE=0: want off")
	}
	t.Setenv("HS2_L508_V6SHARE", "1")
	if !l508V6Share() {
		t.Fatal("HS2_L508_V6SHARE=1: want on")
	}
}

// TestP9preV6LogDefault: p9pre ships HS2_L523_V6LOG on (log/status only);
// only an explicit 0 turns it off (read once at package init).
func TestP9preV6LogDefault(t *testing.T) {
	if v, ok := os.LookupEnv("HS2_L523_V6LOG"); ok {
		t.Skipf("HS2_L523_V6LOG=%q set in the environment", v)
	}
	if !v6logOn {
		t.Fatal("HS2_L523_V6LOG unset: want on")
	}
}
