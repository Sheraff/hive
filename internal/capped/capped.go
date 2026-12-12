// Package capped is how hive reads what a program prints when the program
// is a zone's, or is run in a zone: up to a limit, whatever is printed.
package capped

import "bytes"

// Writer keeps the first bytes of what is written to it, and counts the
// rest as written: a zone decides how much it prints, not how much hive
// keeps. Over, when it is not nil, is called once, when the first byte is
// dropped.
//
// It has no lock: it is read when the command that wrote to it has ended.
type Writer struct {
	// Left is how many more bytes are kept.
	Left int
	Over func()

	kept bytes.Buffer
	cut  bool
}

func (w *Writer) Write(p []byte) (int, error) {
	take := min(len(p), w.Left)
	w.kept.Write(p[:take])
	w.Left -= take
	if take < len(p) && !w.cut {
		w.cut = true
		if w.Over != nil {
			w.Over()
		}
	}
	return len(p), nil
}

func (w *Writer) String() string { return w.kept.String() }

// Cut reports whether more was written than is kept.
func (w *Writer) Cut() bool { return w.cut }
