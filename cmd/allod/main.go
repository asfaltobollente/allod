package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/asfaltobollente/allod/internal/backup"
	"github.com/asfaltobollente/allod/internal/cloudinit"
	"github.com/asfaltobollente/allod/internal/config"
	"github.com/asfaltobollente/allod/internal/helper"
	"github.com/asfaltobollente/allod/internal/manifest"
	"github.com/asfaltobollente/allod/internal/panel"
	"github.com/asfaltobollente/allod/internal/preflight"
	"github.com/asfaltobollente/allod/internal/quadlet"
	"github.com/asfaltobollente/allod/internal/ring"
	"github.com/asfaltobollente/allod/internal/sbom"
	"github.com/asfaltobollente/allod/internal/state"
	"github.com/asfaltobollente/allod/internal/version"
	"github.com/asfaltobollente/allod/internal/wol"
)

var (
	cfgFile          string
	stateDB          string
	ringFile         string
	removeMember     string
	acceptRisk       bool
	useSystemd       bool
	outDirOverride   string
	storageInitMode  string
	storageInitMount string
	storageInitForce bool
	wolBroadcast     string
	wolPort          int
	topLimit         int
	topSort          string
	topWatch         bool
	backupKeyForce   bool
)

var rootCmd = &cobra.Command{
	Use:   "allod",
	Short: "Allod - Orchestratore per cloud personale",
	Long:  `Allod gestisce un cloud personale basato su Podman tramite configurazioni dichiarative.`,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		if !cmd.Flags().Changed("config") {
			if _, err := os.Stat("config.yaml"); err == nil {
				cfgFile = "config.yaml"
			}
		}
	},
}

func computeCombinedHash(files map[string]string) string {
	if len(files) == 0 {
		return ""
	}
	var keys []string
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte(":"))
		h.Write([]byte(files[k]))
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileNamesList(files map[string]string) string {
	var keys []string
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func getSystemdDir() string {
	if os.Getenv("USER") == "root" {
		return "/etc/containers/systemd"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "/etc/containers/systemd"
	}
	return filepath.Join(home, ".config", "containers", "systemd")
}

// planCmd displays differential plan comparing desired config with state.db
var planCmd = &cobra.Command{
	Use:   "plan",
	Short: "Mostra il piano di configurazione differenziale rispetto a state.db",
	Run: func(cmd *cobra.Command, args []string) {
		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore caricamento config: %v\n", err)
			os.Exit(1)
		}

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura state.db: %v\n", err)
			os.Exit(1)
		}
		defer st.Close()

		appliedMods, err := st.ListModules()
		if err != nil {
			fmt.Printf("Errore lettura moduli da state.db: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Piano per il nodo %s:\n\n", cfg.Node.Name)

		processed := make(map[string]bool)

		for modName, modCfg := range cfg.Modules {
			processed[modName] = true
			manifestPath := filepath.Join("modules", modName, "module.yaml")
			if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
				fmt.Printf("  ? %s: manifest mancante, ignorato\n", modName)
				continue
			}

			m, err := manifest.LoadManifest(manifestPath)
			if err != nil {
				fmt.Printf("  ? %s: errore manifest (%v), ignorato\n", modName, err)
				continue
			}

			applied, isApplied := appliedMods[modName]

			if modCfg.Level == "off" {
				if isApplied {
					fmt.Printf("  [-] %s: OFF (attualmente applicato al livello %s -> verrà rimosso)\n", modName, applied.Level)
				} else {
					fmt.Printf("  [=] %s: OFF (invariato)\n", modName)
				}
				continue
			}

			genRes, err := quadlet.Generate(modName, m, modCfg.Level)
			if err != nil {
				fmt.Printf("  ? %s: errore generazione Quadlet: %v\n", modName, err)
				continue
			}
			curHash := computeCombinedHash(genRes.Files)
			unitList := fileNamesList(genRes.Files)

			if !isApplied {
				fmt.Printf("  [+] %s: NUOVO (Livello %s) -> genererà [%s]\n", modName, modCfg.Level, unitList)
			} else if applied.Level != modCfg.Level {
				fmt.Printf("  [~] %s: MODIFICATO (Livello %s -> %s) -> aggiornerà [%s]\n", modName, applied.Level, modCfg.Level, unitList)
			} else if applied.ContentHash != curHash {
				fmt.Printf("  [~] %s: MODIFICATO (Configurazione interna variata) -> aggiornerà [%s]\n", modName, unitList)
			} else {
				fmt.Printf("  [=] %s: INVARIATO (Livello %s) [%s]\n", modName, modCfg.Level, unitList)
			}
		}

		// Check for modules in state.db that are no longer in config.yaml
		for appliedName, appliedMod := range appliedMods {
			if !processed[appliedName] {
				fmt.Printf("  [-] %s: NON IN CONFIGURAZIONE (attualmente al livello %s -> verrà rimosso)\n", appliedName, appliedMod.Level)
			}
		}
	},
}

// applyCmd applies desired config idempotently tracking changes in state.db
var applyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Applica la configurazione e genera le unità Quadlet in modo idempotente",
	Run: func(cmd *cobra.Command, args []string) {
		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore caricamento config: %v\n", err)
			os.Exit(1)
		}

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura state.db: %v\n", err)
			os.Exit(1)
		}
		defer st.Close()

		appliedMods, err := st.ListModules()
		if err != nil {
			fmt.Printf("Errore lettura moduli da state.db: %v\n", err)
			os.Exit(1)
		}

		outDir := "out_quadlet"
		if outDirOverride != "" {
			outDir = outDirOverride
		} else if useSystemd || runtime.GOOS == "linux" {
			outDir = getSystemdDir()
		}

		if err := os.MkdirAll(outDir, 0755); err != nil {
			fmt.Printf("Errore creazione directory output (%s): %v\n", outDir, err)
			os.Exit(1)
		}

		fmt.Printf("Applicazione configurazione per il nodo %s [Destinazione: %s]...\n", cfg.Node.Name, outDir)
		applied := 0
		unchanged := 0
		removed := 0
		skipped := 0

		processed := make(map[string]bool)
		quadlet.EnsureAllodNetwork(outDir)

		for modName, modCfg := range cfg.Modules {
			processed[modName] = true
			manifestPath := filepath.Join("modules", modName, "module.yaml")
			if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
				fmt.Printf("  - %s: manifest non trovato, saltato\n", modName)
				skipped++
				continue
			}

			m, err := manifest.LoadManifest(manifestPath)
			if err != nil {
				fmt.Printf("  - %s: errore manifest: %v\n", modName, err)
				skipped++
				continue
			}

			appliedMod, isApplied := appliedMods[modName]

			if modCfg.Level == "off" {
				if modName == "network" {
					hClient := &helper.Client{}
					_, _ = hClient.Execute("network.netbird_down", nil, false)
				}
				if isApplied {
					cleanModuleUnits(outDir, modName)
					st.DeleteModule(modName)
					fmt.Printf("  - %s: OFF → rimosse unità\n", modName)
					removed++
				}
				continue
			}

			if modName == "network" {
				cleanModuleUnits(outDir, "network")
				hClient := &helper.Client{}
				_, _ = hClient.Execute("network.netbird_up", nil, false)
				_ = st.SaveModule(modName, modCfg.Level, "helper-managed")
				fmt.Printf("  ✓ %s (livello %s) [ATTIVO] → [allod-helperd netbird]\n", modName, modCfg.Level)
				applied++
				continue
			}

			genRes, err := quadlet.Generate(modName, m, modCfg.Level)
			if err != nil {
				fmt.Printf("  - %s: errore generazione: %v\n", modName, err)
				skipped++
				continue
			}

			curHash := computeCombinedHash(genRes.Files)

			// Check if already applied and all files exist on disk
			allFilesExist := true
			for fname := range genRes.Files {
				if !fileExists(filepath.Join(outDir, fname)) {
					allFilesExist = false
					break
				}
			}

			if isApplied && appliedMod.Level == modCfg.Level && appliedMod.ContentHash == curHash && allFilesExist {
				unitList := fileNamesList(genRes.Files)
				fmt.Printf("  = %s (livello %s) [INVARIATO] [%s]\n", modName, modCfg.Level, unitList)
				unchanged++
				continue
			}

			// Write all generated unit files
			var writtenFiles []string
			writeErr := false
			for fname, content := range genRes.Files {
				target := filepath.Join(outDir, fname)
				if err := os.WriteFile(target, []byte(content), 0644); err != nil {
					fmt.Printf("  - %s: errore scrittura file %s: %v\n", modName, target, err)
					writeErr = true
					break
				}
				writtenFiles = append(writtenFiles, fname)
			}

			if writeErr {
				skipped++
				continue
			}

			if err := st.SaveModule(modName, modCfg.Level, curHash); err != nil {
				fmt.Printf("  - %s: errore aggiornamento state.db: %v\n", modName, err)
				skipped++
				continue
			}

			unitList := strings.Join(writtenFiles, ", ")
			if !isApplied {
				fmt.Printf("  ✓ %s (livello %s) [CREATO] → [%s]\n", modName, modCfg.Level, unitList)
			} else {
				fmt.Printf("  ✓ %s (livello %s) [AGGIORNATO] → [%s]\n", modName, modCfg.Level, unitList)
			}
			applied++
		}

		// Handle orphaned modules in state.db
		for appliedName := range appliedMods {
			if !processed[appliedName] {
				cleanModuleUnits(outDir, appliedName)
				st.DeleteModule(appliedName)
				fmt.Printf("  - %s: NON IN CONFIG → rimosse unità\n", appliedName)
				removed++
			}
		}

		st.SetMeta("last_apply_node", cfg.Node.Name)

		fmt.Printf("\nApplicazione completata: %d create/aggiornate, %d invariate, %d rimosse", applied, unchanged, removed)
		if skipped > 0 {
			fmt.Printf(", %d saltate", skipped)
		}
		fmt.Println(".")

		if useSystemd || outDir == getSystemdDir() {
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
			fmt.Println("✓ Eseguito systemctl --user daemon-reload (unità registrate in systemd)")
			fmt.Println("  Per avviare tutti i servizi:  allod start")
			fmt.Println("  Per controllare lo stato:    allod status")
		}
	},
}

// startCmd starts module services using systemctl
var startCmd = &cobra.Command{
	Use:   "start [modulo|all]",
	Short: "Avvia i container o servizi dei moduli tramite systemd/Podman",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		target := "all"
		if len(args) > 0 {
			target = args[0]
		}

		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore config: %v\n", err)
			os.Exit(1)
		}

		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()

		if target == "all" {
			fmt.Printf("Avvio di tutti i moduli attivi per il nodo %s...\n", cfg.Node.Name)
			for modName, modCfg := range cfg.Modules {
				if modCfg.Level == "off" {
					continue
				}
				if modName == "network" {
					hClient := &helper.Client{}
					_, errUp := hClient.Execute("network.netbird_up", nil, false)
					if errUp != nil {
						fmt.Printf("  ✗ %-12s Errore avvio via helper: %v\n", modName, errUp)
					} else {
						fmt.Printf("  ✓ %-12s Avviato (NetBird Mesh)\n", modName)
					}
					continue
				}
				if modName == "ai-workspace" {
					ensureAIWorkspaceImageCLI()
				}
				_ = exec.Command("systemctl", "--user", "start", "--no-block", modName+"-postgres").Run()
				_ = exec.Command("systemctl", "--user", "start", "--no-block", modName+"-valkey").Run()
				_ = exec.Command("systemctl", "--user", "start", "--no-block", modName+"-llama-swap").Run()
				runCmd := exec.Command("systemctl", "--user", "start", "--no-block", modName)
				if err := runCmd.Run(); err != nil {
					fmt.Printf("  ✗ %-12s Errore avvio (systemd unit %s): %v\n", modName, modName, err)
				} else {
					fmt.Printf("  ✓ %-12s Avviato\n", modName)
				}
			}
		} else {
			if target == "network" {
				hClient := &helper.Client{}
				_, errUp := hClient.Execute("network.netbird_up", nil, false)
				if errUp != nil {
					fmt.Printf("✗ Errore avvio modulo 'network' via helper: %v\n", errUp)
					os.Exit(1)
				}
				fmt.Printf("✓ Modulo 'network' avviato con successo (NetBird Mesh)\n")
				return
			}
			if target == "ai-workspace" {
				ensureAIWorkspaceImageCLI()
			}
			_ = exec.Command("systemctl", "--user", "start", "--no-block", target+"-postgres").Run()
			_ = exec.Command("systemctl", "--user", "start", "--no-block", target+"-valkey").Run()
			_ = exec.Command("systemctl", "--user", "start", "--no-block", target+"-llama-swap").Run()
			runCmd := exec.Command("systemctl", "--user", "start", "--no-block", target)
			if err := runCmd.Run(); err != nil {
				fmt.Printf("✗ Errore avvio modulo '%s': %v\n", target, err)
				os.Exit(1)
			}
			fmt.Printf("✓ Modulo '%s' avviato con successo\n", target)
		}
	},
}

// ensureAIWorkspaceImageCLI builds localhost/allod-llama-swap:avx2 automatically on first start if missing.
func ensureAIWorkspaceImageCLI() {
	const imgRef = "localhost/allod-llama-swap:avx2"
	if exec.Command("podman", "image", "exists", imgRef).Run() == nil {
		return
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join("modules", "ai-workspace"),
		"/usr/local/share/allod/modules/ai-workspace",
	}
	if home != "" {
		candidates = append([]string{filepath.Join(home, "allod", "modules", "ai-workspace")}, candidates...)
	}
	var modDir string
	for _, c := range candidates {
		if fi, err := os.Stat(filepath.Join(c, "Containerfile")); err == nil && !fi.IsDir() {
			modDir = c
			break
		}
	}
	if modDir == "" {
		fmt.Println("  ⚠️  Containerfile di ai-workspace non trovato: salta build automatica")
		return
	}
	targetArch := "amd64"
	if runtime.GOARCH == "arm64" {
		targetArch = "arm64"
	}
	fmt.Printf("  🔨 Compilazione prima immagine %s (CPU %s)...\n", imgRef, targetArch)
	bCmd := exec.Command("podman", "build",
		"--build-arg", "TARGETARCH="+targetArch,
		"--tag", imgRef,
		"-f", filepath.Join(modDir, "Containerfile"),
		modDir,
	)
	bCmd.Stdout = os.Stdout
	bCmd.Stderr = os.Stderr
	if err := bCmd.Run(); err != nil {
		fmt.Printf("  ✗ Errore build %s: %v\n", imgRef, err)
	}
}

// stopCmd stops module services
var stopCmd = &cobra.Command{
	Use:   "stop [modulo|all]",
	Short: "Ferma i container o servizi dei moduli",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		target := "all"
		if len(args) > 0 {
			target = args[0]
		}

		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore config: %v\n", err)
			os.Exit(1)
		}

		if target == "all" {
			fmt.Println("Arresto di tutti i moduli...")
			for modName := range cfg.Modules {
				if modName == "network" {
					hClient := &helper.Client{}
					_, _ = hClient.Execute("network.netbird_down", nil, false)
				} else if modName == "shares" {
					hClient := &helper.Client{}
					_, _ = hClient.Execute("shares.apply", map[string]interface{}{
						"name":    "shares",
						"path":    "/mnt/allod-storage/shares",
						"enabled": false,
					}, false)
				}
				_ = quadlet.StopAndRemoveContainers(modName, false)
				fmt.Printf("  ⏹ %-12s Fermato e container rimossi\n", modName)
			}
		} else {
			if target == "network" {
				hClient := &helper.Client{}
				_, _ = hClient.Execute("network.netbird_down", nil, false)
			} else if target == "shares" {
				hClient := &helper.Client{}
				_, _ = hClient.Execute("shares.apply", map[string]interface{}{
					"name":    "shares",
					"path":    "/mnt/allod-storage/shares",
					"enabled": false,
				}, false)
			}
			_ = quadlet.StopAndRemoveContainers(target, false)
			fmt.Printf("⏹ Modulo '%s' fermato e container rimossi\n", target)
		}
	},
}

// statusCmd shows live runtime status of modules
var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Mostra lo stato di esecuzione in tempo reale dei container e servizi",
	Run: func(cmd *cobra.Command, args []string) {
		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore config: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("=== Stato Runtime del Nodo: %s ===\n\n", cfg.Node.Name)
		fmt.Printf("%-15s %-12s %-25s %s\n", "MODULO", "LIVELLO", "STATO RUNTIME", "SERVIZIO SYSTEMD")
		fmt.Println(strings.Repeat("-", 65))

		for modName, modCfg := range cfg.Modules {
			unit := modName + ".service"
			isRunning := quadlet.IsModuleRunning(modName, nil)
			out, _ := exec.Command("systemctl", "--user", "is-active", modName).Output()
			status := strings.TrimSpace(string(out))
			if status == "" {
				status = "not-found / stopped"
			}

			statusIcon := "⏹ inactive"
			if isRunning || status == "active" {
				if modCfg.Level == "off" {
					statusIcon = "⚠️ orphan (active but off)"
				} else {
					statusIcon = "🟢 active (running)"
				}
			} else if status == "failed" {
				statusIcon = "🔴 failed"
			} else if modCfg.Level == "off" {
				statusIcon = "⚪ off"
			}

			fmt.Printf("%-15s %-12s %-25s %s\n", modName, modCfg.Level, statusIcon, unit)
		}
	},
}

// topCmd shows real-time system resource metrics and top consumer processes
var topCmd = &cobra.Command{
	Use:   "top",
	Short: "Monitoraggio in tempo reale delle risorse e dei top processi",
	Long:  `Visualizza in tempo reale le risorse di sistema (CPU, RAM, Temperatura, Storage) e i processi/container con il maggior impatto.`,
	Run: func(cmd *cobra.Command, args []string) {
		runTop()
	},
}

func runTop() {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt)

	if topLimit <= 0 {
		topLimit = 10
	}
	if topSort != "mem" {
		topSort = "cpu"
	}

	renderOnce := func() {
		vitals := preflight.GetServerVitals()
		ram := preflight.GetRealRAMStats()
		totBytes, usedBytes, _ := preflight.GetDiskUsage("/mnt/allod-storage")
		procs, _ := preflight.GetTopProcesses(topLimit, topSort)

		if topWatch {
			fmt.Print("\033[H\033[2J") // Clear terminal screen
		}

		fmt.Println("================================================================================")
		fmt.Printf("⚡ ALLOD TOP - Monitoraggio Risorse & Processi (Ordinato per: %s)\n", strings.ToUpper(topSort))
		fmt.Println("================================================================================")
		fmt.Printf("CPU: %5.1f%% (%d core) | Temp: %4.1f°C | Load: %.2f %.2f %.2f | Uptime: %s\n",
			vitals.CPUUsagePercent, vitals.CPUCores, vitals.CPUTempC, vitals.LoadAvg1, vitals.LoadAvg5, vitals.LoadAvg15, vitals.UptimeFormatted)

		ramPct := 0.0
		if ram.TotalMB > 0 {
			ramPct = float64(ram.UsedMB) / float64(ram.TotalMB) * 100.0
		}
		storageUsedGB := float64(usedBytes) / (1024 * 1024 * 1024)
		storageTotGB := float64(totBytes) / (1024 * 1024 * 1024)
		fmt.Printf("RAM: %d MB / %d MB (%4.1f%%) | Storage Pool: %.1f GB / %.1f GB\n",
			ram.UsedMB, ram.TotalMB, ramPct, storageUsedGB, storageTotGB)
		fmt.Println(strings.Repeat("-", 80))
		fmt.Printf("%-7s %-22s %-16s %8s %11s %7s %6s\n", "PID", "PROCESSO", "CONTAINER", "CPU %", "RAM (MB)", "RAM %", "STATO")
		fmt.Println(strings.Repeat("-", 80))

		for _, p := range procs {
			cnt := p.Container
			if cnt == "" {
				cnt = "-"
			} else if len(cnt) > 16 {
				cnt = cnt[:15] + "…"
			}
			name := p.Name
			if len(name) > 22 {
				name = name[:21] + "…"
			}
			fmt.Printf("%-7d %-22s %-16s %7.1f%% %9d MB %6.1f%% %5s\n",
				p.PID, name, cnt, p.CPUPercent, p.MemoryMB, p.MemoryPct, p.State)
		}
		fmt.Println("================================================================================")
		if topWatch {
			fmt.Println("Aggiornamento continuo ogni 2s (Premi Ctrl+C per uscire)...")
		}
	}

	renderOnce()
	if !topWatch {
		return
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			renderOnce()
		case <-sigChan:
			fmt.Println("\nUscita da allod top.")
			return
		}
	}
}

func cleanModuleUnits(outDir, modName string) {
	_ = quadlet.StopAndRemoveContainers(modName, true)
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, modName+".") || strings.HasPrefix(name, modName+"-") {
			os.Remove(filepath.Join(outDir, name))
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// setCmd per M2
var setCmd = &cobra.Command{
	Use:   "set [modulo=livello]",
	Short: "Modifica il livello di un modulo",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		parts := strings.Split(args[0], "=")
		if len(parts) != 2 {
			fmt.Println("Formato errato. Usa: allod set <modulo>=<livello>")
			os.Exit(1)
		}
		modName, reqLevel := parts[0], parts[1]

		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore config: %v\n", err)
			os.Exit(1)
		}

		manifestPath := filepath.Join("modules", modName, "module.yaml")
		m, err := manifest.LoadManifest(manifestPath)
		if err != nil {
			fmt.Printf("Modulo '%s' non trovato.\n", modName)
			os.Exit(1)
		}

		// Validate level existence BEFORE preflight (--accept-risk cannot bypass this)
		if reqLevel != "off" {
			if _, exists := m.Levels[reqLevel]; !exists {
				available := make([]string, 0, len(m.Levels))
				for k := range m.Levels {
					available = append(available, k)
				}
				sort.Strings(available)
				fmt.Printf("✗ Livello '%s' inesistente per il modulo '%s'.\n", reqLevel, modName)
				fmt.Printf("  Livelli disponibili: %s\n", strings.Join(available, ", "))
				os.Exit(1)
			}
		}

		res := preflight.Check(cfg, modName, m, reqLevel)
		if !res.Pass {
			if acceptRisk {
				fmt.Printf("⚠️  Rischio accettato. Il sistema potrebbe diventare instabile.\n")
			} else {
				fmt.Printf("✗ Rifiutato: risorse insufficienti o dipendenze non soddisfatte\n\n")

				totalSysRAM := preflight.GetSystemRAMMB()
				fmt.Printf("  disponibile ............ %.1f GB     (%d MB fisici − riservato core)\n", float64(res.AvailMB)/1024.0, totalSysRAM)
				fmt.Printf("  impegnato .............. %.1f GB     %s\n", float64(res.Committed)/1024.0, preflight.FormatActiveMods(res.ActiveMods))
				fmt.Printf("  richiesto da %s ...... %.1f GB     %s\n\n", reqLevel, float64(res.TotalReqMB)/1024.0, res.Message)

				fmt.Println("  Il livello richiesto non può essere avviato in sicurezza.")
				fmt.Printf("  Per procedere comunque:  allod set %s=%s --accept-risk\n", modName, reqLevel)
				fmt.Printf("  Approfondimento:         allod help %s#requirements\n", modName)
				os.Exit(1)
			}
		}

		if cfg.Modules == nil {
			cfg.Modules = make(map[string]config.ModuleConfig)
		}

		modCfg := cfg.Modules[modName]
		modCfg.Level = reqLevel
		cfg.Modules[modName] = modCfg

		if err := cfg.Save(cfgFile); err != nil {
			fmt.Printf("Errore salvataggio config: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("✓ Modulo %s impostato al livello %s\n", modName, reqLevel)
	},
}

// doctorCmd per M2
var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Diagnostica dello stato del nodo",
	Run: func(cmd *cobra.Command, args []string) {
		cfg, err := config.LoadConfig(cfgFile)
		if err != nil {
			fmt.Printf("Errore caricamento config: %v\n", err)
			os.Exit(1)
		}

		issues := 0
		fmt.Println("Diagnostica di base:")

		for modName, modCfg := range cfg.Modules {
			if modCfg.Level == "off" {
				continue
			}
			manifestPath := filepath.Join("modules", modName, "module.yaml")
			m, err := manifest.LoadManifest(manifestPath)
			if err != nil {
				fmt.Printf("  [%s-01] Errore manifest: %v\n", modName, err)
				issues++
				continue
			}

			res := preflight.Check(cfg, modName, m, modCfg.Level)
			if !res.Pass {
				fmt.Printf("  [%s-02] ATTENZIONE: Il modulo sta girando fuori specifica (Out of spec).\n", modName)
				fmt.Printf("               Causa: %s\n", res.Message)
				fmt.Printf("               -> allod help %s#requirements\n", modName)
				issues++
			}
		}

		if issues == 0 {
			fmt.Println("\n✓ Tutto in regola")
		} else {
			fmt.Printf("\n✗ Trovati %d avvisi\n", issues)
		}
	},
}

// installCmd per M3
var installCmd = &cobra.Command{
	Use:   "install [hostname]",
	Short: "[SPERIMENTALE] Genera il file cloud-init per l'installazione zero-touch su Ubuntu Server",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprintln(os.Stderr, "[AVVISO] Comando sperimentale: il repository APT indicato nel template cloud-init è un segnaposto e non esiste ancora.")
		hostname := args[0]
		out, err := cloudinit.Generate(cloudinit.Config{Hostname: hostname})
		if err != nil {
			fmt.Printf("Errore generazione cloud-init: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(out)
	},
}

// initCmd initializes a new node configuration file (config.yaml)
var initCmd = &cobra.Command{
	Use:   "init [nome-nodo]",
	Short: "Inizializza una nuova configurazione locale (config.yaml)",
	Run: func(cmd *cobra.Command, args []string) {
		targetFile := "config.yaml"
		if cfgFile != "" && cfgFile != "configs/config.example.yaml" {
			targetFile = cfgFile
		}

		nodeName := "allod-node-01"
		if len(args) > 0 && args[0] != "" {
			nodeName = args[0]
		} else {
			if h, err := os.Hostname(); err == nil && h != "" {
				nodeName = "allod-" + h
			}
		}

		if _, err := os.Stat(targetFile); err == nil {
			fmt.Printf("⚠️  Il file '%s' esiste già.\nPer rigenerarlo, rimuovilo prima o modifica il nome in %s\n", targetFile, targetFile)
			return
		}

		cfg, err := config.LoadConfig("configs/config.example.yaml")
		if err != nil {
			cfg = &config.Config{
				Node: config.NodeConfig{
					Name:    nodeName,
					Channel: "stable",
				},
				Modules: map[string]config.ModuleConfig{
					"storage": {Level: "basic"},
					"shares":  {Level: "basic"},
					"photos":  {Level: "standard"},
					"backup":  {Level: "peers"},
					"watch":   {Level: "federated"},
					"network": {Level: "hybrid"},
				},
			}
		} else {
			cfg.Node.Name = nodeName
		}

		if err := cfg.Save(targetFile); err != nil {
			fmt.Printf("Errore creazione '%s': %v\n", targetFile, err)
			os.Exit(1)
		}

		fmt.Printf("✓ Inizializzata configurazione per il nodo '%s' in '%s'\n\n", nodeName, targetFile)
		fmt.Println("Prossimi passi:")
		fmt.Printf("  1. Ispeziona il piano:    ./allod plan -c %s\n", targetFile)
		fmt.Printf("  2. Applica le unità:     ./allod apply -c %s --systemd\n", targetFile)
		fmt.Printf("  3. Avvia la dashboard:   ./allod-panel\n")
	},
}

// ringCmd per M6
var ringCmd = &cobra.Command{
	Use:   "ring",
	Short: "Gestione della topologia federata del gruppo (Ring)",
}

var ringStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Mostra lo stato del gruppo (Ring) e il piazzamento delle repliche",
	Run: func(cmd *cobra.Command, args []string) {
		topo, err := ring.LoadTopology(ringFile)
		if err != nil {
			fmt.Printf("Errore caricamento topologia ring (%s): %v\n", ringFile, err)
			os.Exit(1)
		}

		fmt.Printf("=== Gruppo Allod: %s ===\n", topo.Name)
		fmt.Printf("Target Repliche Remote: %d | Nodi Membri: %d\n\n", topo.TargetReplicas, len(topo.Members))

		fmt.Println("--- Membri del Ring ---")
		var memberIDs []string
		for id := range topo.Members {
			memberIDs = append(memberIDs, id)
		}
		sort.Strings(memberIDs)

		totalQuota := 0
		for _, id := range memberIDs {
			m := topo.Members[id]
			totalQuota += m.QuotaGB
			fmt.Printf("  • %-15s [IP: %-15s] Quota: %4d GB | Datasets locali: %d\n", m.ID, m.Address, m.QuotaGB, len(m.Datasets))
		}
		fmt.Printf("  Capacità totale del gruppo: %d GB\n\n", totalQuota)

		fmt.Println("--- Assegnazione Repliche Federate ---")
		placements := topo.CalculatePlacement()

		var pKeys []string
		for k := range placements {
			pKeys = append(pKeys, k)
		}
		sort.Strings(pKeys)

		allHealthy := true
		for _, k := range pKeys {
			p := placements[k]
			critTag := ""
			if p.Critical {
				critTag = " [CRITICO]"
			}
			targets := strings.Join(p.TargetNodes, ", ")
			if len(p.TargetNodes) == 0 {
				targets = "NESSUNA"
				allHealthy = false
			}
			fmt.Printf("  • %-25s (%2d GB)%s -> Repliche su: %-30s | Stato: %s\n",
				fmt.Sprintf("%s:%s", p.OwnerNode, p.DatasetID), p.SizeGB, critTag, fmt.Sprintf("[%s]", targets), p.Status)
		}

		fmt.Println()
		if allHealthy {
			fmt.Println("✓ Stato Gruppo: OTTIMALE (Ogni dataset critico possiede 2 repliche remote distinte)")
		} else {
			fmt.Println("⚠️ Stato Gruppo: DEGRADATO (Alcuni dataset non raggiungono il target di repliche)")
		}
	},
}

var ringSimulateCmd = &cobra.Command{
	Use:   "simulate",
	Short: "Simula eventi di topologia nel gruppo (es. rimozione di un membro)",
	Run: func(cmd *cobra.Command, args []string) {
		if removeMember == "" {
			fmt.Println("Specifica un'azione di simulazione (es. --remove <membro>)")
			os.Exit(1)
		}

		topo, err := ring.LoadTopology(ringFile)
		if err != nil {
			fmt.Printf("Errore caricamento topologia ring (%s): %v\n", ringFile, err)
			os.Exit(1)
		}

		impact, err := topo.SimulateRemoval(removeMember)
		if err != nil {
			fmt.Printf("Errore simulazione: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("=== Simulazione Uscita/Guasto Membro: %s ===\n\n", removeMember)
		fmt.Printf("Stato Quorum: %s\n\n", impact.QuorumHealth)

		fmt.Println("1. Dataset Primari del nodo rimosso:")
		if len(impact.LostPrimaryDatasets) == 0 {
			fmt.Println("   Nessun dataset primario perso.")
		} else {
			for _, ds := range impact.LostPrimaryDatasets {
				fmt.Printf("   • %s (da recuperare dalle repliche sui superstiti)\n", ds)
			}
		}

		fmt.Println("\n2. Dataset del gruppo che perdono una replica:")
		if len(impact.DegradedDatasets) == 0 {
			fmt.Println("   Nessun dataset degradato.")
		} else {
			for _, ds := range impact.DegradedDatasets {
				fmt.Printf("   ⚠️ %s\n", ds)
			}
		}

		fmt.Println("\n3. Piano di Riallocazione Automatica:")
		for _, act := range impact.RebalanceActions {
			fmt.Printf("   -> %s\n", act)
		}

		fmt.Printf("\n4. Capacità Residua Superstiti: %d GB usati / %d GB totali disponibili\n",
			impact.TotalUsedRemaining, impact.TotalQuotaRemaining)
	},
}

// ringAddCmd adds a peer to the federation ring
var ringAddCmd = &cobra.Command{
	Use:   "add [node-id] [mesh-ip] [quota-gb]",
	Short: "Aggiunge un nuovo nodo peer alla federazione Ring",
	Args:  cobra.MinimumNArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		nodeID := args[0]
		meshIP := args[1]
		quotaGB := 500
		if len(args) >= 3 {
			if q, err := strconv.Atoi(args[2]); err == nil && q > 0 {
				quotaGB = q
			}
		}

		targetRing := "ring.yaml"
		if ringFile != "" && ringFile != "configs/ring.example.yaml" {
			targetRing = ringFile
		}

		topo, err := ring.LoadTopology(targetRing)
		if err != nil {
			topo = ring.NewRingTopology("allod-ring", 2)
		}

		// Also ensure local node exists in targetRing if creating or missing
		cfg, _ := config.LoadConfig("config.yaml")
		localName := "allod-node"
		if cfg != nil && cfg.Node.Name != "" {
			localName = cfg.Node.Name
		} else if h, err := os.Hostname(); err == nil && h != "" {
			localName = h
		}
		if _, hasLocal := topo.Members[localName]; !hasLocal && nodeID != localName {
			topo.AddMember(&ring.Member{
				ID:      localName,
				Address: "127.0.0.1 (Locale)",
				QuotaGB: 500,
				Datasets: []ring.Dataset{
					{ID: "photos", SizeGB: 40, Critical: true},
					{ID: "documents", SizeGB: 10, Critical: true},
				},
			})
		}

		topo.AddMember(&ring.Member{
			ID:      nodeID,
			Address: meshIP,
			QuotaGB: quotaGB,
			Datasets: []ring.Dataset{
				{ID: "photos", SizeGB: 40, Critical: true},
				{ID: "documents", SizeGB: 10, Critical: true},
			},
		})

		if err := topo.Save(targetRing); err != nil {
			fmt.Printf("Errore salvataggio ring (%s): %v\n", targetRing, err)
			os.Exit(1)
		}

		fmt.Printf("✓ Aggiunto nodo '%s' (IP: %s, Quota: %d GB) al Ring in '%s'\n", nodeID, meshIP, quotaGB, targetRing)
	},
}

// Backup CLI commands
var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Gestione e monitoraggio dei backup cifrati verso i vault remoti",
}

var backupStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Visualizza lo stato dei backup e dei repository remoti",
	Run: func(cmd *cobra.Command, args []string) {
		engine := backup.NewEngine(stateDB, cfgFile, ringFile)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		st, err := engine.GetStatus(ctx)
		if err != nil {
			fmt.Printf("Errore recupero stato backup: %v\n", err)
			os.Exit(1)
		}

		fmt.Println("======================================================")
		fmt.Println("         ALLOD SOVEREIGN BACKUP & VAULT STATUS        ")
		fmt.Println("======================================================")
		if st.RemotePeerName != "" {
			fmt.Printf("Vault Remoto:            %s (%s:%d)\n", st.RemotePeerName, st.RemoteAddress, st.RemotePort)
		} else {
			fmt.Println("Vault Remoto:            Nessun peer remoto configurato nel Ring")
		}
		fmt.Printf("Stato Sincronizzazione:  %s\n", strings.ToUpper(st.LastStatus))
		if st.IsRunning {
			fmt.Printf("Azione in corso:         %s (%s)\n", st.CurrentAction, st.CurrentProgress)
		}
		if st.LastRun != "" {
			fmt.Printf("Ultimo Backup Eseguito:  %s\n", st.LastRun)
		}
		if st.LastError != "" {
			fmt.Printf("Ultimo Errore:           %s\n", st.LastError)
		}
		fmt.Printf("Modalità Cifratura:      %s\n", st.EncryptionMode)
		fmt.Printf("Client Restic Installato:%v\n", st.HasRestic)
		fmt.Printf("Snapshot Consolidati:    %d\n", st.TotalSnapshots)
		if len(st.Snapshots) > 0 {
			fmt.Println("------------------------------------------------------")
			fmt.Println("Ultimi Snapshot sul Vault Remoto:")
			for idx, s := range st.Snapshots {
				if idx >= 5 {
					break
				}
				fmt.Printf("  • ID: %s | Data: %s | Dimensione: %s\n", s.ShortID, s.TimeFormatted, s.SizeFormatted)
			}
		}
		fmt.Println("======================================================")
	},
}

var backupRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Esegue una sincronizzazione immediata verso il vault remoto",
	Run: func(cmd *cobra.Command, args []string) {
		engine := backup.NewEngine(stateDB, cfgFile, ringFile)
		ctx := context.Background()

		fmt.Println("🚀 Avvio backup cifrato verso il vault remoto...")
		err := engine.Run(ctx, func(action, progress string) {
			fmt.Printf("\r\033[K[%s] %s", progress, action)
		})
		fmt.Println()
		if err != nil {
			fmt.Printf("\n❌ Errore durante il backup: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("✅ Backup completato con successo sul vault remoto!")
	},
}

var backupListCmd = &cobra.Command{
	Use:   "list",
	Short: "Elenca gli snapshot storici archiviati nel vault remoto",
	Run: func(cmd *cobra.Command, args []string) {
		engine := backup.NewEngine(stateDB, cfgFile, ringFile)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		st, err := engine.GetStatus(ctx)
		if err != nil {
			fmt.Printf("Errore recupero snapshot: %v\n", err)
			os.Exit(1)
		}

		if len(st.Snapshots) == 0 {
			fmt.Println("Nessuno snapshot trovato sul vault remoto.")
			return
		}

		fmt.Printf("Trovati %d snapshot immutabili su %s:\n", len(st.Snapshots), st.RemotePeerName)
		fmt.Printf("%-10s  %-20s  %-12s  %s\n", "ID", "DATA / ORA", "DIMENSIONE", "PERCORSI")
		fmt.Println(strings.Repeat("-", 70))
		for _, s := range st.Snapshots {
			pathsStr := strings.Join(s.Paths, ", ")
			if len(pathsStr) > 30 {
				pathsStr = pathsStr[:27] + "..."
			}
			fmt.Printf("%-10s  %-20s  %-12s  %s\n", s.ShortID, s.TimeFormatted, s.SizeFormatted, pathsStr)
		}
	},
}

func isValidBackupKey(k string) bool {
	if len(k) < 32 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

var backupKeyCmd = &cobra.Command{
	Use:   "key",
	Short: "Esporta o ripristina la chiave crittografica del repository restic",
}

var backupKeyShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Mostra la chiave di cifratura dei backup e le istruzioni di ripristino",
	Run: func(cmd *cobra.Command, args []string) {
		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura state.db: %v\n", err)
			os.Exit(1)
		}
		defer st.Close()

		engine := backup.NewEngine(stateDB, cfgFile, ringFile)
		key, err := engine.GetOrCreateEncryptionKey(st)
		if err != nil {
			fmt.Printf("Errore recupero chiave backup: %v\n", err)
			os.Exit(1)
		}

		cfg, _ := config.LoadConfig(cfgFile)
		vName, vAddr, vPort, vErr := engine.FindRemoteVault(cfg)
		repoURL := "rest:http://<IP-VAULT-MESH>:8000/"
		if vErr == nil && vAddr != "" {
			repoURL = backup.FormatRepoURL(vAddr, vPort)
		}

		fmt.Println("======================================================")
		fmt.Println("          ALLOD BACKUP RECOVERY KEY (RESTIC)          ")
		fmt.Println("======================================================")
		if vName != "" {
			fmt.Printf("Vault Remoto:    %s\n", vName)
		}
		fmt.Printf("Repository URL:  %s\n", repoURL)
		fmt.Printf("Chiave Restic:   %s\n", key)
		fmt.Println("------------------------------------------------------")
		fmt.Println("Conserva questa chiave fuori da questo nodo. Per ripristinare da zero:")
		fmt.Printf("  export RESTIC_PASSWORD=%q\n", key)
		fmt.Printf("  export RESTIC_REPOSITORY=%q\n", repoURL)
		fmt.Println("  restic snapshots")
		fmt.Println("======================================================")

		if err := st.SetMeta("backup_key_exported_at", time.Now().UTC().Format(time.RFC3339)); err != nil {
			fmt.Printf("⚠️ Avviso: impossibile registrare timestamp esportazione: %v\n", err)
		}
	},
}

var backupKeySetCmd = &cobra.Command{
	Use:   "set <chiave>",
	Short: "Imposta una chiave di ripristino esadecimale esistente su un nodo nuovo",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		key := strings.TrimSpace(args[0])
		if !isValidBackupKey(key) {
			fmt.Println("Errore: la chiave deve essere esadecimale (0-9, a-f) di almeno 32 caratteri.")
			os.Exit(1)
		}

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura state.db: %v\n", err)
			os.Exit(1)
		}
		defer st.Close()

		existing, _ := st.GetMeta("backup_encryption_key")
		existing = strings.TrimSpace(existing)
		if existing != "" && existing != key && !backupKeyForce {
			fmt.Println("Errore: una chiave di backup diversa è già configurata. Usa --force per sovrascriverla.")
			os.Exit(1)
		}

		if err := st.SetMeta("backup_encryption_key", key); err != nil {
			fmt.Printf("Errore salvataggio chiave backup: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("✓ Chiave di ripristino salvata in state.db.")
	},
}

// sbomCmd per M7 (Cyber Resilience Act SBOM)
var sbomCmd = &cobra.Command{
	Use:   "sbom",
	Short: "Genera la distinta base del software (Software Bill of Materials in formato CycloneDX JSON)",
	Run: func(cmd *cobra.Command, args []string) {
		doc, err := sbom.GenerateSBOM("modules")
		if err != nil {
			fmt.Printf("Errore generazione SBOM: %v\n", err)
			os.Exit(1)
		}
		jsonStr, err := doc.ToJSON()
		if err != nil {
			fmt.Printf("Errore codifica JSON: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(jsonStr)
	},
}

var storageCmd = &cobra.Command{
	Use:   "storage",
	Short: "Gestione dischi fisici, pool Btrfs RAID 1 e montaggi per il NAS",
}

var storageDisksCmd = &cobra.Command{
	Use:   "disks",
	Short: "Mostra tutti i dischi fisici rilevati e la topologia NAS (RAID 1 / Single / Witness)",
	Run: func(cmd *cobra.Command, args []string) {
		topo := preflight.DetectStorageTopology()
		fmt.Println("=== Dischi Fisici & Pool Storage Allod ===")
		fmt.Printf("Topologia Attuale: %s\n\n", topo.ModeSummary)

		if topo.SystemDisk != nil {
			sys := topo.SystemDisk
			ssdTag := "HDD"
			if sys.IsSSD {
				ssdTag = "SSD"
			}
			fmt.Printf("  • /dev/%-8s [%3d GB, %s] (Disco di Sistema OS - root '/') Modello: %s\n", sys.Name, sys.SizeGB, ssdTag, sys.Model)
		}

		if len(topo.DataDisks) > 0 {
			fmt.Println("\nDischi Dati Rilevati per il Pool NAS:")
			for i, d := range topo.DataDisks {
				ssdTag := "HDD"
				if d.IsSSD {
					ssdTag = "SSD"
				}
				fmt.Printf("  • /dev/%-8s [%3d GB, %s] (Candidato Pool NAS #%d) Modello: %s\n", d.Name, d.SizeGB, ssdTag, i+1, d.Model)
			}
		} else {
			fmt.Println("\nNessun disco secondario per NAS dedicato rilevato.")
		}

		if topo.HasWarning {
			fmt.Printf("\n⚠️ %s\n", topo.WarningMsg)
		}
	},
}

var storageInitCmd = &cobra.Command{
	Use:   "init [dischi...]",
	Short: "Inizializza un pool Btrfs (RAID 1 o Single) sui dischi specificati montandolo su /mnt/allod-storage",
	Run: func(cmd *cobra.Command, args []string) {
		topo := preflight.DetectStorageTopology()
		disks := args
		if len(disks) == 0 {
			if len(topo.DataDisks) == 0 {
				fmt.Println("Nessun disco dati secondario rilevato automaticamente. Specifica i dischi manualmente (es. allod storage init sda sdb).")
				os.Exit(1)
			}
			for _, d := range topo.DataDisks {
				disks = append(disks, d.Name)
			}
		}

		mode := storageInitMode
		if mode == "" {
			if len(disks) >= 2 {
				mode = "raid1"
			} else {
				mode = "single"
			}
		}

		mountPoint := storageInitMount
		if mountPoint == "" {
			mountPoint = "/mnt/allod-storage"
		}

		// Double confirmation if already mounted
		if topo.IsMounted && !storageInitForce {
			fmt.Printf("⚠️  ATTENZIONE CRITICA: Il pool storage su '%s' è GIÀ ESISTENTE e ATTIVO!\n", mountPoint)
			fmt.Println("   Questa operazione CANCELLERÀ e FORMATTERÀ tutti i file, database e foto presenti sui dischi.")
			fmt.Print("   Per confermare la formattazione, digita 'FORMATTA': ")

			reader := bufio.NewReader(os.Stdin)
			input, _ := reader.ReadString('\n')
			input = strings.TrimSpace(input)

			if input != "FORMATTA" {
				fmt.Println("\n❌ Operazione annullata in sicurezza. Nessun dato è stato modificato.")
				return
			}
			fmt.Println()
		}

		fmt.Printf("=== Inizializzazione Pool Storage NAS Allod ===\n")
		fmt.Printf("Dischi selezionati: %v\n", disks)
		fmt.Printf("Profilo Btrfs:      %s\n", strings.ToUpper(mode))
		fmt.Printf("Punto di mount:     %s\n\n", mountPoint)

		// Call helper daemon over socket
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		res, err := client.Execute("storage.init", map[string]interface{}{
			"disks":        disks,
			"mode":         mode,
			"mount":        mountPoint,
			"user":         os.Getenv("USER"),
			"confirm_wipe": true,
		}, false)

		if err != nil {
			client.SocketPath = "allod-helper.sock"
			res, err = client.Execute("storage.init", map[string]interface{}{
				"disks":        disks,
				"mode":         mode,
				"mount":        mountPoint,
				"user":         os.Getenv("USER"),
				"confirm_wipe": true,
			}, false)
		}

		if err != nil || !res.Ok {
			errMsg := "Errore comunicazione con allod-helperd (assicurati che sia avviato con sudo)"
			if err != nil {
				errMsg = err.Error()
			} else if res.Error != "" {
				errMsg = res.Error
			}
			fmt.Printf("❌ %s\n", errMsg)
			os.Exit(1)
		}

		fmt.Printf("✓ Pool Btrfs %s creato e montato con successo su %s!\n", strings.ToUpper(mode), mountPoint)
		fmt.Printf("✓ Subvolume permanenti creati: %s/{cloud, photos, shares, backup}\n", mountPoint)
		fmt.Println("✓ Ora i container salveranno tutti i file direttamente sui tuoi hard disk fisici.")
	},
}

var purgeForce bool

var purgeCmd = &cobra.Command{
	Use:     "purge [modulo]",
	Aliases: []string{"reset"},
	Short:   "Arresta, rimuove i container e cancella tutti i dati e le configurazioni di un modulo",
	Args:    cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		modName := args[0]
		if !manifest.IsValidModule(modName) {
			fmt.Printf("Modulo '%s' non valido o inesistente.\n", modName)
			os.Exit(1)
		}
		manifestPath := filepath.Join("modules", modName, "module.yaml")
		if _, err := os.Stat(manifestPath); err != nil && modName != "storage" {
			fmt.Printf("Modulo '%s' inesistente.\n", modName)
			os.Exit(1)
		}

		if !purgeForce {
			fmt.Printf("⚠️  ATTENZIONE CRITICA: Stai per cancellare definitivamente tutti i dati, container\n")
			fmt.Printf("   e file di configurazione per il modulo '%s'.\n", modName)
			fmt.Printf("   Questa operazione eliminerà il database e i file salvati nel pool storage!\n")
			fmt.Print("   Per confermare la cancellazione totale, digita 'CANCELLA': ")

			reader := bufio.NewReader(os.Stdin)
			input, _ := reader.ReadString('\n')
			input = strings.TrimSpace(input)

			if input != "CANCELLA" {
				fmt.Println("\n❌ Operazione annullata. Nessun dato è stato cancellato.")
				return
			}
			fmt.Println()
		}

		fmt.Printf("Purge del modulo '%s' in corso...\n", modName)

		// 1. Stop systemd services
		if modName == "network" {
			hClient := &helper.Client{}
			_, _ = hClient.Execute("network.netbird_down", nil, false)
		}
		_ = exec.Command("systemctl", "--user", "stop", modName).Run()
		_ = exec.Command("systemctl", "--user", "stop", modName+"-postgres").Run()
		_ = exec.Command("systemctl", "--user", "stop", modName+"-valkey").Run()
		_ = exec.Command("systemctl", "--user", "stop", modName+"-llama-swap").Run()
		_ = exec.Command("systemctl", "--user", "stop", modName+"-netbird").Run()

		// 2. Remove Podman containers
		_ = exec.Command("podman", "rm", "-f", "systemd-"+modName).Run()
		_ = exec.Command("podman", "rm", "-f", "systemd-"+modName+"-postgres").Run()
		_ = exec.Command("podman", "rm", "-f", "systemd-"+modName+"-valkey").Run()
		_ = exec.Command("podman", "rm", "-f", "systemd-"+modName+"-llama-swap").Run()
		_ = exec.Command("podman", "rm", "-f", "systemd-"+modName+"-netbird").Run()
		_ = exec.Command("podman", "rm", "-f", modName).Run()
		_ = exec.Command("podman", "rm", "-f", modName+"-llama-swap").Run()
		_ = exec.Command("podman", "rm", "-f", modName+"-netbird").Run()

		// 3. Reset failed state
		_ = exec.Command("systemctl", "--user", "reset-failed").Run()

		// 4. Remove generated Quadlet units
		home, _ := os.UserHomeDir()
		if home != "" {
			quadDir := filepath.Join(home, ".config", "containers", "systemd")
			_ = os.Remove(filepath.Join(quadDir, modName+".container"))
			_ = os.Remove(filepath.Join(quadDir, modName+"-postgres.container"))
			_ = os.Remove(filepath.Join(quadDir, modName+"-valkey.container"))
			_ = os.Remove(filepath.Join(quadDir, modName+"-llama-swap.container"))
			_ = os.Remove(filepath.Join(quadDir, modName+"-internal.network"))
			_ = os.Remove(filepath.Join(quadDir, modName+"-netbird.container"))
			_ = os.Remove(filepath.Join(quadDir, modName+".service"))
		}

		// 5. Clean state.db entry
		if st, err := state.Open(stateDB); err == nil {
			st.DeleteModule(modName)
			st.Close()
		}

		// 6. Clean and re-initialize storage folder
		baseDir := quadlet.StorageBaseDir()
		modStorage := filepath.Join(baseDir, modName)
		_ = exec.Command("podman", "unshare", "rm", "-rf", modStorage).Run()
		_ = os.RemoveAll(modStorage)
		quadlet.EnsureStorageDirectories(modName)

		// 7. Daemon reload
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()

		fmt.Printf("✓ Modulo '%s' cancellato e ripristinato con successo.\n", modName)
		fmt.Printf("✓ Cartelle ricreate pulite su: %s\n", modStorage)
		fmt.Println("✓ Ora puoi riavviare o reinstallare il modulo con: allod start " + modName)
	},
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Mostra la versione corrente di Allod",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("allod version %s\n", version.Get())
	},
}

var adminPasswordCmd = &cobra.Command{
	Use:   "admin-password",
	Short: "Gestione credenziali dell'amministratore",
}

var adminPasswordResetCmd = &cobra.Command{
	Use:   "reset [nuova-password]",
	Short: "Reimposta la password dell'amministratore del pannello web",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		var newPass string
		if len(args) == 1 {
			newPass = strings.TrimSpace(args[0])
		} else {
			fmt.Print("Inserisci la nuova password per l'amministratore (min. 6 caratteri): ")
			reader := bufio.NewReader(os.Stdin)
			line, err := reader.ReadString('\n')
			if err != nil {
				fmt.Printf("Errore lettura input: %v\n", err)
				os.Exit(1)
			}
			newPass = strings.TrimSpace(line)
		}

		if len(newPass) < 12 {
			fmt.Println("Errore: la password deve contenere almeno 12 caratteri.")
			os.Exit(1)
		}

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura database (%s): %v\n", stateDB, err)
			os.Exit(1)
		}
		defer st.Close()

		salt, err := panel.GenerateSalt()
		if err != nil {
			fmt.Printf("Errore generazione salt crittografico: %v\n", err)
			os.Exit(1)
		}
		hash := panel.HashPassword(newPass, salt)
		saltHex := hex.EncodeToString(salt)

		if err := st.SetAdminAuth(hash, saltHex); err != nil {
			fmt.Printf("Errore salvataggio credenziali: %v\n", err)
			os.Exit(1)
		}

		// Invalidate existing admin sessions
		_ = st.DeleteSessionsForUser("admin", "admin")

		fmt.Println("✓ Password amministratore reimpostata con successo!")
		fmt.Println("✓ Tutte le sessioni admin precedenti sono state invalidate.")
		fmt.Println("✓ Ora puoi accedere su http://<server-ip>:8080/login con la nuova password.")
	},
}

var wolCmd = &cobra.Command{
	Use:   "wol",
	Short: "Gestione e invio comandi Wake-on-LAN per computer di rete",
}

var wolWakeCmd = &cobra.Command{
	Use:   "wake <nome-o-mac>",
	Short: "Invia un Magic Packet WoL per accendere un computer salvato o tramite MAC address",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		target := strings.TrimSpace(args[0])

		var macToWake string
		var bcastIP = wolBroadcast
		var port = wolPort
		var devID int64
		var devName string

		// Check if it's a direct MAC address
		if _, err := wol.ParseMAC(target); err == nil {
			macToWake = target
		} else {
			// Search in state.db
			st, err := state.Open(stateDB)
			if err != nil {
				fmt.Printf("Errore apertura database (%s): %v\n", stateDB, err)
				os.Exit(1)
			}
			defer st.Close()

			devices, err := st.ListWoLDevices()
			if err != nil {
				fmt.Printf("Errore lettura dispositivi WoL: %v\n", err)
				os.Exit(1)
			}

			var found *state.WoLDevice
			for _, d := range devices {
				if strings.EqualFold(d.Name, target) || strconv.FormatInt(d.ID, 10) == target {
					dev := d
					found = &dev
					break
				}
			}

			if found == nil {
				fmt.Printf("❌ Dispositivo '%s' non trovato tra i dispositivi salvati e non è un MAC address valido.\n", target)
				fmt.Println("   Usa 'allod wol list' per vedere i dispositivi salvati o specifica un MAC valido (es. 00:11:22:33:44:55).")
				os.Exit(1)
			}

			macToWake = found.MACAddress
			if cmd.Flags().Changed("broadcast") {
				bcastIP = wolBroadcast
			} else if found.BroadcastIP != "" {
				bcastIP = found.BroadcastIP
			}
			if cmd.Flags().Changed("port") {
				port = wolPort
			} else if found.Port > 0 {
				port = found.Port
			}
			devID = found.ID
			devName = found.Name
		}

		res, err := wol.Send(macToWake, bcastIP, port)
		if err != nil {
			fmt.Printf("❌ Errore durante l'invio del pacchetto WoL: %v\n", err)
			os.Exit(1)
		}

		// If matched a DB device, record wake
		if devID > 0 {
			if st, err := state.Open(stateDB); err == nil {
				_ = st.RecordWoLWake(devID)
				st.Close()
			}
		}

		if devName != "" {
			fmt.Printf("⚡ Magic packet inviato con successo a '%s' [%s] (%s:%d)\n", devName, res.MACAddress, res.BroadcastIP, res.Port)
		} else {
			fmt.Printf("⚡ Magic packet inviato con successo a [%s] (%s:%d)\n", res.MACAddress, res.BroadcastIP, res.Port)
		}

		if len(res.Interfaces) > 0 {
			fmt.Printf("   Interfacce di rete broadcast raggiunte (%d):\n", len(res.Interfaces))
			for _, iface := range res.Interfaces {
				fmt.Printf("     • %s\n", iface)
			}
		}
	},
}

var wolListCmd = &cobra.Command{
	Use:   "list",
	Short: "Elenca i dispositivi Wake-on-LAN salvati",
	Run: func(cmd *cobra.Command, args []string) {
		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura database (%s): %v\n", stateDB, err)
			os.Exit(1)
		}
		defer st.Close()

		devices, err := st.ListWoLDevices()
		if err != nil {
			fmt.Printf("Errore lettura dispositivi WoL: %v\n", err)
			os.Exit(1)
		}

		if len(devices) == 0 {
			fmt.Println("Nessun dispositivo Wake-on-LAN salvato.")
			fmt.Println("Aggiungi il tuo primo computer con: allod wol add <nome> <mac>")
			return
		}

		fmt.Printf("%-4s  %-20s  %-18s  %-18s  %-6s  %-20s\n", "ID", "NOME", "MAC ADDRESS", "BROADCAST", "PORTA", "ULTIMA ACCENSIONE")
		fmt.Println(strings.Repeat("-", 94))
		for _, d := range devices {
			lastWake := "Mai"
			if d.LastWakeAt != nil {
				lastWake = d.LastWakeAt.Local().Format("2006-01-02 15:04:05")
			}
			fmt.Printf("%-4d  %-20s  %-18s  %-18s  %-6d  %-20s\n", d.ID, d.Name, d.MACAddress, d.BroadcastIP, d.Port, lastWake)
		}
	},
}

var wolAddCmd = &cobra.Command{
	Use:   "add <nome> <mac>",
	Short: "Aggiunge o aggiorna un dispositivo Wake-on-LAN",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		name := strings.TrimSpace(args[0])
		macStr := strings.TrimSpace(args[1])

		normMAC, err := wol.ParseMAC(macStr)
		if err != nil {
			fmt.Printf("❌ Indirizzo MAC non valido '%s': %v\n", macStr, err)
			os.Exit(1)
		}

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura database (%s): %v\n", stateDB, err)
			os.Exit(1)
		}
		defer st.Close()

		dev := state.WoLDevice{
			Name:        name,
			MACAddress:  normMAC.String(),
			BroadcastIP: wolBroadcast,
			Port:        wolPort,
		}

		if err := st.SaveWoLDevice(&dev); err != nil {
			fmt.Printf("❌ Errore salvataggio dispositivo: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("✓ Dispositivo '%s' [%s] salvato con successo (ID: %d)!\n", dev.Name, dev.MACAddress, dev.ID)
		fmt.Printf("  Puoi accenderlo in qualsiasi momento con: allod wol wake \"%s\"\n", dev.Name)
	},
}

var wolDeleteCmd = &cobra.Command{
	Use:     "delete <id-o-nome>",
	Aliases: []string{"remove", "rm"},
	Short:   "Elimina un dispositivo Wake-on-LAN salvato",
	Args:    cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		target := strings.TrimSpace(args[0])

		st, err := state.Open(stateDB)
		if err != nil {
			fmt.Printf("Errore apertura database (%s): %v\n", stateDB, err)
			os.Exit(1)
		}
		defer st.Close()

		var idToDelete int64
		if id, err := strconv.ParseInt(target, 10, 64); err == nil {
			idToDelete = id
		} else {
			devices, err := st.ListWoLDevices()
			if err != nil {
				fmt.Printf("Errore lettura dispositivi: %v\n", err)
				os.Exit(1)
			}
			for _, d := range devices {
				if strings.EqualFold(d.Name, target) {
					idToDelete = d.ID
					break
				}
			}
		}

		if idToDelete <= 0 {
			fmt.Printf("❌ Dispositivo '%s' non trovato.\n", target)
			os.Exit(1)
		}

		if err := st.DeleteWoLDevice(idToDelete); err != nil {
			fmt.Printf("❌ Errore eliminazione: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("✓ Dispositivo con ID %d rimosso con successo.\n", idToDelete)
	},
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&cfgFile, "config", "c", "configs/config.example.yaml", "file di configurazione")
	rootCmd.PersistentFlags().StringVar(&stateDB, "state-db", "state.db", "percorso file state.db")
	rootCmd.PersistentFlags().StringVar(&ringFile, "ring", "configs/ring.example.yaml", "percorso file topologia ring")
	setCmd.Flags().BoolVar(&acceptRisk, "accept-risk", false, "Ignora i requisiti hardware")

	applyCmd.Flags().BoolVar(&useSystemd, "systemd", false, "Genera direttamente nella cartella Quadlet di sistema Ubuntu")
	applyCmd.Flags().StringVar(&outDirOverride, "out-dir", "", "Percorso personalizzato per i file Quadlet generati")

	purgeCmd.Flags().BoolVarP(&purgeForce, "force", "f", false, "Forza l'eliminazione senza prompt interattivo di sicurezza")

	ringSimulateCmd.Flags().StringVar(&removeMember, "remove", "", "ID del membro da simulare la rimozione")

	storageInitCmd.Flags().StringVar(&storageInitMode, "mode", "", "Profilo Btrfs (raid1 oppure single)")
	storageInitCmd.Flags().StringVar(&storageInitMount, "mount", "/mnt/allod-storage", "Punto di montaggio del pool NAS")
	storageInitCmd.Flags().BoolVarP(&storageInitForce, "force", "f", false, "Forza la formattazione senza prompt interattivo di sicurezza")

	storageCmd.AddCommand(storageDisksCmd)
	storageCmd.AddCommand(storageInitCmd)

	ringCmd.AddCommand(ringStatusCmd)
	ringCmd.AddCommand(ringSimulateCmd)
	ringCmd.AddCommand(ringAddCmd)

	adminPasswordCmd.AddCommand(adminPasswordResetCmd)
	rootCmd.AddCommand(adminPasswordCmd)

	wolWakeCmd.Flags().StringVar(&wolBroadcast, "broadcast", "255.255.255.255", "Indirizzo IP broadcast di destinazione")
	wolWakeCmd.Flags().IntVar(&wolPort, "port", 9, "Porta UDP per il Magic Packet")

	wolAddCmd.Flags().StringVar(&wolBroadcast, "broadcast", "255.255.255.255", "Indirizzo IP broadcast di destinazione")
	wolAddCmd.Flags().IntVar(&wolPort, "port", 9, "Porta UDP per il Magic Packet")

	wolCmd.AddCommand(wolWakeCmd)
	wolCmd.AddCommand(wolListCmd)
	wolCmd.AddCommand(wolAddCmd)
	wolCmd.AddCommand(wolDeleteCmd)
	rootCmd.AddCommand(wolCmd)

	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(planCmd)
	rootCmd.AddCommand(applyCmd)
	rootCmd.AddCommand(startCmd)
	rootCmd.AddCommand(stopCmd)
	rootCmd.AddCommand(purgeCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(setCmd)
	topCmd.Flags().IntVarP(&topLimit, "limit", "n", 10, "Numero massimo di processi da visualizzare")
	topCmd.Flags().StringVarP(&topSort, "sort", "s", "cpu", "Criterio di ordinamento: 'cpu' oppure 'mem'")
	topCmd.Flags().BoolVarP(&topWatch, "watch", "w", false, "Modalità continua con aggiornamento ogni 2 secondi")
	rootCmd.AddCommand(topCmd)

	backupKeySetCmd.Flags().BoolVar(&backupKeyForce, "force", false, "Sovrascrive una chiave di ripristino già presente")
	backupKeyCmd.AddCommand(backupKeyShowCmd, backupKeySetCmd)
	backupCmd.AddCommand(backupStatusCmd)
	backupCmd.AddCommand(backupRunCmd)
	backupCmd.AddCommand(backupListCmd)
	backupCmd.AddCommand(backupKeyCmd)
	rootCmd.AddCommand(backupCmd)

	rootCmd.AddCommand(doctorCmd)
	rootCmd.AddCommand(storageCmd)
	rootCmd.AddCommand(installCmd)
	rootCmd.AddCommand(ringCmd)
	rootCmd.AddCommand(sbomCmd)
	rootCmd.AddCommand(versionCmd)
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
