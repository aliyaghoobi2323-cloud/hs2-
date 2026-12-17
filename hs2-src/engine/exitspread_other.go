//go:build !linux

package engine

import "syscall"

func bindNoPort(_, _ string, _ syscall.RawConn) error { return nil }
