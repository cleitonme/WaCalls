package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"wacalls/internal/voip/recording"
)

// newRecordingTestServer builds a test server with one session and a live
// recording store wired into both the server and its session manager.
func newRecordingTestServer(t *testing.T) (*testServer, string, *recording.Store) {
	t.Helper()
	srv, sid := newTestServerWithSession(t)
	st, err := recording.NewStore(t.TempDir(), time.Hour, slog.Default())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)
	srv.recordings = st
	srv.sessions.recordings = st
	return srv, sid, st
}

// addSession registers a second, independent session on the same server.
func addSession(t *testing.T, srv *testServer) string {
	t.Helper()
	sid := newSessionID()
	if err := srv.sessions.store.insert(srv.sessions.appCtx, sid, "Sess B"); err != nil {
		t.Fatal(err)
	}
	client := newWAClient(srv.sessions, srv.sessions.container.NewDevice(), sid)
	srv.sessions.register(newSession(srv.sessions, sid, "Sess B", client))
	return sid
}

func writeRecording(t *testing.T, st *recording.Store, sid, callID string) {
	t.Helper()
	r, err := st.Create(sid, callID)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	op := make([]float32, 1600)
	peer := make([]float32, 1600)
	for i := range op {
		op[i] = 0.1
		peer[i] = -0.1
	}
	r.WriteOperator(op)
	r.WritePeer(peer)
	if _, err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCallRecordingRequiresAuth(t *testing.T) {
	srv, sid, _ := newRecordingTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sid+"/calls/CALL/recording", nil)
	// No X-API-Key header.
	w := httptest.NewRecorder()
	srv.routes().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without API key, got %d", w.Code)
	}
}

func TestCallRecordingUnknownSession(t *testing.T) {
	srv, _, _ := newRecordingTestServer(t)
	w := srv.do(t, http.MethodGet, "/api/sessions/naoexiste/calls/CALL/recording", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown session, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestCallRecordingNotFound(t *testing.T) {
	srv, sid, _ := newRecordingTestServer(t)
	w := srv.do(t, http.MethodGet, "/api/sessions/"+sid+"/calls/SEMGRAVACAO/recording", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 without a recording, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestCallRecordingServesMP3(t *testing.T) {
	srv, sid, st := newRecordingTestServer(t)
	callID := "0123456789ABCDEF0123456789ABCDEF"
	writeRecording(t, st, sid, callID)

	w := srv.do(t, http.MethodGet, "/api/sessions/"+sid+"/calls/"+callID+"/recording", "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "audio/mpeg" {
		t.Fatalf("Content-Type = %q, want audio/mpeg", got)
	}
	if got := w.Header().Get("Content-Disposition"); got == "" || !strings.Contains(got, callID+".mp3") {
		t.Fatalf("Content-Disposition = %q, want attachment with %s.mp3", got, callID)
	}
	if w.Body.Len() == 0 {
		t.Fatal("recording body is empty")
	}
}

func TestCallRecordingSessionScoped(t *testing.T) {
	srv, sidA, st := newRecordingTestServer(t)
	sidB := addSession(t, srv)
	callID := "AAAABBBBCCCCDDDDEEEEFFFF00001111"
	writeRecording(t, st, sidA, callID)

	w := srv.do(t, http.MethodGet, "/api/sessions/"+sidB+"/calls/"+callID+"/recording", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-session fetch, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestCallRecordingExpiredReturns404(t *testing.T) {
	srv, sid, st := newRecordingTestServer(t)
	callID := "DEADBEEFDEADBEEFDEADBEEFDEADBEEF"
	writeRecording(t, st, sid, callID)

	if removed := st.Cleanup(time.Now().Add(2 * time.Hour)); removed == 0 {
		t.Fatal("expected janitor to delete the expired recording")
	}

	w := srv.do(t, http.MethodGet, "/api/sessions/"+sid+"/calls/"+callID+"/recording", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after expiry, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestCallRecordingDisabledReturns404(t *testing.T) {
	srv, sid := newTestServerWithSession(t) // recordings == nil
	w := srv.do(t, http.MethodGet, "/api/sessions/"+sid+"/calls/CALL/recording", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when recording disabled, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestNewCallRecorderOverride(t *testing.T) {
	st, err := recording.NewStore(t.TempDir(), time.Hour, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	yes, no := true, false
	cases := []struct {
		name  string
		store *recording.Store
		opt   *bool
		want  bool
	}{
		{"global off", nil, nil, false},
		{"global off ignores per-call true", nil, &yes, false},
		{"default on", st, nil, true},
		{"explicit true", st, &yes, true},
		{"explicit false", st, &no, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cr := newCallRecorder(tc.store, "sid", "CALL", tc.opt, slog.Default())
			if cr.enabled != tc.want {
				t.Fatalf("enabled = %v, want %v", cr.enabled, tc.want)
			}
		})
	}
}

func TestCallRecorderWritesWhenEnabled(t *testing.T) {
	st, err := recording.NewStore(t.TempDir(), time.Hour, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	cr := newCallRecorder(st, "sid", "CALL1", nil, slog.Default())
	cr.writeOperator([]float32{0.1, 0.2})
	cr.writePeer([]float32{0.3, 0.4})
	cr.Close()

	path, ok := st.Path("sid", "CALL1")
	if !ok {
		t.Fatal("recording was not created")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("recording file is empty")
	}
}

func TestCallRecorderDisabledWritesNothing(t *testing.T) {
	cr := newCallRecorder(nil, "sid", "CALL2", nil, slog.Default())
	cr.writeOperator([]float32{0.1})
	cr.writePeer([]float32{0.2})
	cr.Close() // must not panic, must not create anything
}

func TestCallRecorderExplicitFalseSkips(t *testing.T) {
	st, err := recording.NewStore(t.TempDir(), time.Hour, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	f := false
	cr := newCallRecorder(st, "sid", "CALL3", &f, slog.Default())
	cr.writeOperator([]float32{0.1})
	cr.Close()
	if _, ok := st.Path("sid", "CALL3"); ok {
		t.Fatal("explicit record=false must not create a recording")
	}
}
