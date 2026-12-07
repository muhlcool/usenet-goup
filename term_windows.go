package main

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	modKernel32Term    = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode = modKernel32Term.NewProc("GetConsoleMode")
	procSetConsoleMode = modKernel32Term.NewProc("SetConsoleMode")
	procSetConsoleCP   = modKernel32Term.NewProc("SetConsoleCP")
	procSetConsoleOCP  = modKernel32Term.NewProc("SetConsoleOutputCP")
	procGetConsolePL   = modKernel32Term.NewProc("GetConsoleProcessList")
)

// ownConsole: Wurde die Konsole nur für dieses Programm geöffnet (Doppelklick im Explorer)?
// Dann würde sich das Fenster sofort wieder schließen, bevor man etwas lesen kann.
func ownConsole() bool {
	var ids [4]uint32
	n, _, _ := procGetConsolePL.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	return n == 1
}

func consoleMode(f *os.File) (uint32, bool) {
	var mode uint32
	r, _, _ := procGetConsoleMode.Call(f.Fd(), uintptr(unsafe.Pointer(&mode)))
	return mode, r != 0
}

// isTerminal: läuft die Ein-/Ausgabe in einer Konsole (nicht umgeleitet)?
func isTerminal(f *os.File) bool {
	_, ok := consoleMode(f)
	return ok
}

// prepareConsole stellt die Konsole auf UTF-8, damit Umlaute in Ausgabe und Pfaden stimmen.
func prepareConsole() {
	_, _, _ = procSetConsoleOCP.Call(65001)
	_, _, _ = procSetConsoleCP.Call(65001)
}

// echoOff schaltet das Anzeigen der Eingabe ab; die zurückgegebene Funktion stellt es wieder her.
func echoOff(f *os.File) (restore func(), ok bool) {
	mode, ok := consoleMode(f)
	if !ok {
		return func() {}, false
	}
	const enableEchoInput = 0x0004
	if r, _, _ := procSetConsoleMode.Call(f.Fd(), uintptr(mode&^enableEchoInput)); r == 0 {
		return func() {}, false
	}
	return func() { _, _, _ = procSetConsoleMode.Call(f.Fd(), uintptr(mode)) }, true
}
