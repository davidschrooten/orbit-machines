package tui_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/coder/websocket"
	"github.com/davidschrooten/orbit-machines/internal/protocol"
	"github.com/davidschrooten/orbit-machines/internal/pty"
	"github.com/davidschrooten/orbit-machines/internal/tui"
)

func TestCompositor_LeaderChordsSplitZoomFocusTabsAndModals(t *testing.T) {
	t.Parallel()

	spawner := func(id, title string, cols, rows int) *pty.Pane {
		p := pty.NewVirtualPane(id, title, cols, rows)
		p.FeedOutput([]byte("Welcome to " + title + " (" + id + ")\r\n"))
		return p
	}

	comp := tui.NewCompositor(tui.CompositorConfig{
		WorkspaceSlug: "acme",
		ResourceTier:  "standard",
		Repositories: []tui.RepoTabConfig{
			{Name: "orbit", HasFlake: true},
			{Name: "legacy-service", HasFlake: false},
		},
		SpawnPane: spawner,
	})
	defer func() { _ = comp.Close() }()

	_ = comp.Init()

	// 1. Resize terminal to 120x36 via WindowSizeMsg.
	m, _ := comp.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	comp = m.(*tui.Compositor)

	view := comp.View()
	if !strings.Contains(view, "1:orbit") || !strings.Contains(view, "2:legacy-service") {
		t.Fatalf("expected top bar with repo tabs in view, got:\n%s", view)
	}
	if !strings.Contains(view, "✦ Configure") {
		t.Fatalf("expected ✦ Configure button in top bar")
	}

	// 2. Typing normal keys when not in leader mode writes directly to focused pane.
	comp.HandleRawInput([]byte("ls -la\n"))
	focused := comp.FocusedPane()
	if focused == nil {
		t.Fatalf("expected initial focused pane")
	}
	if got := string(focused.RecordedInput()); got != "ls -la\n" {
		t.Fatalf("focused pane RecordedInput = %q, want %q", got, "ls -la\n")
	}

	// 3. Leader chord: Ctrl+Space (0x00) enters LeaderPending, 'v' splits vertically and spawns a 2nd pane.
	comp.HandleRawInput([]byte{0x00})
	if !comp.IsLeaderPending() {
		t.Fatalf("expected LeaderPending=true after 0x00")
	}
	if !strings.Contains(comp.View(), "LEADER") {
		t.Fatalf("expected LEADER indicator in HUD")
	}

	comp.HandleRawInput([]byte("v"))
	if comp.IsLeaderPending() {
		t.Fatalf("expected LeaderPending=false after chord 'v'")
	}
	if len(comp.ActivePanes()) != 2 {
		t.Fatalf("expected 2 panes after vertical split, got %d", len(comp.ActivePanes()))
	}
	if comp.SplitLayout() != tui.LayoutVertical {
		t.Fatalf("expected LayoutVertical, got %v", comp.SplitLayout())
	}
	// Render vertical multi-pane layout.
	if !strings.Contains(comp.View(), "pane-1") || !strings.Contains(comp.View(), "pane-2") {
		t.Fatalf("expected vertical split View() to render both panes")
	}

	// 4. Leader chord 'h' / 'l' moves focus between panes; 's' switches to horizontal split.
	secondPaneID := comp.FocusedPane().ID()
	comp.HandleRawInput([]byte{0x00, 'h'})
	if comp.FocusedPane().ID() == secondPaneID {
		t.Fatalf("expected focus to move to first pane on Ctrl+Space h")
	}
	comp.HandleRawInput([]byte{0x00, 'l'})
	if comp.FocusedPane().ID() != secondPaneID {
		t.Fatalf("expected focus to move back to second pane on Ctrl+Space l")
	}
	comp.HandleRawInput([]byte{0x00, 'j'})
	comp.HandleRawInput([]byte{0x00, 'k'})

	comp.HandleRawInput([]byte{0x00, 's'})
	if comp.SplitLayout() != tui.LayoutHorizontal {
		t.Fatalf("expected LayoutHorizontal after Ctrl+Space s")
	}
	// Render horizontal multi-pane layout.
	if !strings.Contains(comp.View(), "pane-3") {
		t.Fatalf("expected horizontal split View() to render pane-3")
	}

	// 5. Mouse split border drag clamps ratio to [0.2, 0.8] and resizes panes.
	comp.DragSplitBorder(0.15)
	if comp.SplitRatio() <= 0.5 {
		t.Fatalf("expected SplitRatio > 0.5 after positive drag, got %f", comp.SplitRatio())
	}
	comp.DragSplitBorder(10.0)
	if comp.SplitRatio() != 0.8 {
		t.Fatalf("expected SplitRatio clamped at 0.8, got %f", comp.SplitRatio())
	}
	comp.DragSplitBorder(-10.0)
	if comp.SplitRatio() != 0.2 {
		t.Fatalf("expected SplitRatio clamped at 0.2, got %f", comp.SplitRatio())
	}

	// 6. Leader chord 'z' toggles zoom on focused pane.
	comp.HandleRawInput([]byte{0x00, 'z'})
	if !comp.IsZoomed() {
		t.Fatalf("expected IsZoomed()=true after Ctrl+Space z")
	}
	if !strings.Contains(comp.View(), "ZOOM") {
		t.Fatalf("expected ZOOM indicator in view when zoomed")
	}
	comp.HandleRawInput([]byte{0x00, 'z'})
	if comp.IsZoomed() {
		t.Fatalf("expected IsZoomed()=false after second Ctrl+Space z")
	}

	// 7. Leader chords for modals: 'c' (Tool Launcher), 'r' (Repo Switcher), 'i' (Issue Picker), 'a' (AI Configurator).
	for _, tc := range []struct {
		key   byte
		modal tui.ModalKind
		label string
	}{
		{'c', tui.ModalToolLauncher, "Tool Launcher"},
		{'r', tui.ModalRepoSwitcher, "Repository Switcher"},
		{'i', tui.ModalIssuePicker, "Orbit Issue Picker"},
		{'a', tui.ModalAIConfigurator, "Configure through an AI"},
	} {
		comp.HandleRawInput([]byte{0x00, tc.key})
		if comp.ActiveModal() != tc.modal {
			t.Fatalf("key %q: ActiveModal = %v, want %v", tc.key, comp.ActiveModal(), tc.modal)
		}
		if !strings.Contains(comp.View(), tc.label) {
			t.Fatalf("key %q: expected view to contain modal label %q", tc.key, tc.label)
		}
		// Escape closes the active modal.
		comp.HandleRawInput([]byte{0x1b})
		if comp.ActiveModal() != tui.ModalNone {
			t.Fatalf("expected Escape (0x1b) to dismiss modal %v", tc.modal)
		}
	}

	// 8. Leader chord 'x' closes focused pane.
	comp.HandleRawInput([]byte{0x00, 'x'})
	if len(comp.ActivePanes()) != 2 { // 's' added a 3rd pane earlier, so closing 1 leaves 2
		t.Fatalf("expected 2 panes remaining after Ctrl+Space x, got %d", len(comp.ActivePanes()))
	}

	// 9. Leader chord '2' switches to repo tab 2 ("legacy-service", which has HasFlake=false -> opens ModalFlakeWizard!).
	comp.HandleRawInput([]byte{0x00, '2'})
	if comp.ActiveTabIndex() != 1 {
		t.Fatalf("expected ActiveTabIndex=1 after Ctrl+Space 2, got %d", comp.ActiveTabIndex())
	}
	if comp.ActiveModal() != tui.ModalFlakeWizard {
		t.Fatalf("expected ModalFlakeWizard when switching to repo without flake.nix, got %v", comp.ActiveModal())
	}
	if !strings.Contains(comp.View(), "Flake Init Wizard") {
		t.Fatalf("expected Flake Init Wizard overlay in View()")
	}

	// 10. OpenModal(ModalWIPRestore), custom SetModalRenderer, clamping Resize, and tea.KeyMsg.
	comp.OpenModal(tui.ModalWIPRestore)
	if !strings.Contains(comp.View(), "Restore Uncommitted WIP Bundle") {
		t.Fatalf("expected WIP Restore modal in View()")
	}
	comp.SetModalRenderer(tui.ModalWIPRestore, func(_, _ int) string {
		return "CUSTOM_WIP_MODAL"
	})
	if !strings.Contains(comp.View(), "CUSTOM_WIP_MODAL") {
		t.Fatalf("expected custom modal renderer in View()")
	}
	comp.Resize(5, 2)
	w, h := comp.Size()
	if w != 20 || h != 6 {
		t.Fatalf("expected Resize(5, 2) to clamp to (20, 6), got (%d, %d)", w, h)
	}
	_, _ = comp.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})

	// Default CompositorConfig fallbacks.
	defComp := tui.NewCompositor(tui.CompositorConfig{})
	_ = defComp.Close()
}

func TestWSServer_60fpsDiffCoalescingSnapshotPingAndMetadata(t *testing.T) {
	t.Parallel()

	comp := tui.NewCompositor(tui.CompositorConfig{
		WorkspaceSlug: "acme",
		ResourceTier:  "performance",
		Repositories: []tui.RepoTabConfig{
			{Name: "orbit", HasFlake: true},
		},
	})
	defer func() { _ = comp.Close() }()

	var activityCount int
	if _, err := tui.NewWSServer(tui.WSServerConfig{}); err == nil {
		t.Fatalf("expected error for nil Compositor in NewWSServer")
	}
	_, _ = tui.NewWSServer(tui.WSServerConfig{Compositor: comp}) // default TickInterval
	wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
		Compositor:   comp,
		WorkspaceDir: t.TempDir(),
		TickInterval: 16 * time.Millisecond,
		OnActivity: func() {
			activityCount++
		},
	})
	if err != nil {
		t.Fatalf("NewWSServer: %v", err)
	}

	httpSrv := httptest.NewServer(wsSrv.Handler())
	defer httpSrv.Close()

	// Non-WebSocket request to /ws fails upgrade cleanly.
	badWSResp, err := http.Get(httpSrv.URL + "/ws")
	if err == nil {
		_ = badWSResp.Body.Close()
	}

	// 1. Verify /healthz endpoint.
	resp, err := http.Get(httpSrv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}

	// 2. Connect to /ws and verify immediate 0x10 FrameServerSnapshot on connect.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, nil) //nolint:bodyclose // coder/websocket manages response body lifecycle
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "bye") }()

	codec, _ := protocol.NewFrameCodec()

	readDecoded := func() protocol.DecodedFrame {
		t.Helper()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("conn.Read: %v", err)
		}
		f, err := codec.Decode(raw)
		if err != nil {
			t.Fatalf("codec.Decode: %v", err)
		}
		return f
	}

	firstFrame := readDecoded()
	if firstFrame.Type != protocol.FrameSnapshot {
		t.Fatalf("first frame type = 0x%02x, want FrameSnapshot (0x10)", firstFrame.Type)
	}
	if !strings.Contains(string(firstFrame.Data), "1:orbit") {
		t.Fatalf("snapshot did not contain rendered TUI view")
	}

	// Send unknown/corrupt frame first (ignored by server without dropping connection), then valid Ping.
	_ = conn.Write(ctx, websocket.MessageBinary, []byte{0xff, 0x00})
	// 3. Send FramePing (0x03) -> receive FramePong (0x12).
	pingBytes, _ := codec.EncodePing(1762268400123)
	if err := conn.Write(ctx, websocket.MessageBinary, pingBytes); err != nil {
		t.Fatalf("Write Ping: %v", err)
	}
	var gotPong bool
	for range 5 {
		f := readDecoded()
		if f.Type == protocol.FramePong && f.TimestampMS == 1762268400123 {
			gotPong = true
			break
		}
	}
	if !gotPong {
		t.Fatalf("did not receive matching FramePong")
	}

	// 4. Send FrameResize (0x02) -> triggers Snapshot/Diff and records activity.
	resizeBytes, _ := codec.EncodeResize(140, 42)
	if err := conn.Write(ctx, websocket.MessageBinary, resizeBytes); err != nil {
		t.Fatalf("Write Resize: %v", err)
	}
	var gotResizeFrame bool
	for range 5 {
		f := readDecoded()
		if f.Type == protocol.FrameSnapshot || f.Type == protocol.FrameDiff {
			gotResizeFrame = true
			break
		}
	}
	if !gotResizeFrame {
		t.Fatalf("expected Snapshot or Diff after Resize")
	}

	// 5. Send FrameInput (0x01) -> triggers dirty diff and records activity.
	inputBytes, _ := codec.EncodeInput([]byte{0x00}) // Ctrl+Space leader
	if err := conn.Write(ctx, websocket.MessageBinary, inputBytes); err != nil {
		t.Fatalf("Write Input: %v", err)
	}
	var gotLeaderDiff bool
	for range 5 {
		f := readDecoded()
		if (f.Type == protocol.FrameDiff || f.Type == protocol.FrameSnapshot) && strings.Contains(string(f.Data), "LEADER") {
			gotLeaderDiff = true
			break
		}
	}
	if !gotLeaderDiff {
		t.Fatalf("expected 60fps diff containing LEADER HUD")
	}
	if activityCount == 0 {
		t.Fatalf("expected OnActivity callback to be invoked on client input/resize")
	}

	// 6. BroadcastMetadata sends 0x13 FrameMetadata to connected client.
	if err := wsSrv.BroadcastMetadata(protocol.MetadataEvent{
		Type:        protocol.MetaEventIdleWarning,
		IdleSeconds: 1500,
		Message:     "Idle warning",
	}); err != nil {
		t.Fatalf("BroadcastMetadata: %v", err)
	}
	var gotMeta bool
	for range 5 {
		f := readDecoded()
		if f.Type == protocol.FrameMetadata && f.Metadata != nil && f.Metadata.Type == protocol.MetaEventIdleWarning {
			gotMeta = true
			break
		}
	}
	if !gotMeta {
		t.Fatalf("expected FrameMetadata event from BroadcastMetadata")
	}

	// 7. Send FrameFileUpload (0x04) on compositor WS connection.
	upBytes, _ := protocol.EncodeUploadFrame("comp-file.txt", []byte("comp-data"))
	_ = conn.Write(ctx, websocket.MessageBinary, upBytes)
	for range 5 {
		f := readDecoded()
		if f.Type == protocol.FrameDiff && strings.Contains(string(f.Data), "comp-file.txt") {
			break
		}
	}
}

func TestWSServer_MultiTabShellSpawnerContextAndSnapshot(t *testing.T) {
	t.Parallel()

	var (
		mu           sync.Mutex
		spawnedPanes = make(map[string]*pty.Pane)
		lastCtxReq   tui.ContextUpdateRequest
		snapCount    int
		failSpawn    bool
	)

	wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
		WorkspaceDir: t.TempDir(),
		ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
			mu.Lock()
			defer mu.Unlock()
			if failSpawn {
				return nil, errors.New("pty spawn failed")
			}
			p := pty.NewVirtualPane(tabID, "Starship Shell "+tabID, cols, rows)
			p.FeedOutput([]byte("🪐 " + tabID + " $ "))
			spawnedPanes[tabID] = p
			return p, nil
		},
		OnActivity: func() {},
		OnContextUpdate: func(req tui.ContextUpdateRequest) error {
			mu.Lock()
			defer mu.Unlock()
			if req.OrbitURL == "bad" {
				return errors.New("context update failed")
			}
			lastCtxReq = req
			return nil
		},
		OnSnapshot: func(_ context.Context) ([]string, error) {
			mu.Lock()
			defer mu.Unlock()
			snapCount++
			if snapCount > 1 {
				return nil, errors.New("snapshot failed")
			}
			return []string{"orbit"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWSServer: %v", err)
	}
	defer func() { _ = wsSrv.Close() }()

	httpSrv := httptest.NewServer(wsSrv.Handler())
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	codec, _ := protocol.NewFrameCodec()

	// 1. Connect to default tab (/ws) -> spawns tab-1 and sends initial scrollback snapshot.
	wsBase := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	conn1, _, err := websocket.Dial(ctx, wsBase, nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial tab-1: %v", err)
	}
	defer func() { _ = conn1.CloseNow() }()

	_, rawSnap1, err := conn1.Read(ctx)
	if err != nil {
		t.Fatalf("Read tab-1 snap: %v", err)
	}
	f1, _ := codec.Decode(rawSnap1)
	if f1.Type != protocol.FrameSnapshot || !strings.Contains(string(f1.Data), "🪐 tab-1 $ ") {
		t.Fatalf("unexpected tab-1 snapshot: %+v (%q)", f1, string(f1.Data))
	}

	// 2. Connect to second tab (/ws?tab=tab-2) -> spawns independent tab-2 session.
	conn2, _, err := websocket.Dial(ctx, wsBase+"?tab=tab-2", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial tab-2: %v", err)
	}
	defer func() { _ = conn2.CloseNow() }()

	_, rawSnap2, err := conn2.Read(ctx)
	if err != nil {
		t.Fatalf("Read tab-2 snap: %v", err)
	}
	f2, _ := codec.Decode(rawSnap2)
	if f2.Type != protocol.FrameSnapshot || !strings.Contains(string(f2.Data), "🪐 tab-2 $ ") {
		t.Fatalf("unexpected tab-2 snapshot: %+v (%q)", f2, string(f2.Data))
	}

	// 3. Input, Resize, Ping, and raw output streaming on tab-1.
	inBytes, _ := codec.EncodeInput([]byte("orbit-helper status\n"))
	_ = conn1.Write(ctx, websocket.MessageBinary, inBytes)
	rszBytes, _ := codec.EncodeResize(132, 40)
	_ = conn1.Write(ctx, websocket.MessageBinary, rszBytes)
	pingBytes, _ := codec.EncodePing(42)
	_ = conn1.Write(ctx, websocket.MessageBinary, pingBytes)

	var gotPong bool
	for range 6 {
		_, rawFrame, readErr := conn1.Read(ctx)
		if readErr != nil {
			t.Fatalf("Read frame waiting for Pong: %v", readErr)
		}
		frame, _ := codec.Decode(rawFrame)
		if frame.Type == protocol.FramePong && frame.TimestampMS == 42 {
			gotPong = true
			break
		}
	}
	if !gotPong {
		t.Fatalf("did not receive Pong frame (42)")
	}

	// Feed new output to tab-1 pane -> verify 0x11 FrameDiff arrives immediately on conn1.
	mu.Lock()
	p1 := spawnedPanes["tab-1"]
	mu.Unlock()
	p1.FeedOutput([]byte("workspace: orbit\r\n"))

	_, rawDiff, err := conn1.Read(ctx)
	if err != nil {
		t.Fatalf("Read Diff: %v", err)
	}
	diffFrame, _ := codec.Decode(rawDiff)
	if diffFrame.Type != protocol.FrameDiff || string(diffFrame.Data) != "workspace: orbit\r\n" {
		t.Fatalf("unexpected Diff frame: %+v (%q)", diffFrame, string(diffFrame.Data))
	}

	// 4. Reconnect to tab-1 -> receives combined scrollback in initial snapshot, then close with 4000 ("close-tab").
	conn1Reconnect, _, err := websocket.Dial(ctx, wsBase+"?tab=tab-1", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial tab-1 reconnect: %v", err)
	}
	_, rawReconSnap, err := conn1Reconnect.Read(ctx)
	if err != nil {
		t.Fatalf("Read reconnect snap: %v", err)
	}
	reconSnap, _ := codec.Decode(rawReconSnap)
	if !strings.Contains(string(reconSnap.Data), "workspace: orbit") {
		t.Fatalf("expected reconnect scrollback to include 'workspace: orbit', got %q", string(reconSnap.Data))
	}
	_ = conn1Reconnect.Close(4000, "close-tab")

	// 5. Close tab-2 via DELETE /api/v1/tabs/tab-2 and via CloseTab("").
	wsSrv.CloseTab("")
	delReq, _ := http.NewRequestWithContext(ctx, http.MethodDelete, httpSrv.URL+"/api/v1/tabs/tab-2", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE tab-2: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE tab-2 status = %d, want 200", delResp.StatusCode)
	}

	// 6. POST /api/v1/context and POST /api/v1/snapshot endpoints.
	ctxPayload, _ := json.Marshal(tui.ContextUpdateRequest{
		OrbitURL:      "https://orbit.acme.dev",
		OrbitMCPToken: "omcp_tok_999",
		WorkspaceSlug: "acme",
	})
	ctxResp, err := http.Post(httpSrv.URL+"/api/v1/context", "application/json", bytes.NewReader(ctxPayload))
	if err != nil {
		t.Fatalf("POST /api/v1/context: %v", err)
	}
	_ = ctxResp.Body.Close()
	if ctxResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/context status = %d", ctxResp.StatusCode)
	}
	mu.Lock()
	gotOrbitURL := lastCtxReq.OrbitURL
	mu.Unlock()
	if gotOrbitURL != "https://orbit.acme.dev" {
		t.Fatalf("lastCtxReq.OrbitURL = %q, want https://orbit.acme.dev", gotOrbitURL)
	}

	// Bad JSON and error branch on /api/v1/context
	badJSONResp, _ := http.Post(httpSrv.URL+"/api/v1/context", "application/json", strings.NewReader("{bad"))
	_ = badJSONResp.Body.Close()
	if badJSONResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad JSON, got %d", badJSONResp.StatusCode)
	}
	errCtxPayload, _ := json.Marshal(tui.ContextUpdateRequest{OrbitURL: "bad"})
	errCtxResp, _ := http.Post(httpSrv.URL+"/api/v1/context", "application/json", bytes.NewReader(errCtxPayload))
	_ = errCtxResp.Body.Close()
	if errCtxResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on context update error, got %d", errCtxResp.StatusCode)
	}

	// POST /api/v1/snapshot success and error branch
	snapResp, err := http.Post(httpSrv.URL+"/api/v1/snapshot", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/v1/snapshot: %v", err)
	}
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/snapshot status = %d", snapResp.StatusCode)
	}
	snapErrResp, _ := http.Post(httpSrv.URL+"/api/v1/snapshot", "application/json", nil)
	_ = snapErrResp.Body.Close()
	if snapErrResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on second snapshot, got %d", snapErrResp.StatusCode)
	}

	// Spawner error closes connection cleanly
	mu.Lock()
	failSpawn = true
	mu.Unlock()
	connFail, _, err := websocket.Dial(ctx, wsBase+"?tab=tab-fail", nil) //nolint:bodyclose
	if err == nil {
		_, _, _ = connFail.Read(ctx)
		_ = connFail.CloseNow()
	}
}

func TestWSServer_FileUploadAndKeepalive(t *testing.T) {
	t.Parallel()

	uploadDir := filepath.Join(t.TempDir(), "workspace")
	wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
		WorkspaceDir: t.TempDir(),
		ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
			p := pty.NewVirtualPane(tabID, "Shell "+tabID, cols, rows)
			p.FeedOutput([]byte("$ "))
			return p, nil
		},
		KeepaliveInterval: 20 * time.Millisecond,
		OnActivity:        func() {},
	}, tui.WithWorkspaceDir(uploadDir))
	if err != nil {
		t.Fatalf("NewWSServer: %v", err)
	}
	defer func() { _ = wsSrv.Close() }()

	httpSrv := httptest.NewServer(wsSrv.Handler())
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	codec, _ := protocol.NewFrameCodec()
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws?tab=upload-tab"
	conn, _, err := websocket.Dial(ctx, wsURL, nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	// Drain initial snapshot
	_, _, _ = conn.Read(ctx)

	// 1. Send 0x04 FrameFileUpload with path traversal prefix -> sanitized to base filename and saved in uploadDir
	fileBytes := []byte("hello uploaded world\n")
	upFrame, err := protocol.EncodeUploadFrame("../../secret/notes.txt", fileBytes)
	if err != nil {
		t.Fatalf("EncodeUploadFrame: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, upFrame); err != nil {
		t.Fatalf("conn.Write upload frame: %v", err)
	}

	var gotUploadDiff, gotKeepalivePong bool
	for range 10 {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("conn.Read: %v", err)
		}
		f, err := codec.Decode(raw)
		if err != nil {
			t.Fatalf("codec.Decode: %v", err)
		}
		if f.Type == protocol.FrameDiff && strings.Contains(string(f.Data), "✓ Uploaded notes.txt") {
			gotUploadDiff = true
		}
		if f.Type == protocol.FramePong {
			gotKeepalivePong = true
		}
		if gotUploadDiff && gotKeepalivePong {
			break
		}
	}
	if !gotUploadDiff {
		t.Fatalf("did not receive upload confirmation FrameDiff")
	}
	if !gotKeepalivePong {
		t.Fatalf("did not receive periodic keepalive FramePong")
	}

	savedBytes, err := os.ReadFile(filepath.Join(uploadDir, "notes.txt"))
	if err != nil || !bytes.Equal(savedBytes, fileBytes) {
		t.Fatalf("ReadFile(notes.txt) = (%q, %v), want %q", savedBytes, err, fileBytes)
	}

	// 2. POST /api/v1/upload with JSON UploadPayload
	jsonUpload, _ := json.Marshal(protocol.UploadPayload{
		Name: "dir/config.yaml",
		Data: "a2V5OiB2YWx1ZQo=", // "key: value\n"
	})
	resp, err := http.Post(httpSrv.URL+"/api/v1/upload", "application/json", bytes.NewReader(jsonUpload))
	if err != nil {
		t.Fatalf("POST /api/v1/upload JSON: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/upload JSON status = %d, want 200", resp.StatusCode)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(uploadDir, "config.yaml"))
	if err != nil || string(cfgBytes) != "key: value\n" {
		t.Fatalf("ReadFile(config.yaml) = (%q, %v)", cfgBytes, err)
	}

	// 3. POST /api/v1/upload with multipart/form-data
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("files", "archive.tar")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte("tar-bytes"))
	_ = mw.Close()

	mpResp, err := http.Post(httpSrv.URL+"/api/v1/upload", mw.FormDataContentType(), &mpBuf)
	if err != nil {
		t.Fatalf("POST /api/v1/upload multipart: %v", err)
	}
	_ = mpResp.Body.Close()
	if mpResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/upload multipart status = %d, want 200", mpResp.StatusCode)
	}
	tarBytes, err := os.ReadFile(filepath.Join(uploadDir, "archive.tar"))
	if err != nil || string(tarBytes) != "tar-bytes" {
		t.Fatalf("ReadFile(archive.tar) = (%q, %v)", tarBytes, err)
	}

	// 4. Invalid upload requests return 400 Bad Request
	badResp, _ := http.Post(httpSrv.URL+"/api/v1/upload", "application/json", strings.NewReader("{bad"))
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON upload, got %d", badResp.StatusCode)
	}
	notMultipartResp, _ := http.Post(httpSrv.URL+"/api/v1/upload", "multipart/form-data; boundary=missing", strings.NewReader("not-multipart"))
	_ = notMultipartResp.Body.Close()
	if notMultipartResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed multipart upload, got %d", notMultipartResp.StatusCode)
	}
	var emptyMP bytes.Buffer
	emptyMW := multipart.NewWriter(&emptyMP)
	_ = emptyMW.Close()
	emptyMPResp, _ := http.Post(httpSrv.URL+"/api/v1/upload", emptyMW.FormDataContentType(), &emptyMP)
	_ = emptyMPResp.Body.Close()
	if emptyMPResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty multipart upload, got %d", emptyMPResp.StatusCode)
	}
	// Corrupt 0x04 frame over WS is ignored without dropping the connection
	_ = conn.Write(ctx, websocket.MessageBinary, []byte{byte(protocol.FrameFileUpload), '{', 'b', 'a', 'd'})

	// Test NewWSServer workspaceDir env fallbacks and saveUploadedFile error when workspaceDir is a regular file
	blockingFile := filepath.Join(t.TempDir(), "file-not-dir")
	_ = os.WriteFile(blockingFile, []byte("x"), 0o644)
	errSrv, _ := tui.NewWSServer(tui.WSServerConfig{
		ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
			return pty.NewVirtualPane(tabID, tabID, cols, rows), nil
		},
		WorkspaceDir: blockingFile,
	})
	errHTTPSrv := httptest.NewServer(errSrv.Handler())
	defer errHTTPSrv.Close()
	failSaveResp, _ := http.Post(errHTTPSrv.URL+"/api/v1/upload", "application/json", bytes.NewReader(jsonUpload))
	_ = failSaveResp.Body.Close()
	if failSaveResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when workspaceDir is a regular file, got %d", failSaveResp.StatusCode)
	}
	var mpFailBuf bytes.Buffer
	mwFail := multipart.NewWriter(&mpFailBuf)
	fwFail, _ := mwFail.CreateFormFile("files", "fail.txt")
	_, _ = fwFail.Write([]byte("x"))
	_ = mwFail.Close()
	mpFailResp, _ := http.Post(errHTTPSrv.URL+"/api/v1/upload", mwFail.FormDataContentType(), &mpFailBuf)
	_ = mpFailResp.Body.Close()
	if mpFailResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on multipart when workspaceDir is a regular file, got %d", mpFailResp.StatusCode)
	}
}

func TestWSServer_CrossDeviceAndReloadPersistentTabSessions(t *testing.T) {
	t.Parallel()

	workspaceDir := filepath.Join(t.TempDir(), "workspace")
	spawner := func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
		p := pty.NewVirtualPane(tabID, "Shell "+tabID, cols, rows)
		p.FeedOutput([]byte("prompt:" + tabID + "$ "))
		return p, nil
	}

	wsSrv1, err := tui.NewWSServer(tui.WSServerConfig{
		WorkspaceDir: workspaceDir,
		ShellSpawner: spawner,
	})
	if err != nil {
		t.Fatalf("NewWSServer(1): %v", err)
	}
	httpSrv1 := httptest.NewServer(wsSrv1.Handler())
	defer httpSrv1.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	codec, _ := protocol.NewFrameCodec()
	wsBase1 := "ws" + strings.TrimPrefix(httpSrv1.URL, "http") + "/ws"

	// 1. Device A connects to tab-1 and tab-2, and produces output in both tabs.
	connA1, _, err := websocket.Dial(ctx, wsBase1+"?tab=tab-1", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial A1: %v", err)
	}
	defer func() { _ = connA1.CloseNow() }()

	// Drain initial snapshot and session_state metadata on connA1.
	_, rawSnapA1, _ := connA1.Read(ctx)
	snapA1, _ := codec.Decode(rawSnapA1)
	if snapA1.Type != protocol.FrameSnapshot {
		t.Fatalf("expected FrameSnapshot on connA1, got 0x%02x", snapA1.Type)
	}
	_, rawMetaA1, _ := connA1.Read(ctx)
	metaA1, _ := codec.Decode(rawMetaA1)
	if metaA1.Type != protocol.FrameMetadata || metaA1.Metadata == nil || len(metaA1.Metadata.ActiveTabs) != 1 || metaA1.Metadata.ActiveTabs[0] != "tab-1" {
		t.Fatalf("unexpected initial metadata on connA1: %+v", metaA1.Metadata)
	}

	// Device A opens tab-2 and tab-10 (verify numeric tab sorting: tab-1, tab-2, tab-10).
	connA2, _, err := websocket.Dial(ctx, wsBase1+"?tab=tab-2", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial A2: %v", err)
	}
	defer func() { _ = connA2.CloseNow() }()
	_, _, _ = connA2.Read(ctx) // snapshot
	_, rawMetaA2, _ := connA2.Read(ctx)
	metaA2, _ := codec.Decode(rawMetaA2)
	if metaA2.Metadata == nil || strings.Join(metaA2.Metadata.ActiveTabs, ",") != "tab-1,tab-2" {
		t.Fatalf("expected active_tabs=[tab-1,tab-2], got %+v", metaA2.Metadata)
	}

	connA10, _, err := websocket.Dial(ctx, wsBase1+"?tab=tab-10", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial A10: %v", err)
	}
	defer func() { _ = connA10.CloseNow() }()
	_, _, _ = connA10.Read(ctx) // snapshot
	_, _, _ = connA10.Read(ctx) // metadata

	// Verify GET /api/v1/tabs returns sorted active_tabs: ["tab-1", "tab-2", "tab-10"].
	tabsResp, err := http.Get(httpSrv1.URL + "/api/v1/tabs")
	if err != nil {
		t.Fatalf("GET /api/v1/tabs: %v", err)
	}
	var tabsPayload struct {
		ActiveTabs []string `json:"active_tabs"`
	}
	_ = json.NewDecoder(tabsResp.Body).Decode(&tabsPayload)
	_ = tabsResp.Body.Close()
	if got := strings.Join(tabsPayload.ActiveTabs, ","); got != "tab-1,tab-2,tab-10" {
		t.Fatalf("GET /api/v1/tabs active_tabs = %q, want tab-1,tab-2,tab-10", got)
	}

	// 2. Device B connects to default /ws?tab=tab-1 -> immediately receives active_tabs=["tab-1","tab-2","tab-10"].
	connB1, _, err := websocket.Dial(ctx, wsBase1+"?tab=tab-1", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial B1: %v", err)
	}
	defer func() { _ = connB1.CloseNow() }()
	_, _, _ = connB1.Read(ctx) // snapshot
	_, rawMetaB1, _ := connB1.Read(ctx)
	metaB1, _ := codec.Decode(rawMetaB1)
	if metaB1.Metadata == nil || strings.Join(metaB1.Metadata.ActiveTabs, ",") != "tab-1,tab-2,tab-10" {
		t.Fatalf("Device B expected active_tabs=[tab-1,tab-2,tab-10], got %+v", metaB1.Metadata)
	}

	// 3. Closing tab-10 broadcasts ClosedTabID="tab-10" and ActiveTabs=["tab-1","tab-2"] to connected clients.
	wsSrv1.CloseTab("tab-10")
	var gotCloseBroadcast bool
	for range 5 {
		_, rawEvt, readErr := connB1.Read(ctx)
		if readErr != nil {
			t.Fatalf("connB1.Read after CloseTab: %v", readErr)
		}
		evtFrame, _ := codec.Decode(rawEvt)
		if evtFrame.Type == protocol.FrameMetadata && evtFrame.Metadata != nil && evtFrame.Metadata.ClosedTabID == "tab-10" {
			if got := strings.Join(evtFrame.Metadata.ActiveTabs, ","); got != "tab-1,tab-2" {
				t.Fatalf("ActiveTabs after closing tab-10 = %q, want tab-1,tab-2", got)
			}
			gotCloseBroadcast = true
			break
		}
	}
	if !gotCloseBroadcast {
		t.Fatalf("expected ClosedTabID=tab-10 broadcast on connB1")
	}

	// 4. Gracefully close wsSrv1 and start a new WSServer (wsSrv2) on the same workspaceDir PVC.
	_ = wsSrv1.Close()

	wsSrv2, err := tui.NewWSServer(tui.WSServerConfig{
		WorkspaceDir: workspaceDir,
		ShellSpawner: spawner,
	})
	if err != nil {
		t.Fatalf("NewWSServer(2): %v", err)
	}
	defer func() { _ = wsSrv2.Close() }()
	if got := strings.Join(wsSrv2.ActiveTabIDs(), ","); got != "tab-1,tab-2" {
		t.Fatalf("wsSrv2.ActiveTabIDs() after restart = %q, want tab-1,tab-2", got)
	}

	httpSrv2 := httptest.NewServer(wsSrv2.Handler())
	defer httpSrv2.Close()
	wsBase2 := "ws" + strings.TrimPrefix(httpSrv2.URL, "http") + "/ws"

	connRestart2, _, err := websocket.Dial(ctx, wsBase2+"?tab=tab-2", nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("Dial tab-2 after restart: %v", err)
	}
	defer func() { _ = connRestart2.CloseNow() }()
	_, rawRestartSnap, _ := connRestart2.Read(ctx)
	restartSnap, _ := codec.Decode(rawRestartSnap)
	if !strings.Contains(string(restartSnap.Data), "prompt:tab-2$") {
		t.Fatalf("expected restored scrollback for tab-2 after restart, got %q", string(restartSnap.Data))
	}
}

func TestWSServer_SecurityHardening(t *testing.T) {
	t.Parallel()

	const podSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	t.Run("C1 AuthToken enforces Bearer auth on API/WS, keeps healthz open, and restricts snapshot to loopback or Bearer", func(t *testing.T) {
		t.Parallel()

		wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
			WorkspaceDir: t.TempDir(),
			AuthToken:    podSecret,
			ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
				p := pty.NewVirtualPane(tabID, tabID, cols, rows)
				p.FeedOutput([]byte("$ "))
				return p, nil
			},
			OnContextUpdate: func(req tui.ContextUpdateRequest) error {
				if req.OrbitURL == "trigger-secret-error" {
					return errors.New("internal-secret-db-password")
				}
				return nil
			},
			OnSnapshot: func(_ context.Context) ([]string, error) {
				return []string{"orbit"}, nil
			},
		}, tui.WithAuthToken(podSecret))
		if err != nil {
			t.Fatalf("NewWSServer: %v", err)
		}
		defer func() { _ = wsSrv.Close() }()

		handler := wsSrv.Handler()
		httpSrv := httptest.NewServer(handler)
		defer httpSrv.Close()

		// 1. /healthz stays open without auth for kubelet probes.
		hResp, err := http.Get(httpSrv.URL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		_ = hResp.Body.Close()
		if hResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz status = %d, want 200", hResp.StatusCode)
		}

		// 2. Protected endpoints reject missing or wrong Bearer token with 401.
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/v1/tabs"},
			{http.MethodDelete, "/api/v1/tabs/tab-1"},
			{http.MethodPost, "/api/v1/context"},
			{http.MethodPost, "/api/v1/upload"},
		} {
			for _, hdr := range []string{"", "Bearer wrong-token", "Basic dXNlcjpwYXNz"} {
				req, _ := http.NewRequest(tc.method, httpSrv.URL+tc.path, strings.NewReader("{}"))
				if hdr != "" {
					req.Header.Set("Authorization", hdr)
				}
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					t.Fatalf("%s %s (%q): %v", tc.method, tc.path, hdr, doErr)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("%s %s (%q) status = %d, want 401", tc.method, tc.path, hdr, resp.StatusCode)
				}
			}
		}

		// Unauthenticated WS upgrade is rejected with 401.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
		_, wsResp, dialErr := websocket.Dial(ctx, wsURL, nil)
		if dialErr == nil {
			t.Fatalf("expected unauthenticated WS dial to fail")
		}
		if wsResp != nil {
			_ = wsResp.Body.Close()
			if wsResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthenticated WS status = %d, want 401", wsResp.StatusCode)
			}
		}

		// Authenticated WS upgrade succeeds.
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + podSecret}},
		}) //nolint:bodyclose
		if err != nil {
			t.Fatalf("authenticated WS dial: %v", err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "ok")

		// 3. /api/v1/snapshot: non-loopback without Bearer -> 401; non-loopback with Bearer -> 200; loopback without Bearer -> 200.
		for _, tc := range []struct {
			name       string
			remoteAddr string
			auth       string
			wantCode   int
		}{
			{"remote without bearer", "10.244.0.9:54321", "", http.StatusUnauthorized},
			{"remote with wrong bearer", "10.244.0.9:54321", "Bearer wrong", http.StatusUnauthorized},
			{"remote with valid bearer", "10.244.0.9:54321", "Bearer " + podSecret, http.StatusOK},
			{"ipv4 loopback without bearer", "127.0.0.1:54321", "", http.StatusOK},
			{"ipv6 loopback without bearer", "[::1]:54321", "", http.StatusOK},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/snapshot", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("snapshot %s: status = %d, want %d", tc.name, rec.Code, tc.wantCode)
			}
		}

		// 4. L2: OnContextUpdate 500 does not leak raw error string.
		errPayload, _ := json.Marshal(tui.ContextUpdateRequest{OrbitURL: "trigger-secret-error"})
		ctxReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+"/api/v1/context", bytes.NewReader(errPayload))
		ctxReq.Header.Set("Content-Type", "application/json")
		ctxReq.Header.Set("Authorization", "Bearer "+podSecret)
		ctxResp, err := http.DefaultClient.Do(ctxReq)
		if err != nil {
			t.Fatalf("POST /api/v1/context error case: %v", err)
		}
		var ctxBody bytes.Buffer
		_, _ = ctxBody.ReadFrom(ctxResp.Body)
		_ = ctxResp.Body.Close()
		if ctxResp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", ctxResp.StatusCode)
		}
		if strings.Contains(ctxBody.String(), "internal-secret-db-password") {
			t.Fatalf("context 500 leaked internal error: %q", ctxBody.String())
		}
	})

	t.Run("H4 max active tabs cap prevents unbounded PTY spawning", func(t *testing.T) {
		t.Parallel()

		wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
			WorkspaceDir:  t.TempDir(),
			MaxActiveTabs: 2,
			ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
				p := pty.NewVirtualPane(tabID, tabID, cols, rows)
				p.FeedOutput([]byte("ready:" + tabID))
				return p, nil
			},
		})
		if err != nil {
			t.Fatalf("NewWSServer: %v", err)
		}
		defer func() { _ = wsSrv.Close() }()

		httpSrv := httptest.NewServer(wsSrv.Handler())
		defer httpSrv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsBase := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"

		for _, tab := range []string{"tab-1", "tab-2"} {
			c, _, dialErr := websocket.Dial(ctx, wsBase+"?tab="+tab, nil) //nolint:bodyclose
			if dialErr != nil {
				t.Fatalf("Dial %s: %v", tab, dialErr)
			}
			_, _, readErr := c.Read(ctx)
			if readErr != nil {
				t.Fatalf("Read initial snap on %s: %v", tab, readErr)
			}
			defer func(conn *websocket.Conn) { _ = conn.CloseNow() }(c)
		}

		// 3rd tab must be rejected and closed cleanly.
		c3, _, err := websocket.Dial(ctx, wsBase+"?tab=tab-3", nil) //nolint:bodyclose
		if err != nil {
			t.Fatalf("Dial tab-3: %v", err)
		}
		defer func() { _ = c3.CloseNow() }()
		if _, _, readErr := c3.Read(ctx); readErr == nil {
			t.Fatalf("expected tab-3 connection to close when max active tabs reached")
		}
		if len(wsSrv.ActiveTabIDs()) != 2 {
			t.Fatalf("expected 2 active tabs, got %v", wsSrv.ActiveTabIDs())
		}
	})

	t.Run("H6 upload rejects control chars, sensitive dotfiles, symlinks, and oversized bodies", func(t *testing.T) {
		t.Parallel()

		rootDir := t.TempDir()
		workspaceDir := filepath.Join(rootDir, "workspace")
		outsideFile := filepath.Join(rootDir, "outside-secret.txt")
		if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(outsideFile, []byte("DO_NOT_OVERWRITE"), 0o644); err != nil {
			t.Fatalf("WriteFile outsideFile: %v", err)
		}
		// Place a symlink inside workspace pointing outside workspace.
		symlinkPath := filepath.Join(workspaceDir, "escape.txt")
		if err := os.Symlink(outsideFile, symlinkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		wsSrv, err := tui.NewWSServer(tui.WSServerConfig{
			WorkspaceDir: workspaceDir,
			ShellSpawner: func(_ context.Context, tabID string, cols, rows int) (*pty.Pane, error) {
				return pty.NewVirtualPane(tabID, tabID, cols, rows), nil
			},
		})
		if err != nil {
			t.Fatalf("NewWSServer: %v", err)
		}
		defer func() { _ = wsSrv.Close() }()

		httpSrv := httptest.NewServer(wsSrv.Handler())
		defer httpSrv.Close()

		badNames := []string{
			"null\x00byte.txt",
			"ansi\x1b[31mred.txt",
			"newline\nfile.txt",
			"del\x7ffile.txt",
			".envrc",
			".ENVRC",
			".mcp.json",
			".git",
			".orbit",
			".bashrc",
			".profile",
			".zshrc",
			".ssh",
			"nested/path/.envrc",
			"escape.txt", // pre-existing symlink!
		}

		for _, badName := range badNames {
			payload, _ := json.Marshal(protocol.UploadPayload{
				Name: badName,
				Data: "aGVsbG8=", // "hello"
			})
			resp, postErr := http.Post(httpSrv.URL+"/api/v1/upload", "application/json", bytes.NewReader(payload))
			if postErr != nil {
				t.Fatalf("POST upload %q: %v", badName, postErr)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("upload %q status = %d, want 400", badName, resp.StatusCode)
			}
		}

		// Verify symlink target outside workspace was NEVER overwritten.
		gotOutside, err := os.ReadFile(outsideFile)
		if err != nil || string(gotOutside) != "DO_NOT_OVERWRITE" {
			t.Fatalf("outsideFile was modified or unreadable: (%q, %v)", gotOutside, err)
		}

		// Verify oversized (>50 MiB) HTTP upload is rejected with 413 Request Entity Too Large.
		oversized := bytes.NewReader(make([]byte, (50<<20)+1024))
		overResp, err := http.Post(httpSrv.URL+"/api/v1/upload", "application/json", oversized)
		if err != nil {
			t.Fatalf("POST oversized upload: %v", err)
		}
		_ = overResp.Body.Close()
		if overResp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized upload status = %d, want 413", overResp.StatusCode)
		}
	})
}
