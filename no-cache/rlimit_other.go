//go:build !unix

package main

func ignoreSIGPIPE() {}

func raiseOpenFileLimit() uint64 { return 0 }
