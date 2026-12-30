package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Deleting a tunnel takes its carrier's files along: one of them holds the key.
func TestRemoveUnitFilesTou(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "x-tou-del-test.json")
	conf, state := touFiles(cfg)
	os.MkdirAll(filepath.Dir(conf), 0o700)
	for _, f := range []string{cfg, conf, state} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeUnitFiles("hs2-x-tou-del-test", cfg)
	for _, f := range []string{cfg, conf, state} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s left behind", f)
		}
	}
	if unitNameErr("hs2-tou") == nil {
		t.Error("hs2-tou must be reserved")
	}
}
