//go:build !linux

package main

import "os"

// stdinIsTerminal: stdin is a character device (on Linux, tty_linux.go asks
// the terminal itself).
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && fi.Name() != os.DevNull
}
