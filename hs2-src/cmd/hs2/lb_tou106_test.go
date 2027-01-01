package main

import (
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// Only a link that has been there for some seconds proves that TCP works.
func TestTouOldLink(t *testing.T) {
	m := &touMgr{}
	now := time.Unix(1e9, 0)
	a, b := new(int), new(int)
	if m.oldLink(now, a) || m.oldLink(now.Add(4*time.Second), a) || !m.oldLink(now.Add(5*time.Second), a) || m.oldLink(now.Add(5*time.Second), b) {
		t.Fatal("ages")
	}
	m.forgetBorn(map[any]engine.LinkCount{b: {}})
	if len(m.born) != 1 || m.oldLink(now.Add(6*time.Second), a) {
		t.Fatal("an ended link is remembered")
	}
}
