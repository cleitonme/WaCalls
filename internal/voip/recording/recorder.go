// Package recording captures the audio of a live call on the server side.
//
// The call relay already handles both voice legs as 16 kHz, 16-bit, mono PCM.
// A Recorder taps those samples on a parallel branch — it never sits in the live
// media path, so feeding it can neither add latency nor drop a conversation
// frame. The two legs arrive on independent callbacks at their own pace; a
// wall-clock ticker interleaves them into a streaming stereo MP3:
//
//	left  channel (L) = operator (browser mic)
//	right channel (R) = peer     (WhatsApp)
//
// When a leg has no samples ready for a slice of wall-clock time (mute, hold,
// jitter) that slice is padded with silence, keeping both channels aligned to
// real time regardless of arrival jitter.
package recording

import (
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hostfog/mp3"
)

// SampleRate is the fixed sample rate of both call legs (and of the MP3).
const SampleRate = 16000

const (
	channels     = 2
	tickInterval = 20 * time.Millisecond
	// nsPerSample is the wall-clock duration of one mono sample frame.
	nsPerSample = int64(time.Second) / SampleRate
	// maxPendingSamples caps each per-leg buffer (~30 s) so a stuck consumer or
	// a misbehaving producer can never grow memory without bound.
	maxPendingSamples = SampleRate * 30
	// mp3Bitrate is the constant MP3 bitrate (kbit/s) used for the recording.
	mp3Bitrate = 64
)

// sink is the MP3 writer behind a Recorder. It is an interface so tests can
// substitute a deterministic in-memory encoder.
type sink interface {
	Write(pcm []int16) error
	Close() error
}

type sinkFactory func(w io.Writer) (sink, error)

// newMP3Sink builds the production pure-Go MP3 encoder. hostfog/mp3 keeps the
// zero-CGO single-binary guarantee and natively supports MPEG-2 at 16 kHz.
func newMP3Sink(w io.Writer) (sink, error) {
	return mp3.NewEncoder(w, mp3.Options{SampleRate: SampleRate, Channels: channels, Bitrate: mp3Bitrate})
}

// Options configures a Recorder.
type Options struct {
	// Path is the destination .mp3 file. Parent dirs are created.
	Path string
	// MaxDuration auto-stops the recording once reached (call left off-hook).
	// Zero means no cap.
	MaxDuration time.Duration
	// OnLimit is invoked (once, in its own goroutine) when MaxDuration is hit.
	OnLimit func()
	Log     *slog.Logger
}

// Recorder mixes two mono PCM legs into a stereo MP3 file.
type Recorder struct {
	log       *slog.Logger
	onLimit   func()
	maxFrames int64

	mu        sync.Mutex
	opBuf     []float32
	peerBuf   []float32
	written   int64 // stereo sample-frames committed to the MP3 so far
	startedAt time.Time
	closed    bool
	limitHit  bool
	failed    bool

	file *os.File
	snk  sink

	stopCh chan struct{}
	doneCh chan struct{}

	closeOnce sync.Once
	duration  time.Duration
	closeErr  error
}

// New creates and starts a Recorder writing to opts.Path. The returned Recorder
// keeps writing to disk until Close is called.
func New(opts Options) (*Recorder, error) {
	return newRecorder(opts, nil)
}

func newRecorder(opts Options, factory sinkFactory) (*Recorder, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if factory == nil {
		factory = newMP3Sink
	}
	if dir := filepath.Dir(opts.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	file, err := os.Create(opts.Path)
	if err != nil {
		return nil, err
	}
	snk, err := factory(file)
	if err != nil {
		_ = file.Close()
		_ = os.Remove(opts.Path)
		return nil, err
	}
	r := &Recorder{
		log:       opts.Log,
		onLimit:   opts.OnLimit,
		file:      file,
		snk:       snk,
		startedAt: time.Now(),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if opts.MaxDuration > 0 {
		r.maxFrames = opts.MaxDuration.Nanoseconds() / nsPerSample
	}
	go r.run()
	return r, nil
}

// WriteOperator feeds mono 16 kHz PCM captured from the operator (browser mic).
// Safe to call from the media callback; never blocks on I/O.
func (r *Recorder) WriteOperator(pcm []float32) { r.appendLeg(&r.opBuf, pcm) }

// WritePeer feeds mono 16 kHz PCM decoded from the peer (WhatsApp) leg.
func (r *Recorder) WritePeer(pcm []float32) { r.appendLeg(&r.peerBuf, pcm) }

func (r *Recorder) appendLeg(buf *[]float32, pcm []float32) {
	if len(pcm) == 0 {
		return
	}
	r.mu.Lock()
	if !r.closed && len(*buf) < maxPendingSamples {
		room := maxPendingSamples - len(*buf)
		if len(pcm) > room {
			pcm = pcm[:room]
		}
		*buf = append(*buf, pcm...) // copies sample values; caller may reuse pcm
	}
	r.mu.Unlock()
}

func (r *Recorder) run() {
	defer close(r.doneCh)
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			r.flush(true)
			return
		case <-ticker.C:
			if r.flush(false) {
				r.flush(true)
				if r.onLimit != nil {
					go r.onLimit()
				}
				return
			}
		}
	}
}

// flush commits sample-frames up to the current wall-clock position (or, when
// final, whatever remains buffered). It returns true when the recorder should
// stop (duration cap reached or the sink failed).
func (r *Recorder) flush(final bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.failed {
		return r.limitHit
	}

	var target int64
	if final {
		rem := len(r.opBuf)
		if len(r.peerBuf) > rem {
			rem = len(r.peerBuf)
		}
		target = r.written + int64(rem)
	} else {
		target = time.Since(r.startedAt).Nanoseconds() / nsPerSample
	}
	if r.maxFrames > 0 && target > r.maxFrames {
		target = r.maxFrames
		r.limitHit = true
	}
	n := target - r.written
	if n <= 0 {
		return r.limitHit
	}

	left := consume(&r.opBuf, int(n))
	right := consume(&r.peerBuf, int(n))
	inter := make([]int16, 0, n*2)
	for i := int64(0); i < n; i++ {
		inter = append(inter, f2i(left[i]), f2i(right[i]))
	}
	if err := r.snk.Write(inter); err != nil {
		r.log.Warn("recording: mp3 write failed", "err", err)
		r.failed = true
		return true
	}
	r.written += n
	return r.limitHit
}

// Close stops the mixer, finalizes the MP3 and reports the exact recorded
// duration measured from committed samples. It is safe to call more than once.
func (r *Recorder) Close() (time.Duration, error) {
	r.closeOnce.Do(func() {
		close(r.stopCh)
		<-r.doneCh

		r.mu.Lock()
		r.closed = true
		d := time.Duration(r.written) * (time.Duration(nsPerSample) * time.Nanosecond)
		r.mu.Unlock()

		cerr := r.snk.Close()
		ferr := r.file.Close()
		r.duration = d
		if cerr != nil {
			r.closeErr = cerr
		} else if ferr != nil {
			r.closeErr = ferr
		}
	})
	return r.duration, r.closeErr
}

// consume returns exactly n samples from *buf, padding the tail with silence
// when the buffer is short, and compacts the remainder in place.
func consume(buf *[]float32, n int) []float32 {
	out := make([]float32, n)
	m := copy(out, *buf)
	if m < len(*buf) {
		*buf = append((*buf)[:0], (*buf)[m:]...)
	} else {
		*buf = (*buf)[:0]
	}
	return out
}

func f2i(s float32) int16 {
	switch {
	case math.IsNaN(float64(s)):
		return 0
	case s >= 1:
		return math.MaxInt16
	case s <= -1:
		return math.MinInt16
	}
	return int16(s * 32767)
}
