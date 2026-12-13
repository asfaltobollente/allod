# AI Workspace (`llama-swap` + Open WebUI)

Workspace AI locale leggero con chat LLM/SLM e generazione immagini CPU-friendly progettato per server da 8 GB RAM senza GPU dedicata.

## Caratteristiche Principali
* **Caricamento On-Demand**: Nessun modello resta in RAM 24/7; il modello viene caricato solo alla richiesta e scaricato automaticamente dopo **180 secondi** di inattività (`globalTTL: 180`).
* **Massimo 1 Modello Attivo**: Hot-swap esclusivo tra SLM (`gemma-3-1b-q4`), LLM (`qwen3-4b-q4`) e immagini (`sd-turbo`), con limiti cgroup systemd per proteggere gli altri servizi Allod.
* **Open WebUI Leggera**: Embedding e Whisper locali disabilitati all'avvio; collegata a `llama-swap` tramite rete Podman interna dedicata (`ai-workspace-internal`).

## Avvio Rapido
1. Compila l'immagine CPU AVX2 dalla cartella del repository Allod:
   `./modules/ai-workspace/scripts/build-image.sh`
2. Scarica i modelli GGUF consigliati in `/mnt/allod-storage/ai-workspace/models`:
   `./modules/ai-workspace/scripts/fetch-models.sh --all`
3. Apri Open WebUI su `https://<server>:3000`.
