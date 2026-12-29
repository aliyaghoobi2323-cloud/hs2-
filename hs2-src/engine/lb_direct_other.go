//go:build !linux

package engine

import "github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"

func connUp(*tlscarrier.Carrier) bool { return true }
