//go:build !linux

package tou

import (
	"context"
	"errors"
	"time"
)

// Run needs a Linux TUN.
func Run(context.Context, *Config, []byte, func(string, ...any)) error {
	return errors.New("tou: Linux only")
}

// Watch needs a Linux TUN.
func Watch(context.Context, string, func(string, ...any)) error {
	return errors.New("tou: Linux only")
}

func napExact(d time.Duration) { time.Sleep(d) }
