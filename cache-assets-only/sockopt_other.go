//go:build !linux

package main

import "net"

func configureListener(*net.ListenConfig) {}
