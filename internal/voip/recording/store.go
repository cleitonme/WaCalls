package recording

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultTTL is how long a recording file lives after it is created.
const DefaultTTL = 60 * time.Minute

// defaultCleanupInterval is how often the janitor sweeps expired recordings.
const defaultCleanupInterval = time.Minute

type entry struct {
	path      string
	createdAt time.Time
	rec       *Recorder
}

// Store owns the recordings directory: it creates recorders, answers lookups
// by (session, call) for downloads, and deletes each file when its TTL expires.
type Store struct {
	dir      string
	ttl      time.Duration
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]*entry

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// NewStore creates the recordings directory, indexes any files left by a
// previous run, and starts the expiry janitor.
func NewStore(dir string, ttl time.Duration, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:      dir,
		ttl:      ttl,
		interval: defaultCleanupInterval,
		log:      log,
		now:      time.Now,
		entries:  map[string]*entry{},
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	s.loadExisting()
	go s.janitor()
	return s, nil
}

// Dir reports the recordings root directory.
func (s *Store) Dir() string { return s.dir }

// TTL reports the configured retention.
func (s *Store) TTL() time.Duration { return s.ttl }

func storeKey(sid, callID string) string { return sid + "\x00" + callID }

// sanitize keeps only characters that are safe in a file name. Call IDs are
// 32-char uppercase hex; the guard is defensive against peer-supplied IDs.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "recording"
	}
	return b.String()
}

// Create starts a recorder for (sid, callID) writing to
// <dir>/<sid>/<callID>.mp3. The recording stops on its own after the TTL.
func (s *Store) Create(sid, callID string) (*Recorder, error) {
	dir := filepath.Join(s.dir, sanitize(sid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, sanitize(callID)+".mp3")
	createdAt := s.now()

	rec, err := newRecorder(Options{Path: path, MaxDuration: s.ttl, Log: s.log}, nil)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.entries[storeKey(sid, callID)] = &entry{path: path, createdAt: createdAt, rec: rec}
	s.mu.Unlock()
	return rec, nil
}

// Path returns the MP3 path for (sid, callID) if a live (non-expired) file is
// indexed. The (sid, callID) key scopes downloads to the session.
func (s *Store) Path(sid, callID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[storeKey(sid, callID)]
	if !ok {
		return "", false
	}
	if _, err := os.Stat(e.path); err != nil {
		return "", false
	}
	return e.path, true
}

// Count reports how many recordings are currently indexed (tests/inspection).
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Cleanup deletes every recording older than the TTL relative to now and
// returns how many were removed. Active recorders are finalized first.
func (s *Store) Cleanup(now time.Time) int {
	s.mu.Lock()
	var expired []*entry
	for k, e := range s.entries {
		if now.Sub(e.createdAt) >= s.ttl {
			expired = append(expired, e)
			delete(s.entries, k)
		}
	}
	s.mu.Unlock()

	for _, e := range expired {
		if e.rec != nil {
			if _, err := e.rec.Close(); err != nil {
				s.log.Warn("recording: close on expiry failed", "path", e.path, "err", err)
			}
		}
		if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
			s.log.Warn("recording: delete on expiry failed", "path", e.path, "err", err)
		}
	}
	return len(expired)
}

// loadExisting indexes files left by a previous process so they can still be
// downloaded and are swept by the TTL. Creation time is approximated by the
// file's modification time (a crash mid-call may over-retain slightly).
func (s *Store) loadExisting() {
	sessions, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, sd := range sessions {
		if !sd.IsDir() {
			continue
		}
		sid := sd.Name()
		files, err := os.ReadDir(filepath.Join(s.dir, sid))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".mp3") {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			path := filepath.Join(s.dir, sid, f.Name())
			callID := strings.TrimSuffix(f.Name(), ".mp3")
			s.entries[storeKey(sid, callID)] = &entry{path: path, createdAt: info.ModTime()}
		}
	}
	s.Cleanup(s.now())
}

func (s *Store) janitor() {
	defer close(s.done)
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.Cleanup(s.now())
		}
	}
}

// Close stops the janitor and finalizes any recording still in progress.
func (s *Store) Close() {
	s.closeOnce.Do(func() {
		close(s.stop)
		<-s.done

		s.mu.Lock()
		entries := make([]*entry, 0, len(s.entries))
		for _, e := range s.entries {
			entries = append(entries, e)
		}
		s.mu.Unlock()

		for _, e := range entries {
			if e.rec != nil {
				_, _ = e.rec.Close()
			}
		}
	})
}
