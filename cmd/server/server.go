package main

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"time"

	"wacalls/internal/voip/recording"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

// recordConfig carries the process-wide call-recording settings.
type recordConfig struct {
	enabled bool
	dir     string
	ttl     time.Duration
}

type server struct {
	broker    *Broker
	sessions  *SessionManager
	log       *slog.Logger
	staticDir string
	// apiKey é a WACALLS_API_KEY efetiva do processo; usada só para assinar os
	// tickets curtos do WebSocket de mídia.
	apiKey string
	// recordings é nil quando a gravação está desativada.
	recordings *recording.Store
}

func openDB(dbPath string) (*sql.DB, error) {
	dsn := "file:" + dbPath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func newServer(ctx context.Context, dbPath, staticDir string, maxCalls int, waVersionURLs []string, rec recordConfig, log *slog.Logger) (*server, error) {
	db, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Noop)
	store.DeviceProps.Os = proto.String("Windows")
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	if err := container.Upgrade(ctx); err != nil {
		return nil, err
	}
	store, err := newSessionStore(ctx, db)
	if err != nil {
		return nil, err
	}

	waLogger := waLog.Noop
	if log.Enabled(ctx, slog.LevelDebug) {
		waLogger = waLog.Stdout("WA", "INFO", true)
	}

	var recordings *recording.Store
	if rec.enabled {
		dir := rec.dir
		if dir == "" {
			dir = filepath.Join(filepath.Dir(dbPath), "recordings")
		}
		st, err := recording.NewStore(dir, rec.ttl, log)
		if err != nil {
			return nil, err
		}
		recordings = st
	}

	broker := NewBroker()
	mgr := newSessionManager(ctx, container, broker, store, waLogger, log, maxCalls, newWAVersionResolver(log, waVersionURLs), recordings)
	broker.SnapshotFn = mgr.snapshotEvents

	return &server{broker: broker, sessions: mgr, log: log, staticDir: staticDir, recordings: recordings}, nil
}
