package helper

import "fmt"

// BuildAIWorkspaceEnv generates the lightweight Open WebUI environment file
// wired to the internal ai-workspace-llama-swap backend without local embedding/STT startup overhead.
func BuildAIWorkspaceEnv(secretHex string) string {
	return fmt.Sprintf(`# Allod AI Workspace (Open WebUI) Configuration
WEBUI_SECRET_KEY=%s
OPENAI_API_BASE_URL=http://ai-workspace-llama-swap:8080/v1
OPENAI_API_KEY=sk-local-allod
ENABLE_OLLAMA_API=false
ENABLE_IMAGE_GENERATION=true
IMAGE_GENERATION_ENGINE=openai
IMAGES_OPENAI_API_BASE_URL=http://ai-workspace-llama-swap:8080/v1
IMAGES_OPENAI_API_KEY=sk-local-allod
RAG_EMBEDDING_ENGINE=openai
RAG_OPENAI_API_BASE_URL=http://ai-workspace-llama-swap:8080/v1
RAG_OPENAI_API_KEY=sk-local-allod
AUDIO_STT_ENGINE=web
ENABLE_PERSISTENT_CONFIG=false
DATABASE_POOL_SIZE=8
DATABASE_SQLITE_PRAGMA_CACHE_SIZE=-2000
`, secretHex)
}

// DefaultAIWorkspaceConfigYAML returns the default llama-swap configuration for CPU AVX2 8 GB hosts.
func DefaultAIWorkspaceConfigYAML() string {
	return `# llama-swap configuration for Allod AI Workspace
# Target hardware: Intel i3-4130 (Haswell AVX2, 2C/4T, CPU-only) with 8 GB server RAM.
# On-demand model loading: idle models unload after 180s and at most 1 model stays active.

healthCheckTimeout: 180
startPort: 10001
logLevel: info
globalTTL: 180
unloadTimeout: 10

groups:
  "ai-workspace-exclusive":
    swap: true
    exclusive: true
    members:
      - "gemma-3-1b-q4"
      - "ministral-3b-q4"
      - "qwen3-4b-q4"
      - "sd-turbo"

models:
  # Fast SLM preset (~806 MB GGUF, ~1.6-2.0 GB RAM at ctx 4096)
  "gemma-3-1b-q4":
    ttl: 180
    cmd: >
      llama-server
      --host 127.0.0.1
      --port ${PORT}
      --model /models/gemma-3-1b-it-Q4_K_M.gguf
      --ctx-size 4096
      --threads 3
      --threads-batch 4

  # Balanced LLM preset (~2.5 GB GGUF, ~3.4-3.8 GB RAM at ctx 4096)
  "qwen3-4b-q4":
    ttl: 180
    cmd: >
      llama-server
      --host 127.0.0.1
      --port ${PORT}
      --model /models/Qwen3-4B-Q4_K_M.gguf
      --ctx-size 4096
      --threads 3
      --threads-batch 4

  # European LLM preset - Mistral AI (~2.1 GB GGUF, ~2.8-3.2 GB RAM at ctx 4096)
  "ministral-3b-q4":
    ttl: 180
    cmd: >
      llama-server
      --host 127.0.0.1
      --port ${PORT}
      --model /models/Ministral-3-3B-Instruct-2512-Q4_K_M.gguf
      --ctx-size 4096
      --threads 3
      --threads-batch 4

  # CPU-friendly distilled image generation (~1.85 GB GGUF, 4 steps at 512x512)
  "sd-turbo":
    ttl: 180
    checkEndpoint: /
    cmd: >
      sd-server
      --listen-ip 127.0.0.1
      --listen-port ${PORT}
      -m /models/sd_turbo_q4_0.gguf
      --steps 4
      --cfg-scale 1.0
      --sampling-method euler_a
      -W 512
      -H 512
      --threads 3
`
}
