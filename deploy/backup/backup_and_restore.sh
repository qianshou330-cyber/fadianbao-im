#!/usr/bin/env bash
# 发电报 (FaDianBao) 异地加密自动容灾备份与分钟级恢复脚本
# 依赖：docker、openssl、rclone（预先 rclone config 配置 Cloudflare R2 / 阿里云 OSS / 腾讯云 COS 远端名）
#
# 定时任务示例（每小时自动加密异地备份，保留 30 天）：
#   0 * * * * BACKUP_PASSPHRASE='你的高强度加密口令' RCLONE_REMOTE='r2:fadianbao-backups' /opt/fadianbao-im/deploy/backup/backup_and_restore.sh backup >> /var/log/fdb-backup.log 2>&1
#
# 灾备恢复示例（在新源站一键满血复活）：
#   BACKUP_PASSPHRASE='你的高强度加密口令' RCLONE_REMOTE='r2:fadianbao-backups' ./backup_and_restore.sh restore fdb-backup-20261206-050000.tar.gz.enc

set -euo pipefail

CMD="${1:-}"
BACKUP_PASSPHRASE="${BACKUP_PASSPHRASE:?请通过环境变量 BACKUP_PASSPHRASE 提供 AES-256 备份加密口令}"
RCLONE_REMOTE="${RCLONE_REMOTE:?请通过环境变量 RCLONE_REMOTE 提供异地对象存储路径，例如 r2:fadianbao-backups}"
PG_CONTAINER="${PG_CONTAINER:-fadianbao-postgres}"
PG_USER="${POSTGRES_USER:-fadianbao}"
PG_DB="${POSTGRES_DB:-fadianbao}"
WORK_DIR="${WORK_DIR:-/tmp/fdb_backup_work}"
KEEP_DAYS="${KEEP_DAYS:-30}"

case "$CMD" in
  backup)
    TS="$(date -u +%Y%m%d-%H%M%S)"
    STAGE="$WORK_DIR/$TS"
    mkdir -p "$STAGE"
    trap 'rm -rf "$STAGE"' EXIT

    echo "[$TS] 1. 导出 PostgreSQL 热备份 (Custom format)..."
    docker exec "$PG_CONTAINER" pg_dump -U "$PG_USER" -d "$PG_DB" -Fc > "$STAGE/postgres.dump"

    echo "[$TS] 2. 打包媒体卷与 WuKongIM 状态卷..."
    docker run --rm \
      -v deploy_media_data:/src/media:ro \
      -v deploy_wukongim_data:/src/wukongim:ro \
      -v "$STAGE":/out \
      alpine tar czf /out/volumes.tar.gz -C /src media wukongim 2>/dev/null || true

    ARCHIVE="$WORK_DIR/fdb-backup-$TS.tar.gz"
    ENC_FILE="$ARCHIVE.enc"
    tar czf "$ARCHIVE" -C "$STAGE" .

    echo "[$TS] 3. 使用 AES-256-CBC + PBKDF2 加密备份包..."
    openssl enc -aes-256-cbc -salt -pbkdf2 -iter 200000 \
      -in "$ARCHIVE" -out "$ENC_FILE" -pass env:BACKUP_PASSPHRASE
    rm -f "$ARCHIVE"

    echo "[$TS] 4. 上传至异地对象存储 ($RCLONE_REMOTE)..."
    rclone copy "$ENC_FILE" "$RCLONE_REMOTE/"
    rm -f "$ENC_FILE"

    echo "[$TS] 5. 清理超过 ${KEEP_DAYS} 天的历史远端快照..."
    rclone delete --min-age "${KEEP_DAYS}d" "$RCLONE_REMOTE/" || true
    echo "[$TS] 异地加密备份完成: fdb-backup-$TS.tar.gz.enc"
    ;;

  restore)
    FILE_NAME="${2:?请指定要恢复的加密备份文件名，例如 fdb-backup-20261206-050000.tar.gz.enc}"
    RESTORE_DIR="$WORK_DIR/restore_$(date +%s)"
    mkdir -p "$RESTORE_DIR"
    trap 'rm -rf "$RESTORE_DIR"' EXIT

    echo "==> 1. 从异地对象存储拉取 $FILE_NAME..."
    rclone copy "$RCLONE_REMOTE/$FILE_NAME" "$RESTORE_DIR/"

    echo "==> 2. AES-256 解密..."
    openssl enc -d -aes-256-cbc -pbkdf2 -iter 200000 \
      -in "$RESTORE_DIR/$FILE_NAME" -out "$RESTORE_DIR/backup.tar.gz" -pass env:BACKUP_PASSPHRASE
    tar xzf "$RESTORE_DIR/backup.tar.gz" -C "$RESTORE_DIR"

    echo "==> 3. 恢复 PostgreSQL 数据库..."
    cat "$RESTORE_DIR/postgres.dump" | docker exec -i "$PG_CONTAINER" pg_restore -U "$PG_USER" -d "$PG_DB" --clean --if-exists

    if [[ -f "$RESTORE_DIR/volumes.tar.gz" ]]; then
      echo "==> 4. 恢复媒体与 WuKongIM 卷..."
      docker run --rm \
        -v deploy_media_data:/dst/media \
        -v deploy_wukongim_data:/dst/wukongim \
        -v "$RESTORE_DIR":/in:ro \
        alpine sh -c 'tar xzf /in/volumes.tar.gz -C /dst'
    fi
    echo "==> 灾备数据已全部恢复！请重启 im-api / wukongim 并签发新 routes.signed.json。"
    ;;

  *)
    echo "用法: $0 {backup|restore <encrypted_filename>}"
    exit 1
    ;;
esac
