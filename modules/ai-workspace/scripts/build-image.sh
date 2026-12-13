#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODULE_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
IMAGE_TAG="${ALLOD_LLAMA_SWAP_IMAGE:-localhost/allod-llama-swap:avx2}"

if ! command -v podman >/dev/null 2>&1; then
  echo "Errore: podman non trovato nel PATH." >&2
  exit 1
fi

ARCH="$(uname -m)"
TARGETARCH="amd64"
if [[ "${ARCH}" == "aarch64" || "${ARCH}" == "arm64" ]]; then
  TARGETARCH="arm64"
fi

echo "==> Building ${IMAGE_TAG} (TARGETARCH=${TARGETARCH}, CPU-only AVX2-safe)..."
podman build \
  --build-arg "TARGETARCH=${TARGETARCH}" \
  --tag "${IMAGE_TAG}" \
  -f "${MODULE_DIR}/Containerfile" \
  "${MODULE_DIR}"

echo "==> Build completata: ${IMAGE_TAG}"
echo "    Puoi ora avviare o riavviare il modulo ai-workspace dal pannello Allod oppure con:"
echo "    systemctl --user daemon-reload && systemctl --user restart ai-workspace-llama-swap ai-workspace"
