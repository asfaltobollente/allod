#!/bin/bash
# ==============================================================================
# ALLOD STANDALONE VAULT — AGGIORNAMENTO CLI ONE-LINER
# Scarica e installa l'ultima versione di allod-vault dal nodo Allod primario
# ==============================================================================
set -euo pipefail

PRIMARY_HOST="{{PRIMARY_HOST}}"

echo -e "\033[0;36m"
echo "  ╔════════════════════════════════════════════════════════════════╗"
echo "  ║        ALLOD STANDALONE VAULT — AGGIORNAMENTO CLI              ║"
echo "  ║      Sovereign Zero-Knowledge Mesh • Aggiornamento P2P         ║"
echo "  ╚════════════════════════════════════════════════════════════════╝"
echo -e "\033[0m"

if [[ $EUID -ne 0 ]]; then
   echo -e "\033[0;31m[ERRORE] Questo script deve essere eseguito come root o con sudo (es. curl ... | sudo bash)\033[0m" 
   exit 1
fi

# Se PRIMARY_HOST contiene ancora il segnaposto, leggi l'eventuale argomento (non --yes)
AUTO_YES=""
for arg in "$@"; do
  if [[ "$arg" == "--yes" ]]; then
    AUTO_YES="--yes"
  fi
done

if [[ -z "${PRIMARY_HOST:-}" || "${PRIMARY_HOST}" == *"PRIMARY_HOST"* ]]; then
  if [[ -n "${1:-}" && "${1:-}" != "--yes" ]]; then
    PRIMARY_HOST="${1}"
  else
    PRIMARY_HOST=""
  fi
fi

if [[ -z "${PRIMARY_HOST:-}" && -f "/etc/allod-vault.conf" ]]; then
  PEER_HOST=$(grep -E '^PEER_HOST="[0-9a-fA-F:.]+"$' "/etc/allod-vault.conf" 2>/dev/null | head -n1 | cut -d'"' -f2 || true)
  if [[ -n "${PEER_HOST:-}" ]]; then
    if [[ "$PEER_HOST" == *:* ]]; then
      PRIMARY_HOST="[${PEER_HOST}]:8080"
    else
      PRIMARY_HOST="${PEER_HOST}:8080"
    fi
  fi
fi

if [[ -z "${PRIMARY_HOST:-}" ]]; then
  echo -e "\033[0;31m[ERRORE] Indirizzo del nodo Allod primario non specificato o configurato.\033[0m"
  echo "Specifica l'IP mesh: curl -fsSL http://<ip-mesh>:8080/api/vault/update-cli.sh | sudo bash -s -- <ip-mesh:8080>"
  exit 1
fi

# Rimuovi protocollo se presente e valida PRIMARY_HOST
PRIMARY_HOST=$(echo "$PRIMARY_HOST" | sed 's~http://~~; s~https://~~; s~/.*~~')
if [[ ! "$PRIMARY_HOST" =~ ^[0-9a-fA-F:.\[\]]+(:[0-9]{1,5})?$ ]]; then
  echo -e "\033[0;31m[ERRORE] Indirizzo PRIMARY_HOST non valido: '${PRIMARY_HOST}'\033[0m"
  exit 1
fi
if [[ ! "$PRIMARY_HOST" =~ :[0-9]{1,5}$ && ! "$PRIMARY_HOST" =~ : ]]; then
  PRIMARY_HOST="${PRIMARY_HOST}:8080"
fi

echo -e "[ALLOD] Download CLI aggiornata da \033[1;36mhttp://${PRIMARY_HOST}/api/vault/cli.sh\033[0m..."

TMP_FILE=$(mktemp)
if curl -fsSL --retry 3 --retry-delay 2 "http://${PRIMARY_HOST}/api/vault/cli.sh" -o "${TMP_FILE}"; then
  if ! bash -n "${TMP_FILE}" 2>/dev/null; then
    rm -f "${TMP_FILE}"
    echo -e "\033[0;31m[ERRORE] Il file scaricato non supera la verifica sintattica bash -n.\033[0m"
    exit 1
  fi
  NEW_SHA=$(sha256sum "${TMP_FILE}" | cut -d' ' -f1)
  OLD_SHA="non installato"
  if [[ -f /usr/local/bin/allod-vault ]]; then
    OLD_SHA=$(sha256sum /usr/local/bin/allod-vault | cut -d' ' -f1)
  fi
  echo "SHA-256 attuale:   ${OLD_SHA}"
  echo "SHA-256 scaricato: ${NEW_SHA}"
  if [[ "$AUTO_YES" != "--yes" ]]; then
    read -r -p "Installare questa versione? [s/N] " CONFIRM
    if [[ ! "$CONFIRM" =~ ^[sS]$ ]]; then
      rm -f "${TMP_FILE}"
      echo "Aggiornamento annullato."
      exit 0
    fi
  fi
  chmod 755 "${TMP_FILE}"
  mv "${TMP_FILE}" /usr/local/bin/allod-vault
  chmod 755 /usr/local/bin/allod-vault

  # Salva il peer host per usi futuri da CLI locale
  PEER_ONLY_IP=$(echo "${PRIMARY_HOST}" | sed 's/^\[//; s/\]:[0-9]*$//; s/:[0-9]*$//')
  mkdir -p /etc
  echo "PEER_HOST=\"${PEER_ONLY_IP}\"" > /etc/allod-vault.conf

  echo -e "\033[0;32m[✓] CLI /usr/local/bin/allod-vault aggiornata con successo!\033[0m"
  echo ""
  /usr/local/bin/allod-vault status
else
  rm -f "${TMP_FILE}"
  echo -e "\033[0;31m[ERRORE] Impossibile scaricare la CLI da http://${PRIMARY_HOST}/api/vault/cli.sh\033[0m"
  echo "Verifica che il nodo primario Allod sia in esecuzione e connesso alla rete mesh WireGuard."
  exit 1
fi
