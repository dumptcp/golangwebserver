//go:build !linux

package main

import (
	"net"
	"os"
)

func configureListener(*net.ListenConfig) {}

func reloadSignals() <-chan os.Signal { return nil }
