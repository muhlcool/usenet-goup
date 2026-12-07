//go:build !linux && !darwin && !windows

package main

import "os"

func isTerminal(*os.File) bool                   { return false }
func prepareConsole()                            {}
func ownConsole() bool                           { return false }
func echoOff(*os.File) (restore func(), ok bool) { return func() {}, false }
