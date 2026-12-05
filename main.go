package main

import (
	"fmt"
	"os"
	"time"
	"unicode"

	"golang.org/x/term"
)

func enableRawMode() func() {
	// NOTE: Modern terminals (like Ghostty) use the `CSI u` protocol, sending escape sequences (like \x1b[109;5u) for `Ctrl+M` / `Ctrl+I` instead of legacy \r (13) or \t (9)
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		panic(err)
	}
	return func() {
		term.Restore(fd, oldState)
	}
}

func main() {
	restore := enableRawMode()
	defer restore()

	keys := make(chan byte)
	go func() {
		buf := make([]byte, 1)
		for {
			n, err := os.Stdin.Read(buf)
			if n != 1 || err != nil {
				close(keys)
				return
			}
			if n == 1 {
				keys <- buf[0]
			}
		}
	}()

	for {
		var c byte
		select {
		case key, ok := <-keys:
			if !ok {
				return
			}
			c = key
		case <-time.After(100 * time.Millisecond):
			c = 0
		}

		if unicode.IsControl(rune(c)) {
			fmt.Printf("%d\r\n", c)
		} else {
			fmt.Printf("%d ('%c')\r\n", c, c)
		}

		if c == 'q' {
			break
		}
	}
}
