# AI Workspace (`llama-swap` + Open WebUI)

Lightweight local AI chat & CPU-friendly image generation workspace built for 8 GB RAM servers without dedicated GPUs.

## Key Features
* **On-Demand Model Loading**: No GGUF models stay resident in RAM 24/7; models load on first chat/image request and auto-unload after **180 seconds** of inactivity (`globalTTL: 180`).
* **Strict Mutual Exclusion**: At most **1 model** (SLM, LLM, or `sd-turbo`) is loaded at any time, protecting other Allod services from OOM.
* **Lightweight Open WebUI**: Local SentenceTransformers/Whisper startup loading disabled; wired to `ai-workspace-llama-swap` on an isolated internal Podman network (`ai-workspace-internal`).

## Setup Steps
1. Build the CPU AVX2 image once from the Allod repo:
   `./modules/ai-workspace/scripts/build-image.sh`
2. Fetch recommended GGUF models into `/mnt/allod-storage/ai-workspace/models`:
   `./modules/ai-workspace/scripts/fetch-models.sh --all`
3. Access Open WebUI at `https://<server>:3000`.
