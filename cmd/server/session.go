package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wacalls/internal/voip/call"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/signaling"
	"wacalls/internal/voip/wanode"
	"wacalls/internal/wa"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var ringingTimeout = 90 * time.Second

type Session struct {
	id   string
	name string
	mgr  *SessionManager
	log  *slog.Logger

	client *whatsmeow.Client
	reg    *callRegistry

	mu   sync.Mutex
	auth AuthSnapshot

	proxyMu   sync.RWMutex
	proxyInfo *ProxyInfo

	lastPulse atomic.Int64
	pulsing   atomic.Bool
}

func newSession(mgr *SessionManager, id, name string, client *whatsmeow.Client) *Session {
	s := &Session{
		id:     id,
		name:   name,
		mgr:    mgr,
		log:    mgr.log.With("session", id),
		client: client,
		auth:   AuthSnapshot{State: "connecting"},
		reg:    newCallRegistry(),
	}
	// Lê a config de proxy uma única vez (info() é chamado a cada broadcast SSE;
	// fazer DB read por sessão por broadcast seria caro em produção).
	if cfg, err := mgr.store.getProxy(context.Background(), id); err == nil && cfg.Enabled {
		mi := cfg.masked()
		s.proxyInfo = &mi
	}
	client.AddEventHandler(s.handleEvent)
	return s
}

func (s *Session) createCall(callID string, record *bool) *call.CallManager {
	cm := call.NewCallManager(wa.NewSocket(s.client), s.log)
	ac := &activeCall{cm: cm, rec: newCallRecorder(s.mgr.recordings, s.id, callID, record, s.log)}
	ac.stopRinging = s.wireCall(cm, callID, ac)
	s.reg.add(callID, ac)
	return cm
}

func (s *Session) wireCall(cm *call.CallManager, callID string, ac *activeCall) func() {
	var timeoutTimer *time.Timer
	var timeoutMu sync.Mutex

	stopTimeout := func() {
		timeoutMu.Lock()
		defer timeoutMu.Unlock()
		if timeoutTimer != nil {
			timeoutTimer.Stop()
			timeoutTimer = nil
		}
	}

	startTimeout := func() {
		timeoutMu.Lock()
		defer timeoutMu.Unlock()
		if timeoutTimer != nil {
			timeoutTimer.Stop()
		}
		timeoutTimer = time.AfterFunc(ringingTimeout, func() {
			if _, ok := s.reg.get(callID); !ok {
				return
			}
			if s.mgr.broker.isCallConnected(callID) {
				s.log.Info("call ringing timeout: call already active in broker, skipping", "call_id", callID)
				return
			}
			s.log.Info("call ringing timeout reached, ending stale call", "call_id", callID, "after", ringingTimeout)
			_ = cm.EndCall(context.Background(), core.EndCallReasonTimeout)
			s.removeCall(callID)
		})
	}

	cm.OnIncoming = func(c *call.CallInfo) {
		raw, _ := types.ParseJID(c.PeerJid)
		pj := resolvePeerJID(context.Background(), s.client, raw)
		peer := pj.String()
		peerPhone := claimedPhone(pj, c.CallerPn)
		s.mgr.broker.upsertCall(CallRecord{
			SessionID: s.id, CallID: c.CallID, Direction: "inbound", Peer: peer,
			PeerPhone: peerPhone,
			StartedAt: time.Now().UnixMilli(), Status: StatusRinging,
		})
		s.mgr.broker.emitIncoming(s.id, c.CallID, peer, peerPhone)
	}
	cm.OnStateChange = func(c *call.CallInfo) {
		if c.IsEnded() {
			s.log.Info("call ended", "call_id", c.CallID, "reason", string(c.StateData.EndReason))
			s.removeCall(c.CallID)
			if rec, ok := s.mgr.broker.getCall(c.CallID); !ok || rec.SessionID == s.id {
				s.mgr.broker.endCall(c.CallID, string(c.StateData.EndReason))
			}
			return
		}
		if c.StateData.State == core.CallStateActive || c.StateData.State == core.CallStateConnecting {
			stopTimeout()
		}
		dir := "outbound"
		if c.Direction == core.CallDirectionIncoming {
			dir = "inbound"
		}
		existing, _ := s.mgr.broker.getCall(c.CallID)
		rec := CallRecord{
			SessionID: s.id, CallID: c.CallID, Direction: dir, Peer: c.PeerJid,
			StartedAt: time.Now().UnixMilli(), Status: mapStatus(c.StateData.State),
		}
		if existing != nil {
			rec.Owner = existing.Owner
			rec.Peer = existing.Peer
			rec.PeerPhone = existing.PeerPhone
			rec.StartedAt = existing.StartedAt
		}
		s.mgr.broker.upsertCall(rec)
	}
	cm.OnEnded = func(c *call.CallInfo) {
		s.log.Info("call ended", "call_id", c.CallID, "reason", string(c.StateData.EndReason))
		s.removeCall(c.CallID)
		if rec, ok := s.mgr.broker.getCall(c.CallID); !ok || rec.SessionID == s.id {
			s.mgr.broker.endCall(c.CallID, string(c.StateData.EndReason))
		}
	}
	cm.OnPeerAudio = func(pcm16 []float32) {
		// Gravação roda numa ramificação paralela: não depende da ponte do
		// navegador existir (o peer continua sendo capturado mesmo sem bridge).
		ac.rec.writePeer(pcm16)
		acBridge, ok := s.reg.get(callID)
		if !ok || acBridge.bridge == nil {
			return
		}
		if err := acBridge.bridge.WritePCM(pcm16); err != nil {
			// Falha de escrita = entrega não aconteceu; loga em vez de descartar
			// silenciosamente (a ponte loga/encerra quando o socket cai).
			s.log.Debug("peer audio write failed", "call_id", callID, "err", err)
		}
	}
	// Uplink (operador → WhatsApp) para a gravação. FeedCapturedPCM chama este
	// callback fora do lock de mídia, então o tap nunca segura o áudio.
	cm.OnOperatorAudio = func(pcm16 []float32) {
		ac.rec.writeOperator(pcm16)
	}
	return func() {
		stopTimeout()
		startTimeout()
	}
}

func (s *Session) startIncomingCallTimer(callID string) {
	ac, ok := s.reg.get(callID)
	if !ok {
		return
	}
	ac.stopRinging()
}

func (s *Session) startOutgoing(ctx context.Context, peer types.JID, isVideo bool, record *bool) (string, error) {
	callID := signaling.GenerateCallID()
	cm := s.createCall(callID, record)
	if err := cm.StartCall(ctx, callID, peer, isVideo); err != nil {
		s.removeCall(callID)
		return "", err
	}
	return callID, nil
}

func (s *Session) callForEvent(from types.JID, data *waBinary.Node) (*activeCall, bool) {
	callID := callIDFromNode(wrapCall(from, data))
	if callID == "" {
		return nil, false
	}
	return s.reg.get(callID)
}

func (s *Session) onIncomingOffer(ctx context.Context, evt *events.CallOffer) {
	s.onIncomingOfferDirect(ctx, evt.From, wrapCall(evt.From, evt.Data))
}

func (s *Session) onIncomingOfferDirect(ctx context.Context, from types.JID, node *waBinary.Node) {
	callID := callIDFromNode(node)
	if callID == "" {
		return
	}
	if max := s.mgr.maxCalls; max > 0 && s.reg.count() >= max {
		s.log.Info("incoming call ignored: session at capacity (not rejected to avoid affecting other devices)",
			"call_id", callID, "current_calls", s.reg.count(), "max_calls", max,
			"peer", from.String())
		return
	}
	cm := s.createCall(callID, nil)
	cm.HandleCallOffer(ctx, node, from)
	s.startIncomingCallTimer(callID)
}

func (s *Session) rejectOffer(ctx context.Context, node *waBinary.Node, from types.JID) {
	info := signaling.ExtractNodeInfo(node)
	if info == nil {
		return
	}
	creator := wanode.AttrString(info.InnerNode.Attrs, "call-creator")
	if creator == "" {
		creator = from.String()
	}
	reject := signaling.BuildRejectStanza(from, info.CallID, wanode.MustJID(creator))
	_ = wa.NewSocket(s.client).SendNode(ctx, reject)
	s.log.Info("inbound call rejected via stanza", "call_id", info.CallID)
}

func (s *Session) handleEvent(rawEvt any) {
	ctx := context.Background()
	switch evt := rawEvt.(type) {
	case *events.Connected:
		if id := s.client.Store.ID; id != nil {
			_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, id.String())
		}
		s.setAuth(AuthSnapshot{State: "open", Paired: true})
		s.refreshPresence(ctx)
		s.startPresenceKeepalive()
	case *events.PushNameSetting:
		go s.refreshPresence(ctx)
	case *events.LoggedOut:
		s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
	case *events.CallOffer:
		s.onIncomingOffer(ctx, evt)
	case *events.CallAccept:
		s.log.Info("🔬 [CALL-DBG] accept node", "from", evt.From.String())
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			// COEX/multi-device: numa chamada ENTRANTE nós atendemos ENVIANDO
			// accept (doAccept), nunca RECEBENDO. Um accept recebido aqui vem de
			// outro device da própria conta (ex.: hosted "…:99") reivindicando a
			// chamada → transicionava pra "atendida" e sumia/não tocava o dock.
			// Ignoramos: assim o dock/IA continua podendo atender.
			if ac.cm.CurrentIsIncoming() || s.isSelfDevice(evt.From) {
				s.log.Info("🛡️ ignorando 'accept' recebido em chamada entrante (coex; mantém o dock)", "from", evt.From.String())
				return
			}
			ac.cm.HandleCallAccept(ctx, wrapCall(evt.From, evt.Data), evt.From)
		}
	case *events.CallTransport:
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			ac.cm.HandleCallTransport(ctx, wrapCall(evt.From, evt.Data), evt.From)
		}
	case *events.CallTerminate:
		s.log.Info("🔬 [CALL-DBG] terminate evt", "from", evt.From.String(), "self", s.isSelfDevice(evt.From))
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			// COEX/multi-device: um terminate/reject vindo de um device da NOSSA
			// PRÓPRIA conta (ex.: hosted "…:99") NÃO encerra a chamada — o chamador
			// ainda está tocando. Só o peer real (o chamador) pode encerrar.
			if s.isSelfDevice(evt.From) {
				s.log.Info("🛡️ ignorando 'terminate' de device irmão (mantém o ring)", "from", evt.From.String())
				return
			}
			ac.cm.HandleCallTerminate(wrapCall(evt.From, evt.Data))
		}
	case *events.CallReject:
		s.log.Info("🔬 [CALL-DBG] reject evt", "from", evt.From.String(), "self", s.isSelfDevice(evt.From))
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			if s.isSelfDevice(evt.From) {
				s.log.Info("🛡️ ignorando 'reject' de device irmão (mantém o ring)", "from", evt.From.String())
				return
			}
			ac.cm.HandleCallTerminate(wrapCall(evt.From, evt.Data))
		}
	}
}

func (s *Session) connect(ctx context.Context) error {
	s.mgr.resolveWAVersion(ctx)
	if s.client.Store.ID != nil {
		return s.client.Connect()
	}
	return s.startPairing(ctx)
}

func (s *Session) startPairing(ctx context.Context) error {
	s.mgr.resolveWAVersion(ctx)
	qrChan, err := s.client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := s.client.Connect(); err != nil {
		return err
	}
	go func() {
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				s.log.Info("scan the QR code to pair this session")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				s.setAuth(AuthSnapshot{State: "qr", QR: evt.Code})
				s.mgr.broker.emitSessionQR(s.id, evt.Code)
			case "success":
				if id := s.client.Store.ID; id != nil {
					_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, id.String())
				}
				s.setAuth(AuthSnapshot{State: "open", Paired: true})
			case "timeout":
				s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
			case "passkey-request":
				s.log.Warn("WhatsApp is requiring passkey authentication for this account; passkey pairing is not supported")
				s.setAuth(AuthSnapshot{State: "passkey_required", Paired: false})
			}
		}
	}()
	return nil
}

func (s *Session) setAuth(a AuthSnapshot) {
	s.mu.Lock()
	s.auth = a
	s.mu.Unlock()
	s.mgr.broker.emitAuthState(s.id, a)
	s.mgr.broker.emitSessionList(s.mgr.infos())
}

func (s *Session) info() SessionInfo {
	s.mu.Lock()
	a := s.auth
	s.mu.Unlock()
	jid := ""
	if id := s.client.Store.ID; id != nil {
		jid = id.String()
	}
	s.proxyMu.RLock()
	proxy := s.proxyInfo
	s.proxyMu.RUnlock()
	return SessionInfo{ID: s.id, Name: s.name, JID: jid, State: a.State, Paired: a.Paired || jid != "", Proxy: proxy}
}

// setProxyInfo atualiza o cache mascarado de proxy exibido em info(). Recebe a
// ProxyConfig bruta (com senha) e deriva a forma mascarada internamente.
func (s *Session) setProxyInfo(cfg ProxyConfig) {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	if !cfg.Enabled {
		s.proxyInfo = nil
		return
	}
	mi := cfg.masked()
	s.proxyInfo = &mi
}

func (s *Session) setBridge(callID string, b mediaBridge) {
	oldB, found := s.reg.setBridge(callID, b)
	if !found {
		b.Close()
		return
	}
	if oldB != nil {
		closeBridge(oldB)
	}
}

func (s *Session) removeCall(callID string) {
	ac, ok := s.reg.remove(callID)
	if !ok {
		return
	}
	if ac.rec != nil {
		ac.rec.Close()
	}
	if ac.bridge != nil {
		closeBridge(ac.bridge)
	}
	// Re-anuncia presença ativa ao fim da chamada: é logo APÓS a 1ª ligação que
	// o WA costuma marcar o companheiro (coex) como uncallable. Re-afirmar aqui
	// mantém as próximas chamadas tocando.
	go s.markAvailable(context.Background())
}

// closeBridge silently closes a Bridge without triggering OnTerminalICE.
// Must be used whenever we intentionally tear down the browser-side WebRTC
// (pickup, call transfer, session shutdown) to avoid the ICEConnectionStateClosed
// callback firing terminateCall and dropping the WhatsApp call.
func closeBridge(b mediaBridge) {
	b.DisableTerminate()
	b.Close()
}

// isSelfDevice: true quando o JID é de um device da NOSSA PRÓPRIA conta (mesmo
// user do nosso PN ou LID), ex.: o lado hosted da coex "…:99@hosted.lid".
func (s *Session) isSelfDevice(from types.JID) bool {
	if s.client == nil || s.client.Store == nil {
		return false
	}
	u := from.User
	if u == "" {
		return false
	}
	if lid := s.client.Store.LID; lid.User != "" && lid.User == u {
		return true
	}
	if id := s.client.Store.ID; id != nil && id.User == u {
		return true
	}
	return false
}

const presencePulseDuration = 30 * time.Second

const presencePulseMinGap = time.Hour

func (s *Session) markAvailable(ctx context.Context) {
	if s.client == nil || s.client.Store == nil || s.client.Store.ID == nil {
		return
	}
	if s.client.Store.PushName == "" {
		name := s.name
		if name == "" {
			name = "WaCalls"
		}
		s.client.Store.PushName = name
	}
	if err := s.client.SendPresence(ctx, types.PresenceAvailable); err != nil {
		s.log.Warn("presence available falhou", "err", err)
		return
	}
	s.log.Info("🟢 presença available anunciada (mantém companheiro callable)")
}

func (s *Session) refreshPresence(ctx context.Context) {
	if time.Since(time.Unix(0, s.lastPulse.Load())) >= presencePulseMinGap {
		s.presencePulse(ctx)
		return
	}
	if s.pulsing.Load() {
		return
	}
	if err := s.sendPresenceTimeout(ctx, types.PresenceUnavailable); err != nil {
		s.log.Warn("failed to send presence unavailable", "err", err)
	}
}

func (s *Session) presencePulse(ctx context.Context) {
	if !s.pulsing.CompareAndSwap(false, true) {
		return
	}
	defer s.pulsing.Store(false)
	if err := s.sendPresenceTimeout(ctx, types.PresenceAvailable); err != nil {
		if strings.Contains(err.Error(), "pushname") {
			s.log.Debug("presence pulse deferred until pushname arrives")
		} else {
			s.log.Warn("presence pulse failed", "err", err)
		}
		return
	}
	s.lastPulse.Store(time.Now().UnixNano())
	s.log.Info("presence pulse sent")
	select {
	case <-ctx.Done():
		return
	case <-time.After(presencePulseDuration):
	}
	if err := s.sendPresenceTimeout(ctx, types.PresenceUnavailable); err != nil {
		s.log.Warn("presence pulse: failed to return to unavailable", "err", err)
	} else {
		s.log.Debug("presence pulse ended")
	}
}

func (s *Session) sendPresenceTimeout(ctx context.Context, state types.Presence) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.client.SendPresence(ctx, state)
}

func (s *Session) startPresenceKeepalive() {
	go func() {
		t := time.NewTicker(4 * time.Minute)
		defer t.Stop()
		for range t.C {
			if s.client == nil || !s.client.IsConnected() {
				continue
			}
			s.refreshPresence(context.Background())
		}
	}()
}

func (s *Session) terminateCall(callID string, reason core.EndCallReason) {
	ac, ok := s.reg.get(callID)
	if !ok {
		return
	}
	_ = ac.cm.EndCall(context.Background(), reason)
}

func (s *Session) teardownAllCalls() {
	for _, ac := range s.reg.drain() {
		_ = ac.cm.EndCall(context.Background(), core.EndCallReasonUserEnded)
		if ac.rec != nil {
			ac.rec.Close()
		}
		if ac.bridge != nil {
			closeBridge(ac.bridge)
		}
	}
}

func (s *Session) replaceClient(client *whatsmeow.Client) {
	s.teardownAllCalls()
	s.client.Disconnect()
	s.client = client
	client.AddEventHandler(s.handleEvent)
}

func (s *Session) shutdown() {
	s.teardownAllCalls()
	s.client.Disconnect()
}

func (s *Session) SendPresence(ctx context.Context, state types.Presence) error {
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client == nil || !client.IsConnected() {
		return fmt.Errorf("session not connected")
	}
	return client.SendPresence(ctx, state)
}

func mapStatus(state core.CallState) CallStatus {
	switch state {
	case core.CallStateActive:
		return StatusConnected
	case core.CallStateEnded:
		return StatusEnded
	case core.CallStateInitiating:
		return StatusStarting
	default:
		return StatusRinging
	}
}
