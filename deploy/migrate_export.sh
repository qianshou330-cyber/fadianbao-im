#!/usr/bin/env bash
# FaDianBao (发电报) Zero-Rebuild Server Migration Exporter
# Exports all 5 stateful assets (PostgreSQL dump, keys/, media/, downloads/, config/runtime)
# into a single SHA-256 verified archive ready for migrate_import.sh on the new server.
set -euo pipefail

FDB_DIR="${FDB_DIR:-/opt/fadianbao}"
OUT_DIR="${OUT_DIR:-/tmp}"
STAMP="$(date -u +%Y%m%d-%H%M%S)"
STAGE="${OUT_DIR}/fdb-migrate-${STAMP}"
ARCHIVE="${OUT_DIR}/fadianbao-migration-${STAMP}.tar.gz"
PG_CONTAINER="${PG_CONTAINER:-fadianbao-postgres}"

echo "[1/5] Preparing staging directory: ${STAGE}"
mkdir -p "${STAGE}"

if [ ! -f "${FDB_DIR}/.env" ]; then
  echo "ERROR: ${FDB_DIR}/.env not found" >&2
  exit 1
fi

# Read Postgres user/db from .env or container environment
PG_USER="$(docker exec "${PG_CONTAINER}" printenv POSTGRES_USER 2>/dev/null || echo fadianbao)"
PG_DB="$(docker exec "${PG_CONTAINER}" printenv POSTGRES_DB 2>/dev/null || echo fadianbao)"

echo "[2/5] Dumping PostgreSQL database (${PG_DB} as ${PG_USER})..."
docker exec "${PG_CONTAINER}" pg_dump -U "${PG_USER}" -d "${PG_DB}" --clean --if-exists --no-owner --no-privileges \
  > "${STAGE}/fadianbao.sql"
ls -lh "${STAGE}/fadianbao.sql"

echo "[3/5] Collecting stateful directories (keys, media, downloads, web_dist) & runtime files..."
mkdir -p "${STAGE}/opt"
for item in keys media downloads web_dist .env docker-compose.yml Dockerfile.runtime fadianbao.conf ca-certificates.crt im-api; do
  if [ -e "${FDB_DIR}/${item}" ]; then
    cp -a "${FDB_DIR}/${item}" "${STAGE}/opt/"
  fi
done

echo "[4/5] Packing archive ${ARCHIVE}..."
tar -C "${STAGE}" -czf "${ARCHIVE}" .
sha256sum "${ARCHIVE}" > "${ARCHIVE}.sha256"

echo "[5/5] Cleaning staging directory..."
rm -rf "${STAGE}"

echo "=== EXPORT COMPLETE ==="
ls -lh "${ARCHIVE}" "${ARCHIVE}.sha256"
cat "${ARCHIVE}.sha256"
echo "Transfer ${ARCHIVE} and ${ARCHIVE}.sha256 to your new server and run deploy/migrate_import.sh."
