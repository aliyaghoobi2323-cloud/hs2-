//go:build !linux

package engine

import "net"

func r55TCP(*net.TCPConn) string { return "" }
