//go:build linux || darwin

package main

import (
	"os"
	"syscall"
	"unsafe"
)

func getTermios(f *os.File) (syscall.Termios, bool) {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlGetTermios, uintptr(unsafe.Pointer(&t)))
	return t, e == 0
}

// isTerminal: läuft die Ein-/Ausgabe in einem Terminal (nicht umgeleitet)?
func isTerminal(f *os.File) bool {
	_, ok := getTermios(f)
	return ok
}

func ownConsole() bool { return false }

func prepareConsole() {}

// echoOff schaltet das Anzeigen der Eingabe ab; die zurückgegebene Funktion stellt es wieder her.
func echoOff(f *os.File) (restore func(), ok bool) {
	old, ok := getTermios(f)
	if !ok {
		return func() {}, false
	}
	t := old
	t.Lflag &^= syscall.ECHO
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlSetTermios, uintptr(unsafe.Pointer(&t))); e != 0 {
		return func() {}, false
	}
	return func() {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlSetTermios, uintptr(unsafe.Pointer(&old)))
	}, true
}
