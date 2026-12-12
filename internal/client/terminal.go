package client

import (
	"os"

	"golang.org/x/term"
)

// Terminals are handled with the Go team's own package for them.

// IsTerminal reports whether a file is a terminal.
func IsTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// raw puts a terminal in raw mode: every key goes to the other side as it
// is typed, Ctrl-C included, and nothing is echoed here. It returns what
// puts the terminal back.
func raw(f *os.File) (restore func(), err error) {
	fd := int(f.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() { term.Restore(fd, old) }, nil
}

// size returns the rows and columns of a terminal.
func size(f *os.File) (rows, cols uint16) {
	// The package gives the columns first.
	width, height, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0, 0
	}
	return uint16(height), uint16(width)
}

// TerminalWidth reports the current width in columns, or zero if unknown.
func TerminalWidth(f *os.File) int {
	_, cols := size(f)
	return int(cols)
}
