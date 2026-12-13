#!/usr/bin/env bash
set -euo pipefail

# Helper script for downloading recommended CPU-friendly GGUF models for Allod ai-workspace.
# Usage:
#   ./fetch-models.sh [--all | --slm | --llm | --sd] [--dir /path/to/models]

DEFAULT_DIR="/mnt/allod-storage/ai-workspace/models"
if [[ ! -d "/mnt/allod-storage" ]]; then
  DEFAULT_DIR="${HOME}/.local/share/allod/storage/ai-workspace/models"
fi
MODELS_DIR="${ALLOD_AI_MODELS_DIR:-${DEFAULT_DIR}}"

DO_SLM=0
DO_LLM=0
DO_EU=0
DO_SD=0

if [[ $# -eq 0 ]]; then
  DO_SLM=1
  DO_LLM=1
  DO_EU=1
  DO_SD=1
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    --all)
      DO_SLM=1; DO_LLM=1; DO_EU=1; DO_SD=1; shift ;;
    --slm)
      DO_SLM=1; shift ;;
    --llm)
      DO_LLM=1; shift ;;
    --eu|--ministral)
      DO_EU=1; shift ;;
    --sd)
      DO_SD=1; shift ;;
    --dir)
      MODELS_DIR="${2:-}"; shift 2 ;;
    -h|--help)
      cat <<'EOF'
Allod AI Workspace - Download Modelli GGUF (CPU AVX2 / 8 GB RAM)

Opzioni:
  --all         Scarica tutti i preset consigliati (default se omesso)
  --slm         Scarica gemma-3-1b-it-Q4_K_M.gguf (~806 MB, veloce)
  --eu          Scarica Ministral-3-3B-Instruct-2512-Q4_K_M.gguf (~2.1 GB, europeo Mistral AI)
  --llm         Scarica Qwen3-4B-Q4_K_M.gguf (~2.5 GB, bilanciato)
  --sd          Scarica sd_turbo_q4_0.gguf (~1.85 GB, immagini 4 step)
  --dir PATH    Cartella destinazione (default: /mnt/allod-storage/ai-workspace/models)
EOF
      exit 0 ;;
    *)
      echo "Argomento sconosciuto: $1 (usa --help)" >&2
      exit 1 ;;
  esac
done

mkdir -p "${MODELS_DIR}" 2>/dev/null || true
if [[ ! -w "${MODELS_DIR}" ]] && command -v podman >/dev/null 2>&1; then
  echo "==> ${MODELS_DIR} gestita da subuid Podman: eseguo in podman unshare..."
  exec podman unshare "$0" \
    $([[ "${DO_SLM}" -eq 1 ]] && echo "--slm") \
    $([[ "${DO_EU}" -eq 1 ]] && echo "--eu") \
    $([[ "${DO_LLM}" -eq 1 ]] && echo "--llm") \
    $([[ "${DO_SD}" -eq 1 ]] && echo "--sd") \
    --dir "${MODELS_DIR}"
fi

download_hf_file() {
  local repo="$1"
  local file="$2"
  local dest="${MODELS_DIR}/${file}"
  local url="https://huggingface.co/${repo}/resolve/main/${file}"

  echo "==> Scaricamento ${file} da ${repo}..."
  if command -v hf >/dev/null 2>&1; then
    hf download "${repo}" "${file}" --local-dir "${MODELS_DIR}"
  elif command -v huggingface-cli >/dev/null 2>&1; then
    huggingface-cli download "${repo}" "${file}" --local-dir "${MODELS_DIR}"
  elif command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --continue-at - -o "${dest}.part" "${url}"
    mv -f "${dest}.part" "${dest}"
  else
    echo "Errore: installa curl oppure hf/huggingface-cli." >&2
    exit 1
  fi
  chmod 0644 "${dest}" 2>/dev/null || true
  echo "    OK -> ${dest}"
}

if [[ "${DO_SLM}" -eq 1 ]]; then
  download_hf_file "ggml-org/gemma-3-1b-it-GGUF" "gemma-3-1b-it-Q4_K_M.gguf"
fi

if [[ "${DO_EU}" -eq 1 ]]; then
  download_hf_file "mistralai/Ministral-3-3B-Instruct-2512-GGUF" "Ministral-3-3B-Instruct-2512-Q4_K_M.gguf"
fi

if [[ "${DO_LLM}" -eq 1 ]]; then
  download_hf_file "unsloth/Qwen3-4B-GGUF" "Qwen3-4B-Q4_K_M.gguf"
fi

if [[ "${DO_SD}" -eq 1 ]]; then
  download_hf_file "samoudi/sd-turbo-gguf" "sd_turbo_q4_0.gguf"
fi

echo "==> Modelli pronti in ${MODELS_DIR}:"
ls -lh "${MODELS_DIR}"/*.gguf 2>/dev/null || true
