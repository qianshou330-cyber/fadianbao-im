#!/usr/bin/env bash
# FaDianBao (发电报) Zero-Rebuild Server Migration Importer
# Restores an archive produced by migrate_export.sh onto a new server with a new IP/domain
# while preserving all user accounts, MTProto RSA keys (zero client re-login!), chat history,
# persistent MTProto MsgID/FileID tables, media files, and desktop auto-update installers.
#
# Usage:
#   sudo ./migrate_import.sh <archive.tar.gz> <new_host_or_domain> [http_port] [mtproto_port] [scheme]
# Example:
#   sudo ./migrate_import.sh /tmp/fadianbao-migration-20261208.tar.gz im.yourdomain.com 18800 18802 https
set -euo pipefail

if [ $# -lt 2 ]; then
  echo "Usage: $0 <archive.tar.gz> <new_host_or_domain> [http_port=18800] [mtproto_port=18802] [scheme=http]" >&2
  exit 1
fi

ARCHIVE="$1"
NEW_HOST="$2"
HTTP_PORT="${3:-18800}"
MTPROTO_PORT="${4:-18802}"
SCHEME="${5:-http}"
FDB_DIR="${FDB_DIR:-/opt/fadianbao}"

if [ ! -f "${ARCHIVE}" ]; then
  echo "ERROR: archive not found: ${ARCHIVE}" >&2
  exit 1
fi

if [ -f "${ARCHIVE}.sha256" ]; then
  echo "[1/6] Verifying archive SHA-256 checksum..."
  (cd "$(dirname "${ARCHIVE}")" && sha256sum -c "$(basename "${ARCHIVE}.sha256")")
else
  echo "[1/6] No .sha256 sidecar found, continuing..."
fi

STAGE="/tmp/fdb-import-$$"
mkdir -p "${STAGE}" "${FDB_DIR}"
trap 'rm -rf "${STAGE}"' EXIT

echo "[2/6] Extracting migration archive..."
tar -xzf "${ARCHIVE}" -C "${STAGE}"
cp -a "${STAGE}/opt/." "${FDB_DIR}/"
chmod 700 "${FDB_DIR}/keys" 2>/dev/null || true
chmod 600 "${FDB_DIR}/keys/"*.pem "${FDB_DIR}/.env" 2>/dev/null || true
chmod +x "${FDB_DIR}/im-api" 2>/dev/null || true

echo "[3/6] Rewriting .env host endpoints for ${NEW_HOST}..."
WS_SCHEME="ws"
if [ "${SCHEME}" = "https" ]; then
  WS_SCHEME="wss"
fi
BASE_URL="${SCHEME}://${NEW_HOST}:${HTTP_PORT}"
WS_URL="${WS_SCHEME}://${NEW_HOST}:${HTTP_PORT}/ws"
if { [ "${SCHEME}" = "https" ] && [ "${HTTP_PORT}" = "443" ]; } || { [ "${SCHEME}" = "http" ] && [ "${HTTP_PORT}" = "80" ]; }; then
  BASE_URL="${SCHEME}://${NEW_HOST}"
  WS_URL="${WS_SCHEME}://${NEW_HOST}/ws"
fi

update_env() {
  local key="$1" val="$2" file="${FDB_DIR}/.env"
  if grep -q "^${key}=" "${file}"; then
    sed -i "s|^${key}=.*|${key}=${val}|" "${file}"
  else
    printf '\n%s=%s\n' "${key}" "${val}" >> "${file}"
  fi
}

update_env "MTPROTO_PUBLIC_HOST" "${NEW_HOST}"
update_env "MTPROTO_PUBLIC_PORT" "${MTPROTO_PORT}"
update_env "PUBLIC_BASE_URL" "${BASE_URL}"
update_env "PUBLIC_API_URL" "${BASE_URL}"
update_env "PUBLIC_WS_URL" "${WS_URL}"

echo "[4/6] Starting PostgreSQL and restoring database..."
cd "${FDB_DIR}"
docker compose up -d fadianbao-postgres
for i in $(seq 1 30); do
  if docker exec fadianbao-postgres pg_isready -q 2>/dev/null; then
    break
  fi
  sleep 1
done

PG_USER="$(docker exec fadianbao-postgres printenv POSTGRES_USER 2>/dev/null || echo fadianbao)"
PG_DB="$(docker exec fadianbao-postgres printenv POSTGRES_DB 2>/dev/null || echo fadianbao)"
docker exec -i fadianbao-postgres psql -U "${PG_USER}" -d "${PG_DB}" < "${STAGE}/fadianbao.sql"

echo "[5/6] Building and starting fadianbao-server..."
docker compose up -d --build --no-deps fadianbao-server
sleep 3

echo "[6/6] Running post-migration health checks..."
docker compose ps
curl -fsS "http://127.0.0.1:18801/healthz" && echo ""
echo "=== MIGRATION COMPLETE ==="
echo "Next step: point DNS (${NEW_HOST}) to this server, or distribute fdb_server.json / signed routes.json."
