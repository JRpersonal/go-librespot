//go:build test_unit && !windows

package output

import (
	"bytes"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	librespot "github.com/devgianlu/go-librespot"
)

// byteReader hands out fill bytes, endlessly or until left runs out.
type byteReader struct {
	librespot.AudioSourcePassthrough
	fill  byte
	left  atomic.Int64
	reads atomic.Int64
}

func (r *byteReader) ReadBytes(p []byte) (int, error) {
	r.reads.Add(1)
	n := min(int64(len(p)), r.left.Load())
	for i := range p[:n] {
		p[i] = r.fill
	}
	if r.left.Add(-n) == 0 {
		return int(n), io.EOF
	}
	return int(n), nil
}

func (r *byteReader) Read([]float32) (int, error) { return 0, io.EOF }

// startPassthrough opens an output on a new FIFO whose reading end nobody reads
// from until the test does.
func startPassthrough(t *testing.T, bytesLeft int64) (*pipePassthroughOutput, *byteReader, *os.File) {
	t.Helper()

	path := mkfifo(t)
	pipe, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("failed opening FIFO for reading: %v", err)
	}
	t.Cleanup(func() { _ = pipe.Close() })

	src := &byteReader{fill: 0xAB}
	src.left.Store(bytesLeft)
	out, err := newPipePassthroughOutput(&NewOutputOptions{Reader: src, OutputPipe: path})
	if err != nil {
		t.Fatalf("newPipePassthroughOutput: %v", err)
	}
	return out, src, pipe
}

// waitStuck waits until the output loop has filled the pipe and sits in a write.
func waitStuck(t *testing.T, src *byteReader) {
	t.Helper()
	for last, end := int64(-1), time.Now().Add(5*time.Second); time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
		now := src.reads.Load()
		if now > 1 && now == last {
			return
		}
		last = now
	}
	t.Fatal("the output never filled the pipe")
}

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestPassthroughPauseDoesNotWaitForTheConsumer(t *testing.T) {
	out, src, pipe := startPassthrough(t, 1<<30)
	waitStuck(t, src)

	within(t, "Pause with a full pipe", func() { _ = out.Pause() })

	// Only the write in flight may still arrive, no further read.
	reads := src.reads.Load()
	go func() { _, _ = io.Copy(io.Discard, pipe) }()
	time.Sleep(200 * time.Millisecond)
	if got := src.reads.Load(); got != reads {
		t.Fatalf("the output read on while paused: %d reads, want %d", got, reads)
	}

	within(t, "Resume", func() { _ = out.Resume() })
	time.Sleep(200 * time.Millisecond)
	if got := src.reads.Load(); got == reads {
		t.Fatal("the output did not go on after Resume")
	}
	within(t, "Close", func() { _ = out.Close() })
}

func TestPassthroughCloseWaitsForTheWriteInFlight(t *testing.T) {
	out, src, pipe := startPassthrough(t, 1<<30)
	waitStuck(t, src)

	closed := make(chan struct{})
	go func() { _ = out.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a write was still in flight")
	case <-time.After(200 * time.Millisecond):
	}

	go func() { _, _ = io.Copy(io.Discard, pipe) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return once the pipe was read")
	}
}

// A Resume that arrives while the last bytes of a source are still being
// written (the next track was put in place) has to win over the end-of-stream
// pause.
func TestPassthroughResumeDuringTheLastWriteWins(t *testing.T) {
	const size = 80 * 1024 // more than a pipe holds
	out, src, pipe := startPassthrough(t, size)
	waitStuck(t, src)

	src.left.Store(16)
	within(t, "Resume during the last write", func() { _ = out.Resume() })

	var got bytes.Buffer
	end := time.Now().Add(3 * time.Second)
	buf := make([]byte, 32*1024)
	for got.Len() < size+16 && time.Now().Before(end) {
		_ = pipe.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, _ := pipe.Read(buf)
		got.Write(buf[:n])
	}
	if got.Len() != size+16 {
		t.Fatalf("got %d bytes, want %d: the output stayed paused", got.Len(), size+16)
	}
	within(t, "Close", func() { _ = out.Close() })
}
