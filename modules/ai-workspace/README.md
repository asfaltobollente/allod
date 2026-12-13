# Allod AI Workspace (`ai-workspace`)

Modulo self-hosted basato su **llama-swap** (`llama.cpp` + `stable-diffusion.cpp`) e **Open WebUI**, progettato per **Podman rootless tramite Quadlet systemd** su Ubuntu Server con hardware CPU-only (Intel Haswell i3-4130 AVX2, 2C/4T, 8 GB RAM totale).

È affiancabile o sostitutivo rispetto a `odysseus` (nessun conflitto di porte o volumi: usa la porta TLS `3000` -> interna `127.0.0.1:13000:8080`).

---

## Architettura

- **`ai-workspace-internal.network`** (`NetworkName=ai-workspace-internal`, `Internal=true`): rete Podman isolata senza accesso internet verso l'esterno.
- **`ai-workspace-llama-swap`** (`localhost/allod-llama-swap:avx2`):
  - Collegato esclusivamente a `ai-workspace-internal.network` (nessuna porta pubblica esposta sull'host).
  - Compila in un'unica immagine minimale Debian (`Containerfile`) `llama-swap` (con dashboard `/ui`), `llama-server` (`llama.cpp`) e `sd-server` (`stable-diffusion.cpp`) con flag CPU Haswell AVX2-safe (`-DGGML_AVX=ON -DGGML_AVX2=ON -DGGML_FMA=ON -DGGML_F16C=ON -DGGML_AVX512=OFF`).
  - Carica i modelli solo **on-demand** alla prima richiesta chat/immagine e li scarica automaticamente dopo **180 secondi** di inattività (`globalTTL: 180`), mantenendo **al massimo 1 modello attivo** tramite gruppo esclusivo (`swap: true`, `exclusive: true`).
  - Limiti systemd `[Service]`: `MemoryHigh=4.5G`, `MemoryMax=5.5G`.
- **`ai-workspace`** (`ghcr.io/open-webui/open-webui:main`):
  - Collegato sia a `allod` (reverse proxy TLS su `https://<host>:3000`) sia a `ai-workspace-internal.network` (`http://ai-workspace-llama-swap:8080/v1`).
  - Configurato in modalità leggera: Ollama disabilitato (`ENABLE_OLLAMA_API=false`), RAG embedding via endpoint OpenAI (`RAG_EMBEDDING_ENGINE=openai`) per evitare il caricamento di `SentenceTransformers` all'avvio, `AUDIO_STT_ENGINE=web`, generazione immagini attiva su `IMAGE_GENERATION_ENGINE=openai` verso `llama-swap`.
  - Limiti systemd `[Service]`: `MemoryHigh=800M`, `MemoryMax=1.2G`.

---

## Requisiti RAM stimati (a riposo vs sotto carico)

Valori indicativi su server **Ubuntu 24.04 x86_64 (8 GB RAM)** con gli altri moduli Allod attivi:

| Stato | `ai-workspace` (Open WebUI) | `ai-workspace-llama-swap` | Totale modulo | Note |
| :--- | :--- | :--- | :--- | :--- |
| **A riposo (idle > 180s)** | ~280 – 450 MB | ~20 – 40 MB | **~320 – 500 MB** | Nessun modello GGUF in RAM |
| **Chat SLM (`gemma-3-1b-q4`)** | ~350 – 500 MB | ~1.5 – 2.0 GB | **~1.9 – 2.5 GB** | Risposta rapida su CPU 2C/4T (`--ctx-size 4096`) |
| **Chat EU (`ministral-3b-q4`)** | ~350 – 500 MB | ~2.8 – 3.2 GB | **~3.2 – 3.7 GB** | Modello europeo Mistral AI 3B |
| **Chat LLM (`qwen3-4b-q4`)** | ~350 – 500 MB | ~3.2 – 3.8 GB | **~3.6 – 4.3 GB** | Bilanciato qualità/RAM |
| **Immagini (`sd-turbo`, 512x512, 4 step)** | ~350 – 500 MB | ~3.8 – 4.5 GB | **~4.2 – 5.0 GB** | Hot-swap automatico: scarica prima l'eventuale LLM |

---

## Installazione rapida

1. **Costruisci l'immagine CPU AVX2 di `llama-swap` + `llama-server` + `sd-server`** (una volta sola o per aggiornare i binari C++):
   ```bash
   chmod +x modules/ai-workspace/scripts/build-image.sh modules/ai-workspace/scripts/fetch-models.sh
   ./modules/ai-workspace/scripts/build-image.sh
   ```

2. **Abilita il modulo** dal pannello Allod (`ai-workspace` -> `standard`) oppure da CLI (`allod apply`), poi scarica i modelli GGUF consigliati:
   ```bash
   ./modules/ai-workspace/scripts/fetch-models.sh --all
   # Oppure selettivamente: --slm | --llm | --sd
   ```

3. Apri **`https://<ip-o-hostname-server>:3000`** dal browser (accesso protetto dal TLS Gateway di Allod).

---

## Aggiungere nuovi modelli GGUF in `config.yaml`

Il file di configurazione live si trova in `/mnt/allod-storage/ai-workspace/config/config.yaml` (oppure `~/.local/share/allod/storage/ai-workspace/config/config.yaml` senza pool NAS). `llama-swap` è avviato con `--watch-config`, quindi le modifiche vengono ricaricate automaticamente.

1. Copia o scarica il nuovo `.gguf` dentro `/mnt/allod-storage/ai-workspace/models/`.
2. Aggiungi l'ID del modello dentro `groups.ai-workspace-exclusive.members` (per garantire che resti **un solo modello attivo alla volta**!) e definiscilo sotto `models:`:

```yaml
groups:
  "ai-workspace-exclusive":
    swap: true
    exclusive: true
    members:
      - "gemma-3-1b-q4"
      - "ministral-3b-q4"
      - "qwen3-4b-q4"
      - "sd-turbo"
      - "nuovo-modello-q4"

models:
  "nuovo-modello-q4":
    ttl: 180
    cmd: >
      llama-server
      --host 127.0.0.1
      --port ${PORT}
      --model /models/nome-file.gguf
      --ctx-size 4096
      --threads 3
      --threads-batch 4
```

Per un modello immagine `stable-diffusion.cpp`, usa `checkEndpoint: /` e `sd-server --listen-ip 127.0.0.1 --listen-port ${PORT} -m /models/modello-sd.gguf ... --threads 3`.

---

## Verifica log Quadlet e rilascio RAM dopo `ttl: 180`

1. **Controlla i log dei due container:**
   ```bash
   journalctl --user -u ai-workspace-llama-swap -u ai-workspace -f
   ```
   Alla prima richiesta verso un modello vedrai l'avvio di `llama-server` o `sd-server`; dopo **180 secondi** di inattività `llama-swap` loggherà lo shutdown del processo upstream (`unloading model ...`).

2. **Verifica in tempo reale che la RAM venga liberata:**
   ```bash
   # Consumo RAM istantaneo dei due container e memoria di sistema
   podman stats --no-stream ai-workspace ai-workspace-llama-swap
   free -h

   # Controllo stato cgroup systemd (Memory Current/Peak)
   systemctl --user status ai-workspace-llama-swap ai-workspace --no-pager
   ```

3. **Accesso opzionale alla dashboard `/ui` di `llama-swap` (solo debug locale):**
   Decommenta `# PublishPort=127.0.0.1:8090:8080` in `~/.config/containers/systemd/ai-workspace-llama-swap.container`, poi esegui:
   ```bash
   systemctl --user daemon-reload && systemctl --user restart ai-workspace-llama-swap
   # Apri tunnel SSH: ssh -L 8090:127.0.0.1:8090 utente@server -> http://127.0.0.1:8090/ui
   ```
