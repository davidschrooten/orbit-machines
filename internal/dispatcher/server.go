// Package dispatcher implements the HTTP/WebSocket session gateway and
// control-plane heartbeat loop for orbit-dispatcher.
package dispatcher

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/davidschrooten/orbit-machines/internal/domain"
	"github.com/davidschrooten/orbit-machines/internal/k8s"
	"github.com/davidschrooten/orbit-machines/internal/orbitclient"
	"github.com/davidschrooten/orbit-machines/internal/protocol"
	"github.com/davidschrooten/orbit-machines/internal/ticket"
	"golang.org/x/sync/errgroup"
)

const defaultMaxConnsPerUser = 16

// ServerConfig holds dependencies for the dispatcher Server.
type ServerConfig struct {
	OrbitURL          string
	ClusterToken      string
	MaxConcurrentPods int
	MaxConnsPerUser   int
	TicketCodec       *ticket.Codec
	FrameCodec        *protocol.FrameCodec
	Orchestrator      k8s.PodOrchestrator
	OrbitClient       orbitclient.ControlPlaneClient
	Logger            *slog.Logger
	Now               func() time.Time
}

// Server is the HTTP/WebSocket session gateway and heartbeat runner.
type Server struct {
	orbitURL          string
	clusterToken      string
	maxConcurrentPods int
	maxConnsPerUser   int
	ticketCodec       *ticket.Codec
	frameCodec        *protocol.FrameCodec
	orchestrator      k8s.PodOrchestrator
	orbitClient       orbitclient.ControlPlaneClient
	logger            *slog.Logger
	now               func() time.Time

	mu            sync.Mutex
	nextSessionID uint64
	sessions      map[string]map[uint64]context.CancelFunc
	endpoints     map[string]k8s.PodEndpoint
}

// NewServer validates cfg and constructs a Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if len(strings.TrimSpace(cfg.ClusterToken)) < ticket.MinSecretLength {
		return nil, fmt.Errorf("%w: clusterToken is required", domain.ErrInvalidConfig)
	}
	if cfg.TicketCodec == nil || cfg.FrameCodec == nil || cfg.Orchestrator == nil {
		return nil, fmt.Errorf("%w: TicketCodec, FrameCodec, and Orchestrator are required", domain.ErrInvalidConfig)
	}
	maxPods := cfg.MaxConcurrentPods
	if maxPods <= 0 {
		maxPods = 25
	}
	maxConns := cfg.MaxConnsPerUser
	if maxConns <= 0 {
		maxConns = defaultMaxConnsPerUser
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Server{
		orbitURL:          strings.TrimRight(strings.TrimSpace(cfg.OrbitURL), "/"),
		clusterToken:      strings.TrimSpace(cfg.ClusterToken),
		maxConcurrentPods: maxPods,
		maxConnsPerUser:   maxConns,
		ticketCodec:       cfg.TicketCodec,
		frameCodec:        cfg.FrameCodec,
		orchestrator:      cfg.Orchestrator,
		orbitClient:       cfg.OrbitClient,
		logger:            logger,
		now:               nowFn,
		sessions:          make(map[string]map[uint64]context.CancelFunc),
		endpoints:         make(map[string]k8s.PodEndpoint),
	}, nil
}

// Handler returns the http.Handler serving /healthz, /readyz, /ws/terminal, and /api/v1/sessions/{ws_id}/{sub}.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleHealthz)
	mux.HandleFunc("GET /ws/terminal", s.handleTerminalWS)
	mux.HandleFunc("DELETE /ws/terminal", s.handleTerminalShutdown)
	mux.HandleFunc("POST /ws/terminal", s.handleTerminalShutdown)
	mux.HandleFunc("DELETE /api/v1/sessions/{ws_id}/{sub}", s.handleDeleteSession)
	return mux
}

// SendHeartbeatOnce collects active Pod status, sends a heartbeat to Orbit, and revokes any listed sessions.
func (s *Server) SendHeartbeatOnce(ctx context.Context) error {
	if s.orbitClient == nil {
		return nil
	}
	active, err := s.orchestrator.ListActivePods(ctx)
	if err != nil {
		return err
	}

	statuses := make([]protocol.SessionStatus, 0, len(active))
	for _, p := range active {
		statuses = append(statuses, protocol.SessionStatus{
			WorkspaceID: p.MachineID.WorkspaceID(),
			Subject:     p.MachineID.UserID(),
			PodName:     p.PodName,
			Phase:       p.Phase,
			Tier:        p.Tier,
			IdleSeconds: p.IdleSeconds,
		})
	}

	resp, err := s.orbitClient.SendHeartbeat(ctx, protocol.HeartbeatRequest{
		ActivePods:        len(active),
		MaxConcurrentPods: s.maxConcurrentPods,
		Sessions:          statuses,
	})
	if err != nil {
		return err
	}

	for _, revoked := range resp.RevokeSessions {
		for _, p := range active {
			fullKey := p.MachineID.WorkspaceID() + "/" + p.MachineID.UserID()
			if revoked == p.MachineID.UserID() || revoked == fullKey {
				s.cancelActiveSession(p.MachineID)
				_ = s.orchestrator.DeletePod(ctx, p.MachineID)
			}
		}
	}
	return nil
}

// RunHeartbeatLoop periodically executes SendHeartbeatOnce until ctx is canceled.
func (s *Server) RunHeartbeatLoop(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	_ = s.SendHeartbeatOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			_ = s.SendHeartbeatOnce(ctx)
		}
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("action")), "shutdown") {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	claims, err := s.ticketCodec.Verify(rawTicket, s.now())
	if err != nil {
		http.Error(w, "invalid or expired session ticket", http.StatusUnauthorized)
		return
	}

	mid, _ := claims.MachineID()

	sessCtx, sessCancel := context.WithCancel(r.Context())
	connID, allowed := s.tryRegisterActiveSession(mid, sessCancel)
	if !allowed {
		sessCancel()
		http.Error(w, "too many concurrent terminal sessions", http.StatusTooManyRequests)
		return
	}
	defer func() {
		sessCancel()
		s.unregisterActiveSession(mid, connID)
	}()

	clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.allowedOriginPatterns(claims),
	})
	if err != nil {
		return
	}
	clientConn.SetReadLimit(64 << 20)
	defer func() { _ = clientConn.CloseNow() }()

	effectiveOrbitURL := s.resolveEffectiveOrbitURL(claims)
	var (
		mcpToken  = strings.TrimSpace(claims.MCPToken)
		repos     []protocol.RepoCredential
		reposJSON string
	)
	if s.orbitClient != nil {
		creds, credErr := s.orbitClient.MintCredentials(sessCtx, protocol.MintCredentialsRequest{
			WorkspaceID: mid.WorkspaceID(),
			Subject:     mid.UserID(),
		})
		if credErr == nil {
			if minted := strings.TrimSpace(creds.OrbitMCPToken); minted != "" {
				mcpToken = minted
			}
			repos = creds.Repositories
			if len(repos) > 0 {
				if raw, mErr := json.Marshal(repos); mErr == nil {
					reposJSON = string(raw)
				}
			}
		}
	}

	podAuthToken := s.derivePodAuthToken(mid)
	if _, err := s.orchestrator.EnsurePod(sessCtx, k8s.PodRequest{
		MachineID:               mid,
		WorkspaceSlug:           claims.WorkspaceSlug,
		UserEmail:               claims.UserLogin,
		Tier:                    claims.Tier,
		ProfileEncryptionKeyHex: s.deriveProfileKeyHex(mid),
		AuthToken:               podAuthToken,
		OrbitURL:                effectiveOrbitURL,
		OrbitMCPToken:           mcpToken,
		RepositoriesJSON:        reposJSON,
	}); err != nil {
		s.logger.ErrorContext(sessCtx, "failed to ensure machine pod",
			slog.String("pod", mid.PodName()),
			slog.String("error", err.Error()),
		)
		reason := "unable to provision machine pod"
		if errors.Is(err, k8s.ErrClusterCapacityReached) {
			reason = "cluster capacity reached"
		}
		_ = clientConn.Close(websocket.StatusTryAgainLater, reason)
		return
	}

	ep, err := s.orchestrator.WaitPodReady(sessCtx, mid, func(phase domain.BootPhase, message string, progressPct int) {
		metaFrame, encErr := s.frameCodec.EncodeMetadata(protocol.MetadataEvent{
			Type:        protocol.MetaEventBootProgress,
			Phase:       phase,
			Message:     message,
			ProgressPct: progressPct,
		})
		if encErr == nil {
			_ = clientConn.Write(sessCtx, websocket.MessageBinary, metaFrame)
		}
	})
	if err != nil {
		s.logger.ErrorContext(sessCtx, "machine pod failed to become ready",
			slog.String("pod", mid.PodName()),
			slog.String("error", err.Error()),
		)
		_ = clientConn.Close(websocket.StatusInternalError, "pod failed to become ready")
		return
	}

	s.setPodEndpoint(mid, ep)
	s.pushPodContext(sessCtx, ep, mid, claims, effectiveOrbitURL, mcpToken, repos, podAuthToken)

	podWSURL := appendTabQuery(ep.WebSocketURL, r.URL.Query().Get("tab"))
	podConn, err := dialPodWebSocket(sessCtx, podWSURL, podAuthToken)
	if err != nil {
		s.logger.ErrorContext(sessCtx, "unable to dial pod websocket",
			slog.String("pod", mid.PodName()),
			slog.String("error", err.Error()),
		)
		_ = clientConn.Close(websocket.StatusBadGateway, "unable to dial pod websocket")
		return
	}
	podConn.SetReadLimit(64 << 20)
	defer func() { _ = podConn.CloseNow() }()

	if spliceErr := spliceWebSockets(sessCtx, clientConn, podConn); isShutdownClose(spliceErr) {
		_ = s.shutdownPod(mid)
	}
}

func appendTabQuery(wsURL, tab string) string {
	tab = strings.TrimSpace(tab)
	if tab == "" {
		return wsURL
	}
	sep := "?"
	if strings.Contains(wsURL, "?") {
		sep = "&"
	}
	return wsURL + sep + "tab=" + url.QueryEscape(tab)
}

func isHTTPURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

func (s *Server) allowedOriginPatterns(claims ticket.Claims) []string {
	seen := make(map[string]struct{})
	var patterns []string
	addPattern := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			patterns = append(patterns, p)
		}
	}

	addURLOrigin := func(raw string) bool {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return false
		}
		addPattern(strings.ToLower(u.Scheme) + "://" + u.Host)
		h := strings.ToLower(u.Hostname())
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}

	isLocal := strings.TrimSpace(s.orbitURL) == ""
	if addURLOrigin(s.orbitURL) {
		isLocal = true
	}
	if addURLOrigin(claims.OrbitURL) {
		isLocal = true
	}

	if isLocal {
		for _, p := range []string{
			"http://localhost",
			"http://localhost:*",
			"https://localhost",
			"https://localhost:*",
			"http://127.0.0.1",
			"http://127.0.0.1:*",
			"https://127.0.0.1",
			"https://127.0.0.1:*",
		} {
			addPattern(p)
		}
	}

	return patterns
}

func (s *Server) resolveEffectiveOrbitURL(claims ticket.Claims) string {
	if isHTTPURL(claims.OrbitURL) {
		return strings.TrimRight(strings.TrimSpace(claims.OrbitURL), "/")
	}
	return s.orbitURL
}

func (s *Server) pushPodContext(ctx context.Context, ep k8s.PodEndpoint, mid domain.MachineID, claims ticket.Claims, orbitURL, mcpToken string, repos []protocol.RepoCredential, podAuthToken string) {
	targetURL := podEndpointURL(ep, "/api/v1/context")
	if targetURL == "" || (mcpToken == "" && len(repos) == 0 && orbitURL == "") {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"orbit_url":       orbitURL,
		"orbit_mcp_token": mcpToken,
		"workspace_id":    mid.WorkspaceID(),
		"workspace_slug":  claims.WorkspaceSlug,
		"user_id":         mid.UserID(),
		"user_email":      claims.UserLogin,
		"repositories":    repos,
	})
	pushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pushCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if podAuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+podAuthToken)
	}
	if resp, doErr := http.DefaultClient.Do(req); doErr == nil {
		_ = resp.Body.Close()
	}
}

func (s *Server) snapshotPodBestEffort(mid domain.MachineID) {
	s.mu.Lock()
	ep, ok := s.endpoints[mid.PodName()]
	s.mu.Unlock()
	if !ok {
		return
	}
	targetURL := podEndpointURL(ep, "/api/v1/snapshot")
	if targetURL == "" {
		return
	}
	snapCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(snapCtx, http.MethodPost, targetURL, nil)
	if err != nil {
		return
	}
	if podAuthToken := s.derivePodAuthToken(mid); podAuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+podAuthToken)
	}
	if resp, doErr := http.DefaultClient.Do(req); doErr == nil {
		_ = resp.Body.Close()
	}
}

func podEndpointURL(ep k8s.PodEndpoint, path string) string {
	u, err := url.Parse(strings.TrimSpace(ep.WebSocketURL))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := "http"
	if u.Scheme == "wss" || u.Scheme == "https" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s%s", scheme, u.Host, path)
}

func (s *Server) deriveProfileKeyHex(mid domain.MachineID) string {
	mac := hmac.New(sha256.New, []byte(s.clusterToken))
	_, _ = mac.Write([]byte("orbit-profile-key:v1:" + mid.PodName()))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) derivePodAuthToken(mid domain.MachineID) string {
	mac := hmac.New(sha256.New, ticket.DeriveSigningSecret(s.clusterToken))
	_, _ = mac.Write([]byte("orbit-machined-pod-auth:v1:" + mid.PodName()))
	return hex.EncodeToString(mac.Sum(nil))
}

func dialPodWebSocket(ctx context.Context, wsURL, podAuthToken string) (*websocket.Conn, error) {
	var opts *websocket.DialOptions
	if podAuthToken != "" {
		opts = &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + podAuthToken},
			},
		}
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		conn, _, err := websocket.Dial(ctx, wsURL, opts) //nolint:bodyclose // coder/websocket manages response body lifecycle
		if err == nil {
			return conn, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, lastErr
}

func (s *Server) shutdownPod(mid domain.MachineID) error {
	s.snapshotPodBestEffort(mid)
	s.cancelActiveSession(mid)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.orchestrator.DeletePod(ctx, mid)
}

func (s *Server) handleTerminalShutdown(w http.ResponseWriter, r *http.Request) {
	rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if rawTicket == "" {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(auth, "Bearer ") {
			rawTicket = strings.TrimSpace(auth[len("Bearer "):])
		}
	}
	claims, err := s.ticketCodec.Verify(rawTicket, s.now())
	if err != nil {
		http.Error(w, "invalid or expired session ticket", http.StatusUnauthorized)
		return
	}
	mid, _ := claims.MachineID()

	if err := s.shutdownPod(mid); err != nil {
		s.logger.ErrorContext(r.Context(), "failed to terminate machine pod",
			slog.String("pod", mid.PodName()),
			slog.String("error", err.Error()),
		)
		http.Error(w, "failed to terminate machine session", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":   "terminated",
		"pod":      mid.PodName(),
		"pod_name": mid.PodName(),
	})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	isAdmin, claims, ok := s.authenticateDeleteBearer(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	mid, err := domain.NewMachineID(r.PathValue("ws_id"), r.PathValue("sub"))
	if err != nil {
		http.Error(w, "invalid machine identifier", http.StatusBadRequest)
		return
	}

	if !isAdmin && (claims.WorkspaceID != mid.WorkspaceID() || claims.Subject != mid.UserID()) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	if err := s.shutdownPod(mid); err != nil {
		s.logger.ErrorContext(r.Context(), "failed to delete machine session",
			slog.String("pod", mid.PodName()),
			slog.String("error", err.Error()),
		)
		http.Error(w, "failed to terminate machine session", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":   "terminated",
		"pod":      mid.PodName(),
		"pod_name": mid.PodName(),
	})
}

func (s *Server) authenticateDeleteBearer(r *http.Request) (isAdmin bool, claims ticket.Claims, ok bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false, ticket.Claims{}, false
	}
	got := strings.TrimSpace(auth[len(prefix):])
	if got == "" {
		return false, ticket.Claims{}, false
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.clusterToken)) == 1 {
		return true, ticket.Claims{}, true
	}
	signingSecret := ticket.DeriveSigningSecret(s.clusterToken)
	derivedRawURL := base64.RawURLEncoding.EncodeToString(signingSecret)
	if subtle.ConstantTimeCompare([]byte(got), []byte(derivedRawURL)) == 1 {
		return true, ticket.Claims{}, true
	}
	derivedURL := base64.URLEncoding.EncodeToString(signingSecret)
	if subtle.ConstantTimeCompare([]byte(got), []byte(derivedURL)) == 1 {
		return true, ticket.Claims{}, true
	}
	verified, err := s.ticketCodec.Verify(got, s.now())
	if err == nil {
		return false, verified, true
	}
	return false, ticket.Claims{}, false
}

func (s *Server) setPodEndpoint(mid domain.MachineID, ep k8s.PodEndpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endpoints[mid.PodName()] = ep
}

func (s *Server) tryRegisterActiveSession(mid domain.MachineID, cancel context.CancelFunc) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := mid.PodName()
	if len(s.sessions[key]) >= s.maxConnsPerUser {
		return 0, false
	}
	s.nextSessionID++
	connID := s.nextSessionID
	if s.sessions[key] == nil {
		s.sessions[key] = make(map[uint64]context.CancelFunc)
	}
	s.sessions[key][connID] = cancel
	return connID, true
}

func (s *Server) unregisterActiveSession(mid domain.MachineID, connID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := mid.PodName()
	conns, ok := s.sessions[key]
	if !ok {
		return
	}
	delete(conns, connID)
	if len(conns) == 0 {
		delete(s.sessions, key)
	}
}

func (s *Server) cancelActiveSession(mid domain.MachineID) {
	s.mu.Lock()
	key := mid.PodName()
	conns, ok := s.sessions[key]
	delete(s.sessions, key)
	delete(s.endpoints, key)
	s.mu.Unlock()
	if !ok {
		return
	}
	for _, cancel := range conns {
		cancel()
	}
}

func spliceWebSockets(ctx context.Context, a, b *websocket.Conn) error {
	var (
		errMu      sync.Mutex
		shutdownBy error
	)
	g, gCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := pumpWebSocket(gCtx, a, b)
		if isShutdownClose(err) {
			errMu.Lock()
			shutdownBy = err
			errMu.Unlock()
		}
		return err
	})
	g.Go(func() error {
		return pumpWebSocket(gCtx, b, a)
	})
	waitErr := g.Wait()
	errMu.Lock()
	defer errMu.Unlock()
	if shutdownBy != nil {
		return shutdownBy
	}
	return waitErr
}

func isShutdownClose(err error) bool {
	if err == nil {
		return false
	}
	return websocket.CloseStatus(err) == 4001 || strings.Contains(err.Error(), "shutdown-machine")
}

func pumpWebSocket(ctx context.Context, src, dst *websocket.Conn) error {
	for {
		msgType, data, err := src.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == 4000 || strings.Contains(err.Error(), "close-tab") {
				_ = dst.Close(4000, "close-tab")
			} else if isShutdownClose(err) {
				_ = dst.Close(4001, "shutdown-machine")
			}
			return err
		}
		if err := dst.Write(ctx, msgType, data); err != nil {
			return err
		}
	}
}
