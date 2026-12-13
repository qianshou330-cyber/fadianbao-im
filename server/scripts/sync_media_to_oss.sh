#!/usr/bin/env bash
# sync_media_to_oss.sh — Idempotently migrate existing local /opt/fadianbao/media/ files to Alibaba Cloud OSS media/
# and mark media_files.oss_synced = TRUE in PostgreSQL once uploaded.
set -euo pipefail

OSS_ENV_FILE="${OSS_SYNC_ENV_FILE:-/etc/fadianbao/oss.env}"
MEDIA_DIR="${MEDIA_DIR:-/opt/fadianbao/media}"
DATABASE_URL="${DATABASE_URL:-}"
DRY_RUN="${DRY_RUN:-0}"

if [[ ! -f "$OSS_ENV_FILE" ]]; then
  echo "[sync_media_to_oss] ERROR: OSS env file not found: $OSS_ENV_FILE" >&2
  exit 1
fi
if [[ ! -d "$MEDIA_DIR" ]]; then
  echo "[sync_media_to_oss] ERROR: Media dir not found: $MEDIA_DIR" >&2
  exit 1
fi

# shellcheck disable=SC1090
set -a && source "$OSS_ENV_FILE" && set +a

: "${OSS_BUCKET:?OSS_BUCKET required in $OSS_ENV_FILE}"
: "${OSS_ENDPOINT:?OSS_ENDPOINT required in $OSS_ENV_FILE}"
: "${OSS_ACCESS_KEY_ID:?OSS_ACCESS_KEY_ID required in $OSS_ENV_FILE}"
: "${OSS_ACCESS_KEY_SECRET:?OSS_ACCESS_KEY_SECRET required in $OSS_ENV_FILE}"

if ! command -v ossutil >/dev/null 2>&1; then
  echo "[sync_media_to_oss] ERROR: ossutil binary not found in PATH" >&2
  exit 1
fi

DEST="oss://${OSS_BUCKET}/media/"
echo "[sync_media_to_oss] Syncing ${MEDIA_DIR}/ -> ${DEST} (dry_run=${DRY_RUN})"

SYNC_ARGS=(
  sync "$MEDIA_DIR/" "$DEST"
  --endpoint "$OSS_ENDPOINT"
  --access-key-id "$OSS_ACCESS_KEY_ID"
  --access-key-secret "$OSS_ACCESS_KEY_SECRET"
  --exclude ".tmp/*"
  --exclude "*.tmp.*"
  --update
  --jobs 8
)
if [[ "$DRY_RUN" == "1" ]]; then
  SYNC_ARGS+=(--dry-run)
fi

ossutil "${SYNC_ARGS[@]}"

if [[ "$DRY_RUN" != "1" && -n "$DATABASE_URL" ]] && command -v psql >/dev/null 2>&1; then
  echo "[sync_media_to_oss] Marking synced media_files rows oss_synced=TRUE in PostgreSQL..."
  psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -c "UPDATE media_files SET oss_synced = TRUE WHERE oss_synced = FALSE;"
fi

echo "[sync_media_to_oss] Done."
