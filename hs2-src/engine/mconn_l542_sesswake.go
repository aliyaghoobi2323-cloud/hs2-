package engine

import "github.com/xtaci/smux"

// l542 HS2_L542_SESSWAKE (default on since rc15p11; "=0" off; both sides, no wire change):
// a smux stream's Read waits on its own channels only; the session's read /
// protocol error is fanned out to each stream (third_party/smux/sesswake.go).
// l539 lab1 storm: ~90 % of Iran's mutex wait was the runtime's channel
// locks of the session-shared error channels taken by every stream's read
// select (selectgo / selparkcommit under countedStream.Read).
func init() { smux.SetSessWake(envBoolDefault("HS2_L542_SESSWAKE", true)) }
