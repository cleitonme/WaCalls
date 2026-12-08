package recording

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"log/slog"
)

func newTestStore(t *testing.T, ttl time.Duration) *Store {
	t.Helper()
	st, err := NewStore(t.TempDir(), ttl, slog.Default())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func TestStoreCreatePathScopedBySession(t *testing.T) {
	st := newTestStore(t, time.Hour)

	rec, err := st.Create("session-a", "CALL1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rec.WriteOperator([]float32{0.1, 0.2})
	if _, err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	path, ok := st.Path("session-a", "CALL1")
	if !ok {
		t.Fatal("expected recording to be indexed")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("recording file missing: %v", err)
	}
	if _, ok := st.Path("session-b", "CALL1"); ok {
		t.Fatal("recording must not be reachable from another session")
	}
	if _, ok := st.Path("session-a", "OTHER"); ok {
		t.Fatal("unknown call must not resolve")
	}
}

func TestStoreCleanupDeletesExpired(t *testing.T) {
	st := newTestStore(t, time.Hour)

	old, err := st.Create("sid", "OLD")
	if err != nil {
		t.Fatal(err)
	}
	old.WriteOperator([]float32{0.1})
	_, _ = old.Close()
	fresh, err := st.Create("sid", "FRESH")
	if err != nil {
		t.Fatal(err)
	}
	fresh.WritePeer([]float32{0.1})
	_, _ = fresh.Close()

	oldPath, _ := st.Path("sid", "OLD")

	removed := st.Cleanup(time.Now().Add(2 * time.Hour))
	if removed != 2 {
		t.Fatalf("Cleanup removed %d, want 2", removed)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expired file still exists (err=%v)", err)
	}
	if _, ok := st.Path("sid", "OLD"); ok {
		t.Fatal("expired recording still indexed")
	}
	if st.Count() != 0 {
		t.Fatalf("store still has %d entries", st.Count())
	}
}

func TestStoreCleanupRespectsTTL(t *testing.T) {
	st := newTestStore(t, time.Hour)
	rec, err := st.Create("sid", "KEEP")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rec.Close()

	if removed := st.Cleanup(time.Now().Add(30 * time.Minute)); removed != 0 {
		t.Fatalf("Cleanup removed %d before TTL, want 0", removed)
	}
	if _, ok := st.Path("sid", "KEEP"); !ok {
		t.Fatal("recording should survive before TTL")
	}
	if removed := st.Cleanup(time.Now().Add(61 * time.Minute)); removed != 1 {
		t.Fatalf("Cleanup removed %d after TTL, want 1", removed)
	}
}

// TestStoreLoadExistingSweepsOrphans proves files left by a previous process are
// indexed for download and removed once older than the TTL.
func TestStoreLoadExistingSweepsOrphans(t *testing.T) {
	dir := t.TempDir()
	sidDir := filepath.Join(dir, "session-x")
	if err := os.MkdirAll(sidDir, 0o755); err != nil {
		t.Fatal(err)
	}

	freshPath := filepath.Join(sidDir, "FRESH.mp3")
	oldPath := filepath.Join(sidDir, "OLD.mp3")
	if err := os.WriteFile(freshPath, []byte("fresh"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldPath, old, old); err != nil {
		t.Fatal(err)
	}

	st, err := NewStore(dir, time.Hour, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	if _, ok := st.Path("session-x", "FRESH"); !ok {
		t.Fatal("fresh orphan should be indexed")
	}
	if _, ok := st.Path("session-x", "OLD"); ok {
		t.Fatal("old orphan should have been swept on startup")
	}
}
