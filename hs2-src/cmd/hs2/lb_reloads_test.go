package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A direction, weight or listener change of a running lb must not restart the
// tunnel (production 2026-12-29: `hs2 lb direct-listen` cut every user).
func TestLBReloads(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "lbreloads-test.json")
	sp := statusPath(cfg)
	if sp == "" {
		t.Skip("no status path")
	}
	os.MkdirAll(filepath.Dir(sp), 0o700)
	defer os.Remove(sp)
	st := func(reload bool, age int64) {
		if err := os.WriteFile(sp, []byte(fmt.Sprintf(`{"updated":%d,"lb_reload":%v}`, time.Now().Unix()-age, reload)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := func(on bool, dir, bind string) []byte {
		return []byte(fmt.Sprintf(`{"mode":"dial","bind_local_ip":%q,"lb":{"enabled":%v,"iran":[{"ip":"192.0.2.1","weight":100,"dir":%q}]}}`, bind, on, dir))
	}
	base := c(true, "", "")
	for _, x := range []struct {
		name   string
		nb     []byte
		reload bool
		age    int64
		want   bool
	}{
		{"direction", c(true, "direct", ""), true, 0, true},
		{"lb goes off", c(false, "", ""), true, 0, false},
		{"another key changes too", c(true, "direct", "192.0.2.1"), true, 0, false},
		{"older hs2", c(true, "direct", ""), false, 0, false},
		{"not running", c(true, "direct", ""), true, 120, false},
	} {
		st(x.reload, x.age)
		if got := lbReloads(cfg, base, x.nb); got != x.want {
			t.Errorf("%s: reload=%v, want %v", x.name, got, x.want)
		}
	}
	os.Remove(sp)
	if lbReloads(cfg, base, c(true, "direct", "")) {
		t.Error("no status file: must restart")
	}
}
