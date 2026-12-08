package recording

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// captureSink records every interleaved sample written to it.
type captureSink struct {
	mu      sync.Mutex
	samples []int16
	closed  bool
}

func (s *captureSink) Write(pcm []int16) error {
	s.mu.Lock()
	s.samples = append(s.samples, pcm...)
	s.mu.Unlock()
	return nil
}

func (s *captureSink) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func newCaptureRecorder(t *testing.T) (*Recorder, *captureSink) {
	t.Helper()
	cs := &captureSink{}
	path := filepath.Join(t.TempDir(), "capture.mp3")
	r, err := newRecorder(Options{Path: path, Log: slog.Default()}, func(io.Writer) (sink, error) {
		return cs, nil
	})
	if err != nil {
		t.Fatalf("newRecorder: %v", err)
	}
	t.Cleanup(func() { _, _ = r.Close() })
	return r, cs
}

// TestRecorderInterleavesLegs feeds the operator and peer legs and checks they
// land on the left and right channels respectively.
func TestRecorderInterleavesLegs(t *testing.T) {
	r, cs := newCaptureRecorder(t)

	r.WriteOperator([]float32{0.5, 0.5})
	r.WritePeer([]float32{-0.5, -0.5})

	time.Sleep(80 * time.Millisecond)
	if _, err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cs.mu.Lock()
	samples := append([]int16(nil), cs.samples...)
	closed := cs.closed
	cs.mu.Unlock()

	if len(samples) < 4 {
		t.Fatalf("expected at least two stereo frames, got %d samples", len(samples))
	}
	if !closed {
		t.Fatal("sink was not closed")
	}
	// First frame: left = +0.5, right = -0.5.
	if samples[0] < 16000 || samples[0] > 16600 {
		t.Fatalf("left channel = %d, want ~16383", samples[0])
	}
	if samples[1] > -16000 || samples[1] < -16600 {
		t.Fatalf("right channel = %d, want ~-16383", samples[1])
	}
}

// TestRecorderPadsMissingLegWithSilence proves a silent leg keeps the other
// channel aligned instead of collapsing the stream.
func TestRecorderPadsMissingLegWithSilence(t *testing.T) {
	r, cs := newCaptureRecorder(t)

	r.WriteOperator([]float32{0.5})
	time.Sleep(60 * time.Millisecond)
	if _, err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cs.mu.Lock()
	samples := append([]int16(nil), cs.samples...)
	cs.mu.Unlock()

	if len(samples) < 2 {
		t.Fatalf("expected at least one stereo frame, got %d samples", len(samples))
	}
	if samples[0] < 16000 {
		t.Fatalf("left channel = %d, want the operator sample", samples[0])
	}
	if samples[1] != 0 {
		t.Fatalf("right channel = %d, want silence padding", samples[1])
	}
}

// TestRecorderCloseIsIdempotent ensures the lifecycle used by the call registry
// (which may close through more than one path) is safe.
func TestRecorderCloseIsIdempotent(t *testing.T) {
	r, _ := newCaptureRecorder(t)
	r.WriteOperator([]float32{0.1, 0.2, 0.3})

	d1, err := r.Close()
	if err != nil {
		t.Fatalf("first Close: %v", err)
	}
	d2, err := r.Close()
	if err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if d1 != d2 {
		t.Fatalf("duration changed across Close: %v vs %v", d1, d2)
	}
}

// TestRecorderProducesMP3 exercises the real encoder and asserts the output is
// a non-empty MPEG stream starting with a valid frame sync.
func TestRecorderProducesMP3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "call.mp3")
	r, err := New(Options{Path: path, Log: slog.Default()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	op := make([]float32, 320)
	peer := make([]float32, 320)
	for i := range op {
		op[i] = 0.25
		peer[i] = -0.25
	}
	for i := 0; i < 5; i++ {
		r.WriteOperator(op)
		r.WritePeer(peer)
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(data) < 4 {
		t.Fatalf("MP3 is empty (%d bytes)", len(data))
	}
	if data[0] != 0xFF || data[1]&0xE0 != 0xE0 {
		t.Fatalf("missing MP3 frame sync at start: % x", data[:4])
	}
	if v := (data[1] >> 3) & 0x03; v != 2 {
		t.Fatalf("MPEG version id = %d, want 2 (MPEG-2)", v)
	}
	if l := (data[1] >> 1) & 0x03; l != 1 {
		t.Fatalf("layer = %d, want 1 (Layer III)", l)
	}
	if sr := (data[2] >> 2) & 0x03; sr != 2 {
		t.Fatalf("sample-rate index = %d, want 2 (16 kHz)", sr)
	}
	if cm := (data[3] >> 6) & 0x03; cm == 3 {
		t.Fatal("MP3 is mono, want stereo")
	}
}
