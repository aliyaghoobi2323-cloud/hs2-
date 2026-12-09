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
