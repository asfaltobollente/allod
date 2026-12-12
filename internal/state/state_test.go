package state

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStateStoreLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-state.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer store.Close()

	// 1. Save module
	err = store.SaveModule("photos", "standard", "hash123")
	if err != nil {
		t.Fatalf("failed to save module: %v", err)
	}

	// 2. Get module
	mod, err := store.GetModule("photos")
	if err != nil || mod == nil {
		t.Fatalf("failed to get module: %v", err)
	}
	if mod.Level != "standard" || mod.ContentHash != "hash123" {
		t.Errorf("unexpected module data: %+v", mod)
	}

	// 3. List modules
	mods, err := store.ListModules()
	if err != nil || len(mods) != 1 {
		t.Fatalf("expected 1 module in list, got %d", len(mods))
	}

	// 4. Node meta
	err = store.SetMeta("test_key", "test_value")
	if err != nil {
		t.Fatalf("failed to set meta: %v", err)
	}
	val, err := store.GetMeta("test_key")
	if err != nil || val != "test_value" {
		t.Errorf("expected meta 'test_value', got %q", val)
	}

	// 5. Delete module
	err = store.DeleteModule("photos")
	if err != nil {
		t.Fatalf("failed to delete module: %v", err)
	}
	modAfter, _ := store.GetModule("photos")
	if modAfter != nil {
		t.Errorf("expected module to be deleted, found: %+v", modAfter)
	}
}

func TestFamilyMembersLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-family.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer store.Close()

	// 1. Create family member
	m := &FamilyMember{
		Username:     "mario",
		FirstName:    "Mario",
		LastName:     "Rossi",
		Email:        "mario@example.com",
		Role:         "admin",
		AvatarColor:  "#38bdf8",
		Notes:        "iPhone 15 + ThinkPad",
		SmbActive:    true,
		PhotosLinked: true,
	}
	if err := store.CreateFamilyMember(m); err != nil {
		t.Fatalf("failed to create member: %v", err)
	}
	if m.ID == 0 {
		t.Errorf("expected non-zero member ID")
	}

	// 2. Get member
	fetched, err := store.GetFamilyMember("mario")
	if err != nil || fetched == nil {
		t.Fatalf("failed to get member: %v", err)
	}
	if fetched.FirstName != "Mario" || fetched.LastName != "Rossi" || fetched.Role != "admin" {
		t.Errorf("unexpected member fields: %+v", fetched)
	}

	// 3. List members
	list, err := store.ListFamilyMembers()
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 member in list, got %d", len(list))
	}

	// 4. Update member
	fetched.Role = "member"
	fetched.Notes = "Updated device"
	if err := store.UpdateFamilyMember(fetched); err != nil {
		t.Fatalf("failed to update member: %v", err)
	}
	updated, _ := store.GetFamilyMember("mario")
	if updated.Role != "member" || updated.Notes != "Updated device" {
		t.Errorf("expected updated role and notes, got: %+v", updated)
	}

	// 5. Create & Validate Reset / Onboarding Token
	token, err := store.CreateResetToken("mario", 2*time.Hour)
	if err != nil || token == "" {
		t.Fatalf("failed to create token: %v", err)
	}
	tokenMember, err := store.ValidateResetToken(token)
	if err != nil || tokenMember == nil {
		t.Fatalf("failed to validate token: %v", err)
	}
	if tokenMember.Username != "mario" {
		t.Errorf("expected token for mario, got %s", tokenMember.Username)
	}

	// 6. Consume Token
	if err := store.ConsumeResetToken(token); err != nil {
		t.Fatalf("failed to consume token: %v", err)
	}
	_, err = store.ValidateResetToken(token)
	if err == nil {
		t.Errorf("expected error for consumed token, got nil")
	}

	// 7. Set & verify family member password
	m2 := &FamilyMember{
		Username:  "anna",
		FirstName: "Anna",
		LastName:  "Rossi",
	}
	if err := store.CreateFamilyMember(m2); err != nil {
		t.Fatalf("failed to create anna: %v", err)
	}
	if err := store.SetFamilyMemberPassword("anna", "fakehash123", "fakesalt456"); err != nil {
		t.Fatalf("failed to set password for anna: %v", err)
	}
	fetchedAnna, err := store.GetFamilyMember("anna")
	if err != nil || fetchedAnna == nil {
		t.Fatalf("failed to get anna: %v", err)
	}
	if fetchedAnna.PasswordHash != "fakehash123" || fetchedAnna.PasswordSalt != "fakesalt456" {
		t.Errorf("expected anna password fields to match, got hash=%q salt=%q", fetchedAnna.PasswordHash, fetchedAnna.PasswordSalt)
	}

	// 8. Delete Member
	if err := store.DeleteFamilyMember("mario"); err != nil {
		t.Fatalf("failed to delete member: %v", err)
	}
	deleted, _ := store.GetFamilyMember("mario")
	if deleted != nil {
		t.Errorf("expected member to be deleted, got: %+v", deleted)
	}
}

func TestAdminAuthLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-admin-auth.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	defer store.Close()

	hasAuth, err := store.HasAdminAuth()
	if err != nil {
		t.Fatalf("HasAdminAuth error: %v", err)
	}
	if hasAuth {
		t.Errorf("expected false for new db")
	}

	if err := store.SetAdminAuth("hash_xyz", "salt_123"); err != nil {
		t.Fatalf("failed to set admin auth: %v", err)
	}

	hasAuth, err = store.HasAdminAuth()
	if err != nil || !hasAuth {
		t.Errorf("expected true after setting admin auth")
	}

	h, s, err := store.GetAdminAuth()
	if err != nil || h != "hash_xyz" || s != "salt_123" {
		t.Errorf("unexpected admin auth: hash=%s, salt=%s", h, s)
	}

	if err := store.ClearAdminAuth(); err != nil {
		t.Fatalf("failed to clear admin auth: %v", err)
	}
	hasAuth, _ = store.HasAdminAuth()
	if hasAuth {
		t.Errorf("expected false after clear")
	}
}

func TestSessionLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-session.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	defer store.Close()

	// 1. Create session
	token, err := store.CreateSession("admin", "admin", 1*time.Hour)
	if err != nil || token == "" {
		t.Fatalf("failed to create session: %v", err)
	}

	// 2. Get session
	sess, err := store.GetSession(token)
	if err != nil || sess == nil {
		t.Fatalf("failed to get session: %v", err)
	}
	if sess.UserType != "admin" || sess.Username != "admin" {
		t.Errorf("unexpected session data: %+v", sess)
	}

	// 3. Expired session
	shortToken, err := store.CreateSession("family", "mario", -10*time.Second)
	if err != nil {
		t.Fatalf("failed to create expired session: %v", err)
	}
	expSess, err := store.GetSession(shortToken)
	if err != nil {
		t.Fatalf("unexpected error getting expired session: %v", err)
	}
	if expSess != nil {
		t.Errorf("expected nil for expired session, got: %+v", expSess)
	}

	// 4. Delete session
	if err := store.DeleteSession(token); err != nil {
		t.Fatalf("failed to delete session: %v", err)
	}
	delSess, _ := store.GetSession(token)
	if delSess != nil {
		t.Errorf("expected session to be deleted, got: %+v", delSess)
	}
}

func TestSentinelConfigLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-sentinel-state.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer store.Close()

	// 1. Initial defaults
	cfg, err := store.GetSentinelConfig()
	if err != nil {
		t.Fatalf("failed to get default sentinel config: %v", err)
	}
	if cfg.WeatherCity != "Roma" || cfg.DigestTime != "08:30" || cfg.DownThresholdSeconds != 300 || cfg.Mode != "push" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}

	// 2. Save config
	cfg.Mode = "push"
	cfg.VPSHost = "203.0.113.50"
	cfg.VPSPort = 8443
	cfg.SecretToken = "token-xyz-789"
	cfg.PushIntervalSeconds = 90
	cfg.TelegramBotToken = "123456:ABC-DEF"
	cfg.TelegramChatID = "987654321"
	cfg.WeatherCity = "Milano"
	cfg.DigestTime = "07:45"
	cfg.DownThresholdSeconds = 120
	cfg.VPSSetupKey = "NB-SETUP-TEST-KEY"

	if err := store.SaveSentinelConfig(cfg); err != nil {
		t.Fatalf("failed to save sentinel config: %v", err)
	}

	// 3. Retrieve saved
	saved, err := store.GetSentinelConfig()
	if err != nil {
		t.Fatalf("failed to get saved sentinel config: %v", err)
	}
	if saved.Mode != "push" || saved.VPSHost != "203.0.113.50" || saved.VPSPort != 8443 ||
		saved.SecretToken != "token-xyz-789" || saved.PushIntervalSeconds != 90 ||
		saved.TelegramBotToken != "123456:ABC-DEF" || saved.TelegramChatID != "987654321" ||
		saved.WeatherCity != "Milano" || saved.DigestTime != "07:45" ||
		saved.DownThresholdSeconds != 120 || saved.VPSSetupKey != "NB-SETUP-TEST-KEY" {
		t.Errorf("mismatch in saved sentinel config: %+v", saved)
	}

	// 4. Update partial
	saved.WeatherCity = "Napoli"
	if err := store.SaveSentinelConfig(saved); err != nil {
		t.Fatalf("failed to update sentinel config: %v", err)
	}
	updated, err := store.GetSentinelConfig()
	if err != nil {
		t.Fatalf("failed to retrieve updated sentinel config: %v", err)
	}
	if updated.WeatherCity != "Napoli" || updated.TelegramBotToken != "123456:ABC-DEF" {
		t.Errorf("mismatch after update: %+v", updated)
	}
}

func TestWoLDevicesLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test-wol-state.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer store.Close()

	// 1. Initial list should be empty
	devs, err := store.ListWoLDevices()
	if err != nil {
		t.Fatalf("failed to list WoL devices: %v", err)
	}
	if len(devs) != 0 {
		t.Errorf("expected 0 devices initially, got %d", len(devs))
	}

	// 2. Add device
	dev1 := &WoLDevice{
		Name:        "PC Principale",
		MACAddress:  "00:D8:61:33:0E:1F",
		BroadcastIP: "255.255.255.255",
		Port:        9,
	}
	if err := store.SaveWoLDevice(dev1); err != nil {
		t.Fatalf("failed to save WoL device: %v", err)
	}
	if dev1.ID <= 0 {
		t.Errorf("expected positive ID after insert, got %d", dev1.ID)
	}

	// 3. Add second device
	dev2 := &WoLDevice{
		Name:        "Workstation Studio",
		MACAddress:  "11:22:33:44:55:66",
		BroadcastIP: "192.168.1.255",
		Port:        7,
	}
	if err := store.SaveWoLDevice(dev2); err != nil {
		t.Fatalf("failed to save second WoL device: %v", err)
	}

	// 4. List devices
	all, err := store.ListWoLDevices()
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 devices, got %d (err: %v)", len(all), err)
	}
	if all[0].Name != "PC Principale" || all[1].Name != "Workstation Studio" {
		t.Errorf("unexpected device names: %+v", all)
	}

	// 5. Get by ID
	fetched, err := store.GetWoLDevice(dev1.ID)
	if err != nil || fetched == nil {
		t.Fatalf("failed to fetch device by ID: %v", err)
	}
	if fetched.MACAddress != "00:D8:61:33:0E:1F" || fetched.LastWakeAt != nil {
		t.Errorf("unexpected fetched device data: %+v", fetched)
	}

	// 6. Record wake
	if err := store.RecordWoLWake(dev1.ID); err != nil {
		t.Fatalf("failed to record WoL wake: %v", err)
	}
	afterWake, _ := store.GetWoLDevice(dev1.ID)
	if afterWake.LastWakeAt == nil {
		t.Errorf("expected LastWakeAt to be set after RecordWoLWake")
	}

	// 7. Update device
	afterWake.Name = "PC Gaming Studio"
	if err := store.SaveWoLDevice(afterWake); err != nil {
		t.Fatalf("failed to update WoL device: %v", err)
	}
	updated, _ := store.GetWoLDevice(dev1.ID)
	if updated.Name != "PC Gaming Studio" {
		t.Errorf("expected updated name 'PC Gaming Studio', got %q", updated.Name)
	}

	// 8. Delete device
	if err := store.DeleteWoLDevice(dev2.ID); err != nil {
		t.Fatalf("failed to delete WoL device: %v", err)
	}
	remaining, _ := store.ListWoLDevices()
	if len(remaining) != 1 {
		t.Errorf("expected 1 remaining device, got %d", len(remaining))
	}
}

func TestMetricsHistory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test_metrics.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open store: %v", err)
	}
	defer store.Close()

	now := time.Now().Unix()

	// 1. Record sample metrics across time
	samples := []*SystemMetricRecord{
		{Timestamp: now - 3500, CPUTempC: 40.5, CPUUsagePct: 15.0, RAMUsedMB: 2000, RAMTotalMB: 8000, StorageUsedBytes: 100 * 1024 * 1024 * 1024, StorageTotalBytes: 500 * 1024 * 1024 * 1024, TopProcess: "photoprism (15.0%)"},
		{Timestamp: now - 1800, CPUTempC: 45.2, CPUUsagePct: 30.5, RAMUsedMB: 2200, RAMTotalMB: 8000, StorageUsedBytes: 100 * 1024 * 1024 * 1024, StorageTotalBytes: 500 * 1024 * 1024 * 1024, TopProcess: "immich-server (30.5%)"},
		{Timestamp: now - 60, CPUTempC: 42.0, CPUUsagePct: 10.0, RAMUsedMB: 2100, RAMTotalMB: 8000, StorageUsedBytes: 101 * 1024 * 1024 * 1024, StorageTotalBytes: 500 * 1024 * 1024 * 1024, TopProcess: "allod-panel (1.2%)"},
		{Timestamp: now - (40 * 86400), CPUTempC: 38.0, CPUUsagePct: 5.0, RAMUsedMB: 1800, RAMTotalMB: 8000, StorageUsedBytes: 90 * 1024 * 1024 * 1024, StorageTotalBytes: 500 * 1024 * 1024 * 1024}, // 40 days old
	}

	for _, s := range samples {
		if err := store.RecordSystemMetric(s); err != nil {
			t.Fatalf("failed to record metric: %v", err)
		}
	}

	// 2. Query 1h (raw points)
	h1, err := store.GetMetricsHistory("1h")
	if err != nil {
		t.Fatalf("failed to get 1h metrics: %v", err)
	}
	if len(h1) != 3 {
		t.Errorf("expected 3 samples in last 1h, got %d", len(h1))
	}
	if h1[0].TopProcess != "photoprism (15.0%)" {
		t.Errorf("expected top process photoprism (15.0%%), got %q", h1[0].TopProcess)
	}

	// 3. Query 24h (aggregated)
	h24, err := store.GetMetricsHistory("24h")
	if err != nil {
		t.Fatalf("failed to get 24h metrics: %v", err)
	}
	if len(h24) < 1 {
		t.Errorf("expected at least 1 bucket in 24h, got %d", len(h24))
	}

	// 4. Prune older than 30 days
	if err := store.PruneMetricsHistory(30); err != nil {
		t.Fatalf("failed to prune metrics: %v", err)
	}

	h30, err := store.GetMetricsHistory("30d")
	if err != nil {
		t.Fatalf("failed to get 30d metrics: %v", err)
	}
	for _, pt := range h30 {
		if pt.Timestamp < now-(31*86400) {
			t.Errorf("found sample older than 30 days after prune: %+v", pt)
		}
	}
}

func TestOpenSetsRestrictivePermissions(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "restrictive.db")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if err := store.SetMeta("k", "v"); err != nil {
		t.Fatalf("SetMeta failed: %v", err)
	}
	var journalMode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode failed: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("expected journal_mode=wal, got %q", journalMode)
	}
	var busyTimeout int
	if err := store.db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout failed: %v", err)
	}
	if busyTimeout != 5000 {
		t.Errorf("expected busy_timeout=5000, got %d", busyTimeout)
	}
	store.Close()

	// Re-open (should hit schemaReady cache and enforce 0600 on db & wal/shm if present)
	store2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer store2.Close()

	val, err := store2.GetMeta("k")
	if err != nil || val != "v" {
		t.Fatalf("expected persisted meta value 'v', got %q (err=%v)", val, err)
	}

	if runtime.GOOS != "windows" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			p := dbPath + suffix
			info, statErr := os.Stat(p)
			if statErr != nil {
				if suffix == "" {
					t.Fatalf("expected db file %s to exist: %v", p, statErr)
				}
				continue
			}
			if info.Mode().Perm() != 0600 {
				t.Errorf("expected 0600 on %s, got %04o", p, info.Mode().Perm())
			}
		}
	}
}
