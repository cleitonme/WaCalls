package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"wacalls/internal/voip/recording"

	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type SessionManager struct {
	appCtx    context.Context
	container *sqlstore.Container
	broker    *Broker
	store     *sessionStore
	waLogger  waLog.Logger
	log       *slog.Logger
	maxCalls  int
	waVersion *waVersionResolver
	// recordings é nil quando a gravação de chamadas está desativada.
	recordings *recording.Store

	mu       sync.RWMutex
	sessions map[string]*Session
	order    []string

	impMu   sync.Mutex
	imports map[string]importStatus
}

func newSessionManager(ctx context.Context, container *sqlstore.Container, broker *Broker, store *sessionStore, waLogger waLog.Logger, log *slog.Logger, maxCalls int, waVersion *waVersionResolver, recordings *recording.Store) *SessionManager {
	m := &SessionManager{
		appCtx:     ctx,
		container:  container,
		broker:     broker,
		store:      store,
		waLogger:   waLogger,
		log:        log,
		maxCalls:   maxCalls,
		waVersion:  waVersion,
		recordings: recordings,
		sessions:   map[string]*Session{},
		imports:    map[string]importStatus{},
	}
	m.startPresenceKeepalive()
	return m
}

// resolveWAVersion aplica a versão do WhatsApp Web mais recente antes de um
// handshake. Nil (testes) desliga a resolução, mantendo a versão do whatsmeow.
func (m *SessionManager) resolveWAVersion(ctx context.Context) {
	if m.waVersion != nil {
		m.waVersion.Resolve(ctx)
	}
}

func (m *SessionManager) setImportStatus(sid string, st importStatus) {
	m.impMu.Lock()
	m.imports[sid] = st
	m.impMu.Unlock()
}

func (m *SessionManager) getImportStatus(sid string) (importStatus, bool) {
	m.impMu.Lock()
	defer m.impMu.Unlock()
	st, ok := m.imports[sid]
	return st, ok
}

// ImportCredentials replaces the given session's device with imported credentials,
// writes them to whatsmeow's store, and reconnects the session under the new JID.
func (m *SessionManager) ImportCredentials(ctx context.Context, sid string, creds *SessionCredentials) error {
	sess, ok := m.Get(sid)
	if !ok {
		return fmt.Errorf("no session %s", sid)
	}
	jid, err := types.ParseJID(creds.JID)
	if err != nil {
		return fmt.Errorf("invalid jid %q: %w", creds.JID, err)
	}
	if err := writeSessionToWhatsmeow(m.store.DB(), jid.String(), creds, m.log); err != nil {
		return fmt.Errorf("writing session: %w", err)
	}
	device, err := m.container.GetDevice(ctx, jid)
	if err != nil || device == nil {
		return fmt.Errorf("loading imported device: %w", err)
	}
	sess.replaceClient(newWAClient(m, device, sid))
	if err := m.store.setJID(ctx, sid, jid.String()); err != nil {
		return fmt.Errorf("updating session jid: %w", err)
	}
	if err := sess.connect(ctx); err != nil {
		return fmt.Errorf("connecting imported session: %w", err)
	}
	m.broker.emitSessionList(m.infos())
	m.log.Info("session imported", "session", sid, "jid", jid.String())
	return nil
}

func (m *SessionManager) register(s *Session) {
	m.mu.Lock()
	m.sessions[s.id] = s
	m.order = append(m.order, s.id)
	m.mu.Unlock()
}

func (m *SessionManager) unregister(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	for i, x := range m.order {
		if x == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
}

func (m *SessionManager) Get(id string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *SessionManager) infos() []SessionInfo {
	m.mu.RLock()
	ordered := make([]*Session, 0, len(m.order))
	for _, id := range m.order {
		if s, ok := m.sessions[id]; ok {
			ordered = append(ordered, s)
		}
	}
	m.mu.RUnlock()
	out := make([]SessionInfo, 0, len(ordered))
	for _, s := range ordered {
		out = append(out, s.info())
	}
	return out
}

func (m *SessionManager) snapshotEvents() []any {
	return []any{map[string]any{"type": "session-list", "sessions": m.infos()}}
}

func (m *SessionManager) Restore(ctx context.Context) error {
	rows, err := m.store.list(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.JID == "" {
			// Mantém a sessão sem tentar conectar
			device := m.container.NewDevice()
			client := newWAClient(m, device, row.ID)
			s := newSession(m, row.ID, row.Name, client)
			m.register(s)
			continue
		}
		jid, err := types.ParseJID(row.JID)
		if err != nil {
			m.log.Warn("dropping session with unparseable jid", "session", row.ID, "jid", row.JID)
			_ = m.store.delete(ctx, row.ID)
			continue
		}
		device, err := m.container.GetDevice(ctx, jid)
		if err != nil || device == nil {
			m.log.Warn("dropping session with no stored device", "session", row.ID, "jid", row.JID, "err", err)
			_ = m.store.delete(ctx, row.ID)
			continue
		}
		client := newWAClient(m, device, row.ID)
		s := newSession(m, row.ID, row.Name, client)
		m.register(s)
		if err := s.connect(ctx); err != nil {
			m.log.Error("session connect failed", "session", row.ID, "err", err)
		}
	}
	m.broker.emitSessionList(m.infos())
	m.log.Info("sessions restored", "count", len(m.infos()))
	return nil
}

func (m *SessionManager) Create(name string) (string, error) {
	id := newSessionID()
	if err := m.store.insert(m.appCtx, id, name); err != nil {
		return "", err
	}
	device := m.container.NewDevice()
	client := newWAClient(m, device, id)
	s := newSession(m, id, name, client)
	m.register(s)
	m.broker.emitSessionList(m.infos())
	if err := s.startPairing(m.appCtx); err != nil {
		m.log.Error("start pairing failed", "session", id, "err", err)
		return "", fmt.Errorf("start pairing: %w", err)
	}
	m.log.Info("session created", "session", id, "name", name)
	return id, nil
}

func (m *SessionManager) Delete(ctx context.Context, id string) error {
	s, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("no session %s", id)
	}
	if s.client.Store.ID != nil {
		if err := s.client.Logout(ctx); err != nil {
			m.log.Warn("logout failed; deleting locally", "session", id, "err", err)
			_ = m.container.DeleteDevice(ctx, s.client.Store)
		}
	} else {
		s.client.Disconnect()
		_ = m.container.DeleteDevice(ctx, s.client.Store)
	}
	s.teardownAllCalls()
	m.unregister(id)
	_ = m.store.delete(ctx, id)
	m.broker.emitSessionList(m.infos())
	m.log.Info("session deleted", "session", id)
	return nil
}

func (m *SessionManager) Logout(ctx context.Context, id string) error {
	s, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("no session %s", id)
	}
	if s.client.Store.ID != nil {
		if err := s.client.Logout(ctx); err != nil {
			m.log.Warn("logout failed", "session", id, "err", err)
		}
	}
	s.replaceClient(newWAClient(m, m.container.NewDevice(), id))
	_ = m.store.setJID(ctx, id, "")
	s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
	m.log.Info("session disconnected", "session", id)
	return nil
}

func (m *SessionManager) Pair(id string) error {
	s, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("no session %s", id)
	}
	if s.client.Store.ID != nil {
		return fmt.Errorf("session already paired")
	}
	s.replaceClient(newWAClient(m, m.container.NewDevice(), id))
	if err := s.startPairing(m.appCtx); err != nil {
		return fmt.Errorf("start pairing: %w", err)
	}
	m.broker.emitSessionList(m.infos())
	m.log.Info("session re-pairing", "session", id)
	return nil
}

func (m *SessionManager) disconnectAll() {
	m.mu.RLock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.RUnlock()
	for _, s := range all {
		s.shutdown()
	}
}

func (m *SessionManager) startPresenceKeepalive() {
	interval := 24 * time.Hour
	if durVal := os.Getenv("WA_PRESENCE_INTERVAL"); durVal != "" {
		if d, err := time.ParseDuration(durVal); err == nil && d > 0 {
			interval = d
		}
	} else if envVal := os.Getenv("WA_PRESENCE_INTERVAL_HOURS"); envVal != "" {
		if h, err := strconv.Atoi(envVal); err == nil && h > 0 {
			interval = time.Duration(h) * time.Hour
		}
	}
	m.log.Info("presence keepalive worker started", "interval", interval)
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-m.appCtx.Done():
				return
			case <-ticker.C:
				m.pulseAll()
			}
		}
	}()
}

func (m *SessionManager) pulseAll() {
	m.mu.RLock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.RUnlock()

	for _, s := range sessions {
		s.mu.Lock()
		client := s.client
		s.mu.Unlock()
		if client != nil && client.IsConnected() {
			go s.presencePulse(m.appCtx)
		}
	}
}
