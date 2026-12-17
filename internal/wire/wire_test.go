package wire

import (
	"bytes"
	"io"
	"testing"
)

func TestFrames(t *testing.T) {
	var conn bytes.Buffer
	sent := []struct {
		kind    byte
		payload []byte
	}{
		{FrameStdin, []byte("ls -l\n")},
		{FrameResize, Size(40, 132)},
		{FrameStdinEnd, nil},
		{FrameStdout, bytes.Repeat([]byte{0, 255, '\n'}, 5000)},
		{FrameExit, ExitStatus(7)},
	}
	var reused bytes.Buffer
	var buf frameBuffer
	for _, f := range sent {
		if err := WriteFrame(&conn, f.kind, f.payload); err != nil {
			t.Fatal(err)
		}
		if err := buf.write(&reused, f.kind, f.payload); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(conn.Bytes(), reused.Bytes()) {
		t.Fatal("reusing the send buffer changed the frames")
	}
	for i, want := range sent {
		kind, payload, err := ReadFrame(&conn)
		if err != nil || kind != want.kind || !bytes.Equal(payload, want.payload) {
			t.Fatalf("frame %d: kind %d, %d bytes, %v", i, kind, len(payload), err)
		}
	}
	if _, _, err := ReadFrame(&conn); err != io.EOF {
		t.Errorf("after the last frame: %v", err)
	}
}

func TestFramesRefuse(t *testing.T) {
	// A frame cut short is an error, not a short frame.
	if _, _, err := ReadFrame(bytes.NewReader([]byte{FrameStdout, 0, 0, 0, 9, 'a'})); err != io.ErrUnexpectedEOF {
		t.Errorf("a frame cut short: %v", err)
	}
	// A length that no frame has is refused before anything is read.
	if _, _, err := ReadFrame(bytes.NewReader([]byte{FrameStdin, 255, 255, 255, 255})); err == nil {
		t.Error("a frame of 4 GB was accepted")
	}
	if err := WriteFrame(io.Discard, FrameStdin, make([]byte, frameMax+1)); err == nil {
		t.Error("a frame that is too long was written")
	}
}

func TestSizeAndStatus(t *testing.T) {
	if rows, cols, ok := ReadSize(Size(40, 132)); !ok || rows != 40 || cols != 132 {
		t.Errorf("got %d x %d, %v", rows, cols, ok)
	}
	if rows, cols, ok := ReadSize(Size(300, 1000)); !ok || rows != 300 || cols != 1000 {
		t.Errorf("got %d x %d, %v", rows, cols, ok)
	}
	if _, _, ok := ReadSize([]byte{1, 2, 3}); ok {
		t.Error("three bytes were read as a size")
	}
	for _, status := range []int{0, 1, 7, 127, 255, -1} {
		if got, ok := ReadExitStatus(ExitStatus(status)); !ok || got != status {
			t.Errorf("status %d came back as %d, %v", status, got, ok)
		}
	}
	if _, ok := ReadExitStatus(nil); ok {
		t.Error("nothing was read as a status")
	}
}
