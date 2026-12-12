package watch

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatcherOutageAndRecovery(t *testing.T) {
	var isOnline atomic.Bool
	isOnline.Store(true)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isOnline.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		payload := NodeHealthPayload{
			Status:        "ok",
			NodeName:      "test-node",
			UptimeSeconds: 3600,
			StorageOK:     true,
			StorageUsed:   "50 GB",
			StorageFree:   "450 GB",
			MemoryUsedMB:  2048,
			MemoryTotalMB: 8192,
			ActiveModules: []string{"photos", "shares"},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(payload)
	}))
	defer server.Close()

	w := NewWatcher(100*time.Millisecond, 20*time.Millisecond)
	w.failureCountLimit = 1

	var alertReceived atomic.Bool
	var recoveryReceived atomic.Bool

	w.OnAlert = func(nodeID, reason string, downtime time.Duration) {
		alertReceived.Store(true)
	}

	w.OnRecover = func(nodeID string, totalDowntime time.Duration) {
		recoveryReceived.Store(true)
	}

	w.AddNode("test-node", server.URL, "")

	// 1. Initial check: server is online
	w.checkPeers()
	status, ok := w.GetPeerStatus("test-node")
	if !ok || !status.IsOnline {
		t.Fatalf("Nodo dovrebbe essere inizialmente online")
	}

	// 2. Simulate server failure
	isOnline.Store(false)
	// First failed check starts downtime
	w.checkPeers()
	// Wait past alert threshold
	time.Sleep(150 * time.Millisecond)
	// Second failed check triggers alert
	w.checkPeers()

	// Wait for alert callback goroutine
	for i := 0; i < 50 && !alertReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	if !alertReceived.Load() {
		t.Errorf("Allarme non ricevuto dopo che il server è andato offline")
	}

	status, _ = w.GetPeerStatus("test-node")
	if status.IsOnline {
		t.Errorf("Stato del nodo dovrebbe essere offline")
	}

	// 3. Simulate recovery
	isOnline.Store(true)
	w.checkPeers()

	// Wait for recovery callback goroutine
	for i := 0; i < 50 && !recoveryReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	if !recoveryReceived.Load() {
		t.Errorf("Notifica di rientro non ricevuta dopo il ripristino")
	}

	status, _ = w.GetPeerStatus("test-node")
	if !status.IsOnline {
		t.Errorf("Stato del nodo dovrebbe essere tornato online")
	}
}

func TestReceiverPushMode(t *testing.T) {
	w := NewWatcher(100*time.Millisecond, 20*time.Millisecond)
	w.SetSecretToken("secret-token-123")

	var alertReceived atomic.Bool
	var recoveryReceived atomic.Bool
	var warningReceived atomic.Bool

	w.OnAlert = func(nodeID, reason string, downtime time.Duration) {
		alertReceived.Store(true)
	}

	w.OnRecover = func(nodeID string, totalDowntime time.Duration) {
		recoveryReceived.Store(true)
	}

	w.OnWarning = func(nodeID, title, details string) {
		warningReceived.Store(true)
	}

	// 1. Send valid heartbeat
	payload := &NodeHealthPayload{
		NodeName:      "nas-server",
		Status:        "ok",
		UptimeSeconds: 12000,
		StorageOK:     true,
		CPUTemp:       45.0,
		MemoryUsedMB:  1024,
		MemoryTotalMB: 4096,
	}

	// Test unconfigured secretToken on watcher
	wUnauth := NewWatcher(100*time.Millisecond, 20*time.Millisecond)
	if err := wUnauth.HandleHeartbeat(payload, "any-token"); err == nil {
		t.Fatalf("expected error when secretToken is not configured, got nil")
	}

	// Test bad token: different length
	if err := w.HandleHeartbeat(payload, "short"); err == nil {
		t.Fatalf("expected error on different length token, got nil")
	}

	// Test bad token: same length but wrong
	if err := w.HandleHeartbeat(payload, "secret-token-999"); err == nil {
		t.Fatalf("expected error on invalid token, got nil")
	}

	// Test good token
	err := w.HandleHeartbeat(payload, "secret-token-123")
	if err != nil {
		t.Fatalf("unexpected error on valid heartbeat: %v", err)
	}

	peer, ok := w.GetPeerStatus("nas-server")
	if !ok || !peer.IsOnline || peer.LatestPayload == nil {
		t.Fatalf("peer should be registered and online")
	}

	// 2. Simulate timeout past threshold
	time.Sleep(150 * time.Millisecond)
	w.CheckDeadManTimeout()

	for i := 0; i < 50 && !alertReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	if !alertReceived.Load() {
		t.Errorf("expected dead man's timeout alert, but none received")
	}

	peer, _ = w.GetPeerStatus("nas-server")
	if peer.IsOnline {
		t.Errorf("peer should be marked offline after timeout")
	}

	// 3. Heartbeat recovery
	err = w.HandleHeartbeat(payload, "Bearer secret-token-123")
	if err != nil {
		t.Fatalf("recovery heartbeat failed: %v", err)
	}

	for i := 0; i < 50 && !recoveryReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	if !recoveryReceived.Load() {
		t.Errorf("expected recovery notification, but none received")
	}

	peer, _ = w.GetPeerStatus("nas-server")
	if !peer.IsOnline {
		t.Errorf("peer should be marked online after recovery")
	}

	// 4. Test High Temperature Warning
	hotPayload := &NodeHealthPayload{
		NodeName:  "nas-server",
		StorageOK: true,
		SmartOK:   true,
		CPUTemp:   85.5,
	}
	_ = w.HandleHeartbeat(hotPayload, "secret-token-123")
	for i := 0; i < 50 && !warningReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !warningReceived.Load() {
		t.Errorf("expected high temp warning, but none received")
	}

	// 5. Test S.M.A.R.T. Hardware Warning
	var smartWarningTitle, smartWarningDetails string
	var smartWarningReceived atomic.Bool
	w.OnWarning = func(nodeID, title, details string) {
		smartWarningTitle = title
		smartWarningDetails = details
		smartWarningReceived.Store(true)
	}

	failingSmartPayload := &NodeHealthPayload{
		NodeName:    "nas-server",
		Status:      "ok",
		StorageOK:   false,
		SmartOK:     false,
		SmartStatus: "🔴 Allarme Hardware: sdb (WDC WD40EFZX: GUASTO IMMINENTE)",
	}
	_ = w.HandleHeartbeat(failingSmartPayload, "secret-token-123")
	for i := 0; i < 50 && !smartWarningReceived.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !smartWarningReceived.Load() {
		t.Errorf("expected SMART warning callback, but none received")
	}
	if smartWarningTitle != "Allarme Hardware Disco (S.M.A.R.T.)" {
		t.Errorf("unexpected warning title: got %q", smartWarningTitle)
	}
	if !strings.Contains(smartWarningDetails, "GUASTO IMMINENTE") {
		t.Errorf("unexpected warning details: got %q", smartWarningDetails)
	}
}

func TestReceiverAuthBeforeParsingTempDedupeAndPeerLimit(t *testing.T) {
	w := NewWatcher(time.Minute, 10*time.Second)
	w.SetSecretToken("correct-token")

	var tempWarnings atomic.Int32
	w.OnWarning = func(nodeID, title, details string) {
		if strings.Contains(title, "Temperatura") {
			tempWarnings.Add(1)
		}
	}

	h := w.receiverHandler()

	// 1. Bad token + malformed JSON body must return 401 (auth checked BEFORE parsing JSON).
	reqBad := httptest.NewRequest(http.MethodPost, "/api/heartbeat", strings.NewReader("{invalid-json"))
	reqBad.Header.Set("X-Allod-Token", "wrong-token")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before JSON parse on invalid token, got %d (%s)", recBad.Code, recBad.Body.String())
	}

	// 2. Two consecutive heartbeats with CPUTemp 85 trigger only one OnWarning.
	hot := &NodeHealthPayload{NodeName: "node-1", StorageOK: true, SmartOK: true, CPUTemp: 85.0}
	if err := w.HandleHeartbeat(hot, "correct-token"); err != nil {
		t.Fatalf("first hot heartbeat failed: %v", err)
	}
	if err := w.HandleHeartbeat(hot, "correct-token"); err != nil {
		t.Fatalf("second hot heartbeat failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := tempWarnings.Load(); got != 1 {
		t.Fatalf("expected exactly 1 temperature warning for consecutive CPUTemp=85, got %d", got)
	}

	// Cooling below 75 resets TempWarningSent so a subsequent spike triggers again.
	cool := &NodeHealthPayload{NodeName: "node-1", StorageOK: true, SmartOK: true, CPUTemp: 70.0}
	_ = w.HandleHeartbeat(cool, "correct-token")
	_ = w.HandleHeartbeat(hot, "correct-token")
	time.Sleep(50 * time.Millisecond)
	if got := tempWarnings.Load(); got != 2 {
		t.Fatalf("expected 2nd temperature warning after cooling <75 and rising again, got %d", got)
	}

	// 3. Registering more than 64 distinct nodes is rejected.
	for i := 2; i <= 64; i++ {
		p := &NodeHealthPayload{NodeName: fmt.Sprintf("node-%d", i), StorageOK: true, SmartOK: true}
		if err := w.HandleHeartbeat(p, "correct-token"); err != nil {
			t.Fatalf("node-%d failed unexpectedly: %v", i, err)
		}
	}
	overflow := &NodeHealthPayload{NodeName: "node-65", StorageOK: true, SmartOK: true}
	if err := w.HandleHeartbeat(overflow, "correct-token"); err == nil {
		t.Fatalf("expected 65th distinct node to be rejected")
	}
}
