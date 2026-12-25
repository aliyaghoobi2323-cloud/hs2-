//go:build !linux

package main

func startPprofWatch() (stop func()) { return func() {} }
