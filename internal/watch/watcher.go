package watch

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NodeHealthPayload defines the structure returned by /api/health on the Allod server.
type NodeHealthPayload struct {
	Status         string   `json:"status"`
	NodeName       string   `json:"node_name"`
	UptimeSeconds  int64    `json:"uptime_seconds"`
	StorageOK      bool     `json:"storage_ok"`
	StorageStatus  string   `json:"storage_status,omitempty"`
	StorageUsed    string   `json:"storage_used,omitempty"`
	StorageFree    string   `json:"storage_free,omitempty"`
	StorageFreePct int      `json:"storage_free_pct,omitempty"`
	CPULoad        float64  `json:"cpu_load,omitempty"`
	CPUTemp        float64  `json:"cpu_temp,omitempty"`
	MemoryUsedMB   int      `json:"memory_used_mb,omitempty"`
	MemoryTotalMB  int      `json:"memory_total_mb,omitempty"`
	ActiveModules  []string `json:"active_modules,omitempty"`
	SmartOK        bool     `json:"smart_ok"`
	SmartStatus    string   `json:"smart_status,omitempty"`
}

// PeerStatus tracks the real-time connectivity and health of a monitored node.
type PeerStatus struct {
	ID                  string
	URL                 string
	Token               string
	LastSeen            time.Time
	DowntimeStart       time.Time
	IsOnline            bool
	ConsecutiveFailures int
	AlertSent           bool
	LatestPayload       *NodeHealthPayload
	StorageWarningSent  bool
	SmartWarningSent    bool
	TempWarningSent     bool
}

// Watcher manages background polling of one or more Allod nodes.
type Watcher struct {
	mu                sync.Mutex
	peers             map[string]*PeerStatus
	alertThreshold    time.Duration
	checkInterval     time.Duration
	failureCountLimit int
	stopChan          chan struct{}
	client            *http.Client
	secretToken       string
	receiverSrv       *http.Server
	OnAlert           func(nodeID, reason string, downtime time.Duration)
	OnRecover         func(nodeID string, totalDowntime time.Duration)
	OnWarning         func(nodeID, title, details string)
}

// NewWatcher creates an enhanced watcher.
func NewWatcher(alertThreshold, checkInterval time.Duration) *Watcher {
	if alertThreshold <= 0 {
		alertThreshold = 3 * time.Minute
	}
	if checkInterval <= 0 {
		checkInterval = 30 * time.Second
	}

	return &Watcher{
		peers:             make(map[string]*PeerStatus),
		alertThreshold:    alertThreshold,
		checkInterval:     checkInterval,
		failureCountLimit: 3,
		stopChan:          make(chan struct{}),
		client:            &http.Client{Timeout: 5 * time.Second},
	}
}

// AddNode registers a target node for periodic health inspection.
func (w *Watcher) AddNode(id, rawURL, token string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	targetURL := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		targetURL = "http://" + targetURL
	}
	if !strings.HasSuffix(targetURL, "/api/health") {
		targetURL = strings.TrimSuffix(targetURL, "/") + "/api/health"
	}

	w.peers[id] = &PeerStatus{
		ID:                  id,
		URL:                 targetURL,
		Token:               token,
		LastSeen:            time.Now(),
		IsOnline:            true,
		ConsecutiveFailures: 0,
		AlertSent:           false,
	}
}

// AddPeer preserves backward-compatibility for PoC test callers.
func (w *Watcher) AddPeer(id, address string) {
	w.AddNode(id, address, "")
}

// Start begins the monitoring ticker loop in the background.
func (w *Watcher) Start() {
	go w.loop()
}

// Stop gracefully shuts down the watcher loop.
func (w *Watcher) Stop() {
	close(w.stopChan)
}

func (w *Watcher) loop() {
	ticker := time.NewTicker(w.checkInterval)
	defer ticker.Stop()

	// Initial check immediately on startup
	w.checkPeers()

	for {
		select {
		case <-w.stopChan:
			return
		case <-ticker.C:
			w.checkPeers()
		}
	}
}

type targetCheck struct {
	id    string
	url   string
	token string
}

func (w *Watcher) checkPeers() {
	w.mu.Lock()
	targets := make([]targetCheck, 0, len(w.peers))
	for id, peer := range w.peers {
		targets = append(targets, targetCheck{id: id, url: peer.URL, token: peer.Token})
	}
	w.mu.Unlock()

	type probeResult struct {
		id      string
		success bool
		err     error
		payload *NodeHealthPayload
	}

	results := make([]probeResult, len(targets))
	var wg sync.WaitGroup

	for i, target := range targets {
		wg.Add(1)
		go func(idx int, t targetCheck) {
			defer wg.Done()

			req, err := http.NewRequest(http.MethodGet, t.url, nil)
			if err != nil {
				results[idx] = probeResult{id: t.id, success: false, err: err}
				return
			}
			if t.token != "" {
				req.Header.Set("X-Allod-Watch-Token", t.token)
			}

			resp, err := w.client.Do(req)
			if err != nil {
				results[idx] = probeResult{id: t.id, success: false, err: err}
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				results[idx] = probeResult{
					id:      t.id,
					success: false,
					err:     fmt.Errorf("HTTP status %d", resp.StatusCode),
				}
				return
			}

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				results[idx] = probeResult{id: t.id, success: false, err: err}
				return
			}

			var payload NodeHealthPayload
			if err := json.Unmarshal(body, &payload); err == nil && payload.Status != "" {
				results[idx] = probeResult{id: t.id, success: true, payload: &payload}
			} else {
				// Success probe even if JSON parsing differs (e.g. plain 200 OK)
				results[idx] = probeResult{id: t.id, success: true}
			}
		}(i, target)
	}

	wg.Wait()

	w.mu.Lock()
	defer w.mu.Unlock()

	now := time.Now()

	for _, res := range results {
		peer, exists := w.peers[res.id]
		if !exists {
			continue
		}

		if res.success {
			if !peer.IsOnline {
				// Node just recovered from downtime!
				totalDowntime := now.Sub(peer.DowntimeStart)
				fmt.Printf("💚 [Watchdog] Rientro: Il nodo %s è tornato online! (Disservizio: %v)\n", peer.ID, totalDowntime.Round(time.Second))
				peer.IsOnline = true
				peer.AlertSent = false
				peer.ConsecutiveFailures = 0

				if w.OnRecover != nil {
					go w.OnRecover(peer.ID, totalDowntime)
				}
			} else {
				peer.ConsecutiveFailures = 0
			}

			peer.LastSeen = now
			if res.payload != nil {
				peer.LatestPayload = res.payload

				// Check for S.M.A.R.T. hardware warnings
				if !res.payload.SmartOK && !peer.SmartWarningSent && res.payload.SmartStatus != "" && !strings.Contains(res.payload.SmartStatus, "Nessun disco") {
					peer.SmartWarningSent = true
					if w.OnWarning != nil {
						go w.OnWarning(peer.ID, "Allarme Hardware Disco (S.M.A.R.T.)", res.payload.SmartStatus)
					}
				} else if res.payload.SmartOK {
					peer.SmartWarningSent = false
				}

				// Check for storage warnings
				if !res.payload.StorageOK && !peer.StorageWarningSent {
					peer.StorageWarningSent = true
					if w.OnWarning != nil {
						detail := "Il pool di archiviazione segnala anomalie o spazio in esaurimento."
						if res.payload.StorageStatus != "" {
							detail = res.payload.StorageStatus
						}
						go w.OnWarning(peer.ID, "Storage Degradato", detail)
					}
				} else if res.payload.StorageOK {
					peer.StorageWarningSent = false
				}
			}
		} else {
			peer.ConsecutiveFailures++
			if peer.IsOnline {
				if peer.ConsecutiveFailures == 1 {
					peer.DowntimeStart = now
				}
				downtime := now.Sub(peer.DowntimeStart)

				if (downtime >= w.alertThreshold || peer.ConsecutiveFailures >= w.failureCountLimit) && !peer.AlertSent {
					peer.IsOnline = false
					peer.AlertSent = true
					errMsg := "connessione rifiutata o timeout"
					if res.err != nil {
						errMsg = res.err.Error()
					}

					fmt.Printf("🔴 [Watchdog] ALLARME (PEER_LOST): Il nodo %s non risponde da %v! (Soglia: %v, Causa: %v)\n",
						peer.ID, downtime.Round(time.Second), w.alertThreshold, errMsg)

					if w.OnAlert != nil {
						go w.OnAlert(peer.ID, errMsg, downtime)
					}
				}
			}
		}
	}
}

// GetPeerStatus returns the latest status of a monitored node.
func (w *Watcher) GetPeerStatus(id string) (*PeerStatus, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	peer, exists := w.peers[id]
	if !exists {
		return nil, false
	}
	cp := *peer
	return &cp, true
}

// GetAllPeers returns copies of all monitored peers.
func (w *Watcher) GetAllPeers() map[string]PeerStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	res := make(map[string]PeerStatus, len(w.peers))
	for k, v := range w.peers {
		res[k] = *v
	}
	return res
}

// SetSecretToken configures the pre-shared secret token for validating incoming heartbeats.
func (w *Watcher) SetSecretToken(token string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.secretToken = strings.TrimSpace(token)
}

func (w *Watcher) checkTokenLocked(token string) error {
	// Reject unauthenticated push heartbeats when secret_token is not configured
	if w.secretToken == "" {
		return fmt.Errorf("autenticazione fallita: secret_token non configurato sul ricevitore")
	}

	cleanedToken := strings.TrimSpace(token)
	if strings.HasPrefix(strings.ToLower(cleanedToken), "bearer ") {
		cleanedToken = strings.TrimSpace(cleanedToken[7:])
	}
	if subtle.ConstantTimeCompare([]byte(cleanedToken), []byte(w.secretToken)) != 1 {
		return fmt.Errorf("autenticazione fallita: token non valido")
	}
	return nil
}

func (w *Watcher) checkToken(token string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.checkTokenLocked(token)
}

// HandleHeartbeat processes an incoming push heartbeat from an Allod node.
func (w *Watcher) HandleHeartbeat(payload *NodeHealthPayload, token string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.checkTokenLocked(token); err != nil {
		return err
	}

	if payload == nil {
		return fmt.Errorf("payload heartbeat vuoto")
	}

	nodeID := strings.TrimSpace(payload.NodeName)
	if nodeID == "" {
		nodeID = "allod-node"
	}

	now := time.Now()
	peer, exists := w.peers[nodeID]
	if !exists {
		if len(w.peers) >= 64 {
			return fmt.Errorf("limite massimo di nodi registrati (64) raggiunto")
		}
		peer = &PeerStatus{
			ID:            nodeID,
			IsOnline:      true,
			LastSeen:      now,
			LatestPayload: payload,
		}
		w.peers[nodeID] = peer
	} else {
		if !peer.IsOnline {
			// Node recovered from downtime!
			totalDowntime := now.Sub(peer.DowntimeStart)
			fmt.Printf("💚 [Watchdog Receiver] Rientro: Il nodo %s è tornato online! (Disservizio: %v)\n", nodeID, totalDowntime.Round(time.Second))
			peer.IsOnline = true
			peer.AlertSent = false
			peer.ConsecutiveFailures = 0

			if w.OnRecover != nil {
				go w.OnRecover(nodeID, totalDowntime)
			}
		}

		peer.LastSeen = now
		peer.LatestPayload = payload
		peer.ConsecutiveFailures = 0
	}

	// S.M.A.R.T. Hardware warning check
	if !payload.SmartOK && !peer.SmartWarningSent && payload.SmartStatus != "" && !strings.Contains(payload.SmartStatus, "Nessun disco") {
		peer.SmartWarningSent = true
		if w.OnWarning != nil {
			go w.OnWarning(nodeID, "Allarme Hardware Disco (S.M.A.R.T.)", payload.SmartStatus)
		}
	} else if payload.SmartOK {
		peer.SmartWarningSent = false
	}

	// Warnings check
	if !payload.StorageOK && !peer.StorageWarningSent {
		peer.StorageWarningSent = true
		if w.OnWarning != nil {
			detail := "Il pool di archiviazione segnala anomalie o spazio in esaurimento."
			if payload.StorageStatus != "" {
				detail = payload.StorageStatus
			}
			go w.OnWarning(nodeID, "Storage Degradato", detail)
		}
	} else if payload.StorageOK {
		peer.StorageWarningSent = false
	}

	if payload.CPUTemp >= 80.0 && !peer.TempWarningSent {
		peer.TempWarningSent = true
		if w.OnWarning != nil {
			go w.OnWarning(nodeID, "Temperatura CPU Elevata", fmt.Sprintf("Sensore termico a %.1f°C - possibile throttling.", payload.CPUTemp))
		}
	} else if payload.CPUTemp < 75.0 {
		peer.TempWarningSent = false
	}

	return nil
}

// CheckDeadManTimeout inspects all peers for missed heartbeats and fires alerts if threshold exceeded.
func (w *Watcher) CheckDeadManTimeout() {
	w.mu.Lock()
	defer w.mu.Unlock()

	now := time.Now()
	for _, peer := range w.peers {
		if peer.IsOnline {
			silenceDuration := now.Sub(peer.LastSeen)
			if silenceDuration >= w.alertThreshold && !peer.AlertSent {
				peer.IsOnline = false
				peer.AlertSent = true
				peer.DowntimeStart = peer.LastSeen

				msg := fmt.Sprintf("Nessun heartbeat ricevuto da oltre %v (soglia: %v). Possibile blackout elettrico o caduta linea internet.",
					silenceDuration.Round(time.Second), w.alertThreshold)

				fmt.Printf("🔴 [Watchdog Receiver] ALLARME (HEARTBEAT_LOST): Il nodo %s non risponde da %v!\n",
					peer.ID, silenceDuration.Round(time.Second))

				if w.OnAlert != nil {
					go w.OnAlert(peer.ID, msg, silenceDuration)
				}
			}
		}
	}
}

// StartReceiver launches the HTTP heartbeat receiver server and background dead man's watchdog ticker.
func (w *Watcher) StartReceiver(port int, secretToken string) (*http.Server, error) {
	return w.StartReceiverOn(os.Getenv("IP"), port, secretToken)
}

func (w *Watcher) receiverHandler() http.Handler {
	mux := http.NewServeMux()

	// 1. Healthcheck endpoints
	healthHandler := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]interface{}{
			"status":  "ok",
			"service": "allod-watch",
			"mode":    "receiver",
			"time":    time.Now().Format(time.RFC3339),
		})
	}
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/health", healthHandler)
	mux.HandleFunc("/api/health", healthHandler)

	// 2. Heartbeat push receiver
	mux.HandleFunc("/api/heartbeat", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		token := r.Header.Get("X-Allod-Token")
		if token == "" {
			token = r.Header.Get("Authorization")
		}
		if err := w.checkToken(token); err != nil {
			http.Error(rw, err.Error(), http.StatusUnauthorized)
			return
		}

		r.Body = http.MaxBytesReader(rw, r.Body, 64<<10)
		var payload NodeHealthPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(rw, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		if err := w.HandleHeartbeat(&payload, token); err != nil {
			if strings.Contains(err.Error(), "autenticazione fallita") {
				http.Error(rw, err.Error(), http.StatusUnauthorized)
				return
			}
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}

		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]interface{}{
			"status":      "ok",
			"message":     "heartbeat received",
			"received_at": time.Now().Format(time.RFC3339),
		})
	})

	return mux
}

// StartReceiverOn launches the HTTP heartbeat receiver bound to a specific IP/host and port.
func (w *Watcher) StartReceiverOn(bindIP string, port int, secretToken string) (*http.Server, error) {
	if port <= 0 {
		port = 8443
	}
	w.SetSecretToken(secretToken)

	mux := w.receiverHandler()

	bindAddr := fmt.Sprintf(":%d", port)
	bindIP = strings.TrimSpace(bindIP)
	if bindIP != "" {
		bindAddr = net.JoinHostPort(bindIP, strconv.Itoa(port))
	}

	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, fmt.Errorf("impossibile avviare il listener su %s: %w", bindAddr, err)
	}

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	w.mu.Lock()
	w.receiverSrv = srv
	w.mu.Unlock()

	// Launch Dead Man's Watchdog loop in background
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-w.stopChan:
				return
			case <-ticker.C:
				w.CheckDeadManTimeout()
			}
		}
	}()

	// Launch HTTP Server in background
	go func() {
		fmt.Printf("✓ [Watchdog Receiver] Server HTTP in ascolto su %s (/api/heartbeat)\n", bindAddr)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			fmt.Printf("❌ [Watchdog Receiver] Errore server HTTP: %v\n", err)
		}
	}()

	return srv, nil
}

// StopReceiver gracefully stops the receiver HTTP server.
func (w *Watcher) StopReceiver(ctx context.Context) error {
	w.mu.Lock()
	srv := w.receiverSrv
	w.mu.Unlock()

	if srv != nil {
		return srv.Shutdown(ctx)
	}
	return nil
}
