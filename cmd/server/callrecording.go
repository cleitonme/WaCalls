package main

import (
	"log/slog"
	"os"
	"sync"

	"wacalls/internal/voip/recording"
)

// callRecorder bridges a live call to the recording store. The actual Recorder
// is created lazily on the first audio frame so the ringing period before the
// media connects is not captured as leading silence.
type callRecorder struct {
	store   *recording.Store
	sid     string
	callID  string
	enabled bool
	log     *slog.Logger

	once sync.Once
	mu   sync.Mutex
	rec  *recording.Recorder
	done bool
}

// newCallRecorder decides whether this call should be recorded. A nil store or
// an explicit per-call false disables it; otherwise it follows the server
// default (recording on).
func newCallRecorder(store *recording.Store, sid, callID string, override *bool, log *slog.Logger) *callRecorder {
	if log == nil {
		log = slog.Default()
	}
	enabled := store != nil
	if override != nil {
		enabled = enabled && *override
	}
	return &callRecorder{store: store, sid: sid, callID: callID, enabled: enabled, log: log}
}

func (c *callRecorder) writeOperator(pcm []float32) {
	if c == nil || len(pcm) == 0 {
		return
	}
	if r := c.ensure(); r != nil {
		r.WriteOperator(pcm)
	}
}

func (c *callRecorder) writePeer(pcm []float32) {
	if c == nil || len(pcm) == 0 {
		return
	}
	if r := c.ensure(); r != nil {
		r.WritePeer(pcm)
	}
}

func (c *callRecorder) ensure() *recording.Recorder {
	if c == nil || !c.enabled {
		return nil
	}
	c.once.Do(func() {
		c.mu.Lock()
		if c.done {
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()

		rec, err := c.store.Create(c.sid, c.callID)
		if err != nil {
			c.log.Warn("recording: start failed", "session", c.sid, "call_id", c.callID, "err", err)
			return
		}

		c.mu.Lock()
		if c.done {
			c.mu.Unlock()
			// Lost a race with Close: finalize and drop the stray file.
			_, _ = rec.Close()
			if p, ok := c.store.Path(c.sid, c.callID); ok {
				_ = os.Remove(p)
			}
			return
		}
		c.rec = rec
		c.mu.Unlock()
	})

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return nil
	}
	return c.rec
}

// Close finalizes the MP3 (if it ever started) and removes a zero-length file
// left by a call that never produced audio.
func (c *callRecorder) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.done {
		c.mu.Unlock()
		return
	}
	c.done = true
	rec := c.rec
	c.mu.Unlock()

	if rec == nil {
		return
	}
	if _, err := rec.Close(); err != nil {
		c.log.Warn("recording: close failed", "session", c.sid, "call_id", c.callID, "err", err)
	}
	if p, ok := c.store.Path(c.sid, c.callID); ok {
		if info, err := os.Stat(p); err == nil && info.Size() == 0 {
			_ = os.Remove(p)
		}
	}
}
