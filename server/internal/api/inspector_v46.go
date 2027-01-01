package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"
	"fadianbao/server/internal/store"
)

const (
	inspectorCanaryUID       = "sys_probe_bot"
	inspectorCanaryChannelID = "g_sys_canary_probe"
	stunMagicCookie          = uint32(0x2112A442)
	stunBindingRequest       = uint16(0x0001)
	stunBindingSuccess       = uint16(0x0101)
)

// InspectorHooks connects optional MTProto gateway operations to the Auto-Inspector & Repair Engine
// without introducing an import cycle between api and mtproto.
type InspectorHooks struct {
	CheckBuiltinStickers     func() (checked int, missing []string)
	ReloadIDMap              func(ctx context.Context)
	RefreshRoutes            func() bool
	SweepUploadTemps         func() int
	DeterministicFileID      func(goFileID string) int64
	ProbeMTProtoFraming      func(ctx context.Context) (ok bool, detail string)
	ProbeTextParity          func(ctx context.Context) (ok bool, detail string)
	ProbeReconnectDeviceMeta func(ctx context.Context) (ok bool, detail string)
}

// InspectorProbeResult reports the outcome of one synthetic probe execution.
type InspectorProbeResult struct {
	ProbeKey      string                    `json:"probe_key"`
	Passed        bool                      `json:"passed"`
	DurationMS    int64                     `json:"duration_ms"`
	FindingsCount int                       `json:"findings_count"`
	Findings      []models.InspectorFinding `json:"findings,omitempty"`
	Detail        string                    `json:"detail,omitempty"`
}

// AllowedInspectorRepairActions defines the strictly whitelisted 7 idempotent deep-repair actions.
var AllowedInspectorRepairActions = []string{
	"repair_media_derivatives",
	"reindex_mtproto_msg_ids",
	"prune_stale_unconfirmed_sessions",
	"refresh_routes_and_oss_sync",
	"warm_cdn_media_cache",
	"cleanup_stuck_upload_temps",
	"db_maintenance_safe",
}

var inspectorAllProbeKeys = []string{
	"chat_persistence",
	"large_upload_readiness",
	"stickers_integrity",
	"avatar_integrity",
	"stun_udp_probe",
	"route_and_qr_signing",
	"session_authkey_consistency",
	"cdn_variant_isolation",
	"db_health_and_bloat",
	"mtproto_framing_loopback",
	"rest_mtproto_text_parity",
	"reconnect_device_metadata",
	"media_oss_cdn_and_assets",
	"sfu_health",
	"client_telemetry",
}

var repairActionToProbes = map[string][]string{
	"repair_media_derivatives":         {"avatar_integrity"},
	"reindex_mtproto_msg_ids":          {"chat_persistence", "avatar_integrity"},
	"prune_stale_unconfirmed_sessions": {"session_authkey_consistency", "reconnect_device_metadata"},
	"refresh_routes_and_oss_sync":      {"route_and_qr_signing", "media_oss_cdn_and_assets"},
	"warm_cdn_media_cache":             {"cdn_variant_isolation", "media_oss_cdn_and_assets"},
	"cleanup_stuck_upload_temps":       {"large_upload_readiness"},
	"db_maintenance_safe":              {"db_health_and_bloat"},
}

func isAllowedRepairAction(action string) bool {
	for _, a := range AllowedInspectorRepairActions {
		if a == action {
			return true
		}
	}
	return false
}

// SetInspectorHooks wires optional MTProto gateway hooks into the Auto-Inspector.
func (s *Server) SetInspectorHooks(h InspectorHooks) {
	s.inspectorMu.Lock()
	s.inspectorHooks = h
	s.inspectorMu.Unlock()
}

func (s *Server) getInspectorHooks() InspectorHooks {
	s.inspectorMu.RLock()
	h := s.inspectorHooks
	s.inspectorMu.RUnlock()
	return h
}

// StartInspectorLoop runs the 24x7 Auto-Inspector periodically in the background.
// Never sends any 777000 chat messages; all anomalies are persisted strictly to inspector_findings.
func (s *Server) StartInspectorLoop(ctx context.Context) {
	// Initial delayed scan 30s after boot so DB/gateway are fully warmed up.
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	_, _ = s.RunAllInspectorProbes(ctx)

	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.RunAllInspectorProbes(ctx)
		}
	}
}

// RunAllInspectorProbes runs all registered synthetic probes (or selected subset if probeKeys non-empty).
func (s *Server) RunAllInspectorProbes(ctx context.Context, probeKeys ...string) ([]InspectorProbeResult, error) {
	targets := probeKeys
	if len(targets) == 0 {
		targets = inspectorAllProbeKeys
	}
	results := make([]InspectorProbeResult, 0, len(targets))
	passing := 0
	for _, key := range targets {
		res := s.RunInspectorProbe(ctx, key)
		results = append(results, res)
		if res.Passed {
			passing++
		}
	}
	now := time.Now().UTC()
	s.inspectorMu.Lock()
	s.inspectorLastScanAt = &now
	if len(probeKeys) == 0 {
		s.inspectorLastPassing = passing
	}
	s.inspectorMu.Unlock()
	return results, nil
}

// RunInspectorProbe runs one synthetic probe, upserts active findings, and auto-resolves cleared findings.
func (s *Server) RunInspectorProbe(ctx context.Context, probeKey string) InspectorProbeResult {
	start := time.Now()
	if probeKey == "client_telemetry" {
		// W24-03: Reconcile open telemetry_issues with mirrored inspector_findings without bumping occurrences.
		openIssues, _ := s.store.ListTelemetryIssues(ctx, "open", "", "", 500)
		activeFPs := make([]string, 0, len(openIssues))
		for _, it := range openIssues {
			if strings.TrimSpace(it.Fingerprint) != "" {
				activeFPs = append(activeFPs, "telemetry:"+it.Fingerprint)
			}
		}
		_, _ = s.store.ResolveInspectorFindingsByProbe(ctx, "client_telemetry", activeFPs, "resolved")
		openFindings, _ := s.store.ListInspectorFindings(ctx, "open", "client_telemetry", "", 500)
		detail := "client telemetry synced (0 open)"
		if len(openFindings) > 0 {
			detail = fmt.Sprintf("%d open client telemetry finding(s)", len(openFindings))
		}
		return InspectorProbeResult{
			ProbeKey:      probeKey,
			Passed:        len(openFindings) == 0,
			DurationMS:    time.Since(start).Milliseconds(),
			FindingsCount: len(openFindings),
			Findings:      openFindings,
			Detail:        detail,
		}
	}
	var drafts []models.InspectorFinding
	var detail string

	switch probeKey {
	case "chat_persistence":
		drafts, detail = s.probeChatPersistence(ctx)
	case "large_upload_readiness":
		drafts, detail = s.probeLargeUploadReadiness(ctx)
	case "stickers_integrity":
		drafts, detail = s.probeStickersIntegrity(ctx)
	case "avatar_integrity":
		drafts, detail = s.probeAvatarIntegrity(ctx)
	case "stun_udp_probe":
		drafts, detail = s.probeSTUNUDP(ctx)
	case "route_and_qr_signing":
		drafts, detail = s.probeRouteAndQRSigning(ctx)
	case "session_authkey_consistency":
		drafts, detail = s.probeSessionAuthKeyConsistency(ctx)
	case "cdn_variant_isolation":
		drafts, detail = s.probeCDNVariantIsolation(ctx)
	case "db_health_and_bloat":
		drafts, detail = s.probeDBHealthAndBloat(ctx)
	case "mtproto_framing_loopback":
		drafts, detail = s.probeMTProtoFramingLoopback(ctx)
	case "rest_mtproto_text_parity":
		drafts, detail = s.probeRestMTProtoTextParity(ctx)
	case "reconnect_device_metadata":
		drafts, detail = s.probeReconnectDeviceMetadata(ctx)
	case "media_oss_cdn_and_assets":
		drafts, detail = s.probeMediaOSSCDNAndAssets(ctx)
	case "sfu_health":
		drafts, detail = s.probeSFUHealth(ctx)
	default:
		return InspectorProbeResult{
			ProbeKey:   probeKey,
			Passed:     false,
			DurationMS: time.Since(start).Milliseconds(),
			Detail:     "unknown probe key",
		}
	}

	activeFPs := make([]string, 0, len(drafts))
	savedFindings := make([]models.InspectorFinding, 0, len(drafts))
	for i := range drafts {
		d := drafts[i]
		d.ProbeKey = probeKey
		if d.Status == "" {
			d.Status = "open"
		}
		if d.SampleJSON == "" {
			d.SampleJSON = "{}"
		}
		activeFPs = append(activeFPs, d.Fingerprint)
		if saved, _, err := s.store.UpsertInspectorFinding(ctx, &d); err == nil && saved != nil {
			savedFindings = append(savedFindings, *saved)
		} else {
			savedFindings = append(savedFindings, d)
		}
	}
	_, _ = s.store.ResolveInspectorFindingsByProbe(ctx, probeKey, activeFPs, "verified_fixed")

	return InspectorProbeResult{
		ProbeKey:      probeKey,
		Passed:        len(drafts) == 0,
		DurationMS:    time.Since(start).Milliseconds(),
		FindingsCount: len(savedFindings),
		Findings:      savedFindings,
		Detail:        detail,
	}
}

// ==================== 9 Synthetic Probes (Zero 777000 Noise) ====================

// Probe 1: chat_persistence — canary send/read in hidden g_sys_canary_probe + mtproto_msg_ids integrity.
func (s *Server) probeChatPersistence(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding

	msgID := "probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	payloadRaw, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeText,
		"message_id": msgID,
		"from_uid":   inspectorCanaryUID,
		"text":       "synthetic_canary_probe",
		"sent_at":    time.Now().UTC().Format(time.RFC3339),
	})
	canary := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   inspectorCanaryChannelID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     inspectorCanaryUID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(payloadRaw),
		CreatedAt:   time.Now().UTC(),
	}
	if err := s.store.SaveAuditMessage(ctx, canary); err != nil {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "chat_persistence:canary_write_failed",
			Severity:          "P0",
			Category:          "chat_persistence",
			Title:             "聊天消息写入持久化失败",
			Summary:           "金丝雀合成探针写入隐藏通道失败：" + err.Error(),
			RootCause:         "数据库连接异常、事务锁冲突或表结构缺失导致消息无法落库。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"error": err.Error()}),
		})
	} else {
		readBack, rErr := s.store.GetMessageByID(ctx, msgID)
		_, _ = s.store.HardDeleteAuditMessage(ctx, msgID)
		_ = s.store.DeleteMTProtoMsgID(ctx, msgID)
		if rErr != nil || readBack == nil || readBack.TGMsgID <= 0 {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "chat_persistence:canary_tg_msg_id_missing",
				Severity:          "P0",
				Category:          "chat_persistence",
				Title:             "聊天消息缺少持久化 tg_msg_id 映射",
				Summary:           "写入金丝雀消息后回读失败或 tg_msg_id=0，可能导致刷新丢消息。",
				RootCause:         "SaveAuditMessage 与 mtproto_msg_ids 事务分配未生效或索引异常。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "reindex_mtproto_msg_ids",
				SampleJSON:        mustMarshalSample(map[string]any{"msg_id": msgID, "read_err": fmt.Sprint(rErr)}),
			})
		}
	}

	if missing, err := s.store.CountMissingMTProtoMsgIDs(ctx); err == nil && missing > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "chat_persistence:missing_mtproto_msg_ids",
			Severity:          "P1",
			Category:          "chat_persistence",
			Title:             fmt.Sprintf("存在 %d 条历史消息缺少 MTProto 消息 ID 映射", missing),
			Summary:           "部分历史消息尚未写入 mtproto_msg_ids 映射表，可能导致原生端分页游标偏移。",
			RootCause:         "早期历史数据或异常中断写入未补建 mtproto_msg_ids 映射。",
			AffectedPlatforms: "ios,android,windows",
			RepairAction:      "reindex_mtproto_msg_ids",
			SampleJSON:        mustMarshalSample(map[string]any{"missing_count": missing}),
		})
	}

	return findings, "canary write/read + mtproto_msg_ids verified"
}

// Probe 2: large_upload_readiness — tmp dir writable, free disk space, stale .tmp files, MaxUploadMB >= 100.
func (s *Server) probeLargeUploadReadiness(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	mediaDir := strings.TrimSpace(s.cfg.MediaDir)
	if mediaDir == "" {
		mediaDir = "./data/media"
	}
	tmpDir := filepath.Join(mediaDir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "large_upload:tmp_dir_unwritable",
			Severity:          "P0",
			Category:          "media_upload",
			Title:             "媒体上传临时目录不可创建或无写权限",
			Summary:           fmt.Sprintf("无法初始化 %s：%v", tmpDir, err),
			RootCause:         "容器挂载卷权限错误或磁盘只读。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"tmp_dir": tmpDir, "error": err.Error()}),
		})
	} else {
		// Check disk free space via Statfs
		var st syscall.Statfs_t
		if err := syscall.Statfs(tmpDir, &st); err == nil {
			freeBytes := st.Bavail * uint64(st.Bsize)
			totalBytes := st.Blocks * uint64(st.Bsize)
			if freeBytes < 2<<30 && totalBytes > 0 {
				findings = append(findings, models.InspectorFinding{
					Fingerprint:       "large_upload:low_disk_space",
					Severity:          "P0",
					Category:          "media_upload",
					Title:             fmt.Sprintf("媒体磁盘可用空间不足（剩余 %.1f MB）", float64(freeBytes)/(1024*1024)),
					Summary:           "可用磁盘空间低于 2 GB，上传 >100MB 大视频或转码时将失败卡死。",
					RootCause:         "磁盘未扩容或存在大量滞留上传分片垃圾文件。",
					AffectedPlatforms: "web,ios,android,windows",
					RepairAction:      "cleanup_stuck_upload_temps",
					SampleJSON:        mustMarshalSample(map[string]any{"free_bytes": freeBytes, "total_bytes": totalBytes}),
				})
			}
		}

		// Scan stale temp files older than 30 minutes
		staleCount, staleBytes := scanStaleUploadTempFiles(mediaDir, 30*time.Minute)
		if staleCount > 0 {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "large_upload:stale_tmp_files",
				Severity:          "P2",
				Category:          "media_upload",
				Title:             fmt.Sprintf("发现 %d 个滞留上传临时文件（%.1f MB）", staleCount, float64(staleBytes)/(1024*1024)),
				Summary:           "超过 30 分钟未完成的上传临时分片滞留在磁盘，可安全一键清理释放空间。",
				RootCause:         "客户端上传大文件过程中断网或强退遗留分片文件。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "cleanup_stuck_upload_temps",
				SampleJSON:        mustMarshalSample(map[string]any{"stale_count": staleCount, "stale_bytes": staleBytes}),
			})
		}
	}

	if s.cfg.MaxUploadMB > 0 && s.cfg.MaxUploadMB < 100 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "large_upload:max_upload_mb_too_small",
			Severity:          "P1",
			Category:          "media_upload",
			Title:             fmt.Sprintf("单文件上传上限仅配置为 %d MB（低于 100 MB）", s.cfg.MaxUploadMB),
			Summary:           "MAX_UPLOAD_MB 低于 100MB，用户发送高清大视频会被拦截。",
			RootCause:         "环境变量 MAX_UPLOAD_MB 配置过小。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"max_upload_mb": s.cfg.MaxUploadMB}),
		})
	}
	return findings, "tmp dir, disk headroom, stale temps & upload cap checked"
}

// Probe 3: stickers_integrity — builtin TGS files + DB sticker pack files on disk.
func (s *Server) probeStickersIntegrity(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	hooks := s.getInspectorHooks()
	if hooks.CheckBuiltinStickers != nil {
		checked, missing := hooks.CheckBuiltinStickers()
		if len(missing) > 0 {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "stickers:builtin_tgs_missing",
				Severity:          "P1",
				Category:          "stickers",
				Title:             fmt.Sprintf("内置动态贴纸缺失 %d 个文件（共检 %d）", len(missing), checked),
				Summary:           "内置 .tgs 贴纸资源缺失或不可读，贴纸面板可能出现空白格。",
				RootCause:         "编译打包阶段未嵌入完整 stickers_tgs 资源。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "",
				SampleJSON:        mustMarshalSample(map[string]any{"checked": checked, "missing": missing[:minIntAPI(len(missing), 10)]}),
			})
		}
	} else if s.builtinStickersFS != nil {
		// Verify embedded FS contains .tgs files
		tgsCount := 0
		_ = fs.WalkDir(s.builtinStickersFS, ".", func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(path), ".tgs") {
				tgsCount++
			}
			return nil
		})
		if tgsCount == 0 {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "stickers:embedded_fs_empty",
				Severity:          "P1",
				Category:          "stickers",
				Title:             "内置贴纸文件系统未检测到 .tgs 资源",
				Summary:           "BuiltinStickersFS 中未发现任何 .tgs 文件。",
				RootCause:         "嵌入目录配置异常。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "",
			})
		}
	}

	// Check DB custom sticker pack media files exist on disk
	if dbPacks, err := s.store.ListStickerPacks(ctx, ""); err == nil {
		missingDB := make([]string, 0)
		for _, p := range dbPacks {
			for _, item := range p.Items {
				fid := extractMediaFileIDFromURLAPI(item.MediaURL)
				if fid == "" {
					continue
				}
				mf, mErr := s.store.GetMediaFile(ctx, fid)
				if mErr != nil || mf == nil {
					missingDB = append(missingDB, fid)
					continue
				}
				absPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(mf.StorageKey))
				if _, statErr := os.Stat(absPath); statErr != nil && !mf.OSSSynced {
					missingDB = append(missingDB, fid)
				}
			}
		}
		if len(missingDB) > 0 {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "stickers:db_pack_files_missing",
				Severity:          "P1",
				Category:          "stickers",
				Title:             fmt.Sprintf("数据库贴纸包存在 %d 个缺失媒体文件", len(missingDB)),
				Summary:           "部分自定义贴纸引用的底层文件在磁盘上不存在，客户端会显示空白贴纸。",
				RootCause:         "媒体清理或迁移未同步自定义贴纸引用文件。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "",
				SampleJSON:        mustMarshalSample(map[string]any{"missing_file_ids": missingDB[:minIntAPI(len(missingDB), 10)]}),
			})
		}
	}
	return findings, "builtin + DB sticker assets checked"
}

// Probe 4: avatar_integrity — check avatar files on disk/OSS, derivatives (_m/poster/thumb), and mtproto_file_ids.
func (s *Server) probeAvatarIntegrity(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	users, _ := s.store.ListAllUsersForSync(ctx, 200)

	missingDisk := 0
	missingDeriv := 0
	missingFileIDMap := 0
	sampleMissing := make([]string, 0, 5)
	sampleDeriv := make([]string, 0, 5)
	seenFIDs := make(map[string]struct{})

	checkAvatarFile := func(avatarURL string) {
		fid := extractMediaFileIDFromURLAPI(avatarURL)
		if fid == "" {
			return
		}
		if _, dup := seenFIDs[fid]; dup {
			return
		}
		seenFIDs[fid] = struct{}{}
		mf, err := s.store.GetMediaFile(ctx, fid)
		if err != nil || mf == nil {
			missingDisk++
			if len(sampleMissing) < 5 {
				sampleMissing = append(sampleMissing, fid)
			}
			return
		}
		absPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(mf.StorageKey))
		if _, statErr := os.Stat(absPath); statErr != nil && !mf.OSSSynced {
			missingDisk++
			if len(sampleMissing) < 5 {
				sampleMissing = append(sampleMissing, fid)
			}
			return
		}
		mimeLower := strings.ToLower(strings.TrimSpace(mf.MimeType))
		extLower := strings.ToLower(filepath.Ext(mf.FileName))
		if strings.HasPrefix(mimeLower, "video/") {
			if mf.PosterKey == "" {
				missingDeriv++
				if len(sampleDeriv) < 5 {
					sampleDeriv = append(sampleDeriv, fid)
				}
			}
		} else if mimeLower != "image/gif" && mimeLower != "image/svg+xml" && extLower != ".gif" && extLower != ".svg" {
			if mf.ThumbKey == "" || mf.ThumbDataURI == "" {
				missingDeriv++
				if len(sampleDeriv) < 5 {
					sampleDeriv = append(sampleDeriv, fid)
				}
			}
		}
		if has, _ := s.store.HasMTProtoFileID(ctx, fid); !has {
			// Only flag missing mapping when MTProto gateway hooks are active.
			if h := s.getInspectorHooks(); h.DeterministicFileID != nil {
				missingFileIDMap++
			}
		}
	}

	for _, u := range users {
		if u.AvatarURL != "" {
			checkAvatarFile(u.AvatarURL)
		}
	}
	if recentMedia, err := s.store.ListRecentMediaFiles(ctx, 100); err == nil {
		for _, mf := range recentMedia {
			if mf.Kind == "avatar" {
				checkAvatarFile("/api/v1/media/" + mf.FileID)
			}
		}
	}

	if missingDisk > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "avatar:disk_files_missing",
			Severity:          "P1",
			Category:          "avatar",
			Title:             fmt.Sprintf("检测到 %d 个头像原文件在磁盘上缺失", missingDisk),
			Summary:           "用户或群组头像引用的媒体文件在磁盘丢失，客户端可能渲染为纯色占位。",
			RootCause:         "磁盘文件被外部误删或未随数据库备份迁移。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"missing_count": missingDisk, "samples": sampleMissing}),
		})
	}
	if missingDeriv > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "avatar:missing_derivatives",
			Severity:          "P2",
			Category:          "avatar",
			Title:             fmt.Sprintf("检测到 %d 个头像缺少缩略图或视频封面衍生图", missingDeriv),
			Summary:           "部分头像缺少 _m.jpg / StrippedThumb / 视频封面，可能影响 iOS/桌面端加载速度。",
			RootCause:         "历史上传的头像尚未生成三层金字塔缩略图或视频封面。",
			AffectedPlatforms: "ios,android,windows,web",
			RepairAction:      "repair_media_derivatives",
			SampleJSON:        mustMarshalSample(map[string]any{"missing_deriv_count": missingDeriv, "samples": sampleDeriv}),
		})
	}
	if missingFileIDMap > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "avatar:missing_mtproto_file_ids",
			Severity:          "P2",
			Category:          "avatar",
			Title:             fmt.Sprintf("检测到 %d 个头像缺少 mtproto_file_ids 映射", missingFileIDMap),
			Summary:           "部分头像未持久化写入 mtproto_file_ids 映射表，服务重启后原生端首次拉取需走回退。",
			RootCause:         "仅通过 REST 上传的头像尚未同步写入 MTProto 文件 ID 映射。",
			AffectedPlatforms: "ios,android,windows",
			RepairAction:      "reindex_mtproto_msg_ids",
			SampleJSON:        mustMarshalSample(map[string]any{"missing_file_id_map": missingFileIDMap}),
		})
	}
	return findings, "avatar files, thumbnails & file ID mappings inspected"
}

// Probe 5: stun_udp_probe — real UDP RFC 5389 STUN Binding Request (0x2112A442) against coturn.
func (s *Server) probeSTUNUDP(ctx context.Context) ([]models.InspectorFinding, string) {
	host := strings.TrimSpace(s.cfg.TURNHost)
	if host == "" {
		return nil, "TURNHost not configured; STUN probe skipped"
	}
	port := s.cfg.TURNPort
	if port <= 0 {
		port = 3478
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if err := ProbeSTUNServerUDP(ctx, addr, 2*time.Second); err != nil {
		return []models.InspectorFinding{{
			Fingerprint:       "voice_call:stun_udp_unreachable",
			Severity:          "P0",
			Category:          "voice_call",
			Title:             fmt.Sprintf("coturn UDP STUN 握手失败（%s）", addr),
			Summary:           "RFC 5389 STUN Binding 探测未收到有效魔数 0x2112A442 应答：" + err.Error(),
			RootCause:         "coturn 服务未启动、防火墙 UDP 端口被拦截或认证配置错误。",
			AffectedPlatforms: "ios,android,windows,web",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"addr": addr, "error": err.Error()}),
		}}, "STUN UDP failed: " + err.Error()
	}
	return nil, "STUN UDP RFC 5389 verified against " + addr
}

// ProbeSTUNServerUDP sends an RFC 5389 STUN Binding Request over UDP and validates the 0x2112A442 response.
func ProbeSTUNServerUDP(ctx context.Context, addr string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "udp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	// Build 20-byte RFC 5389 STUN Binding Request
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequest)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	if _, err := rand.Read(req[8:20]); err != nil {
		return err
	}
	if _, err := conn.Write(req); err != nil {
		return err
	}

	resp := make([]byte, 512)
	n, err := conn.Read(resp)
	if err != nil {
		return err
	}
	if n < 20 {
		return fmt.Errorf("stun response too short (%d bytes)", n)
	}
	msgType := binary.BigEndian.Uint16(resp[0:2])
	cookie := binary.BigEndian.Uint32(resp[4:8])
	if msgType != stunBindingSuccess {
		return fmt.Errorf("unexpected stun msg type 0x%04x", msgType)
	}
	if cookie != stunMagicCookie {
		return fmt.Errorf("invalid stun magic cookie 0x%08x", cookie)
	}
	if !bytes.Equal(resp[8:20], req[8:20]) {
		return fmt.Errorf("stun transaction id mismatch")
	}
	return nil
}

// Probe 6: route_and_qr_signing — verify Ed25519 SignedRoutesFile & JWT/QR signing secret.
func (s *Server) probeRouteAndQRSigning(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	if len(strings.TrimSpace(s.cfg.JWTSecret)) < 16 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "route_qr:weak_signing_secret",
			Severity:          "P1",
			Category:          "security",
			Title:             "JWT/二维码签名密钥长度不足 16 字节",
			Summary:           "JWT_SECRET 长度偏短，可能降低好友二维码与会话令牌的签名强度。",
			RootCause:         "未配置足够随机熵的 JWT_SECRET。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "",
		})
	}
	if path := strings.TrimSpace(s.cfg.SignedRoutesFile); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "route_qr:signed_routes_unreadable",
				Severity:          "P1",
				Category:          "routing",
				Title:             "Ed25519 签名路由清单文件不可读",
				Summary:           fmt.Sprintf("读取 SIGNED_ROUTES_FILE(%s) 失败：%v", path, err),
				RootCause:         "签名路由文件不存在或容器挂载丢失。",
				AffectedPlatforms: "ios,android,windows,web",
				RepairAction:      "refresh_routes_and_oss_sync",
				SampleJSON:        mustMarshalSample(map[string]any{"path": path, "error": err.Error()}),
			})
		} else {
			var manifest routesign.SignedManifest
			if jErr := json.Unmarshal(raw, &manifest); jErr != nil {
				findings = append(findings, models.InspectorFinding{
					Fingerprint:       "route_qr:signed_routes_invalid_json",
					Severity:          "P1",
					Category:          "routing",
					Title:             "Ed25519 签名路由清单 JSON 格式损坏",
					Summary:           "解析签名路由 JSON 失败：" + jErr.Error(),
					RootCause:         "路由文件写入不完整或格式错误。",
					AffectedPlatforms: "ios,android,windows,web",
					RepairAction:      "refresh_routes_and_oss_sync",
				})
			} else if pubKey := strings.TrimSpace(s.routeSignPublicKey()); pubKey != "" {
				if _, vErr := routesign.Verify(&manifest, pubKey, time.Now().UTC()); vErr != nil {
					findings = append(findings, models.InspectorFinding{
						Fingerprint:       "route_qr:ed25519_verify_failed",
						Severity:          "P0",
						Category:          "routing",
						Title:             "Ed25519 路由清单签名校验失败或已过期",
						Summary:           "routesign.Verify 返回错误：" + vErr.Error(),
						RootCause:         "路由签名已过期、公钥不匹配或文件被篡改。",
						AffectedPlatforms: "ios,android,windows,web",
						RepairAction:      "refresh_routes_and_oss_sync",
						SampleJSON:        mustMarshalSample(map[string]any{"error": vErr.Error()}),
					})
				}
			}
		}
	}
	return findings, "route Ed25519 signature & QR signing readiness verified"
}

// Probe 7: session_authkey_consistency — check stale unconfirmed >24h & ghost MTProto sessions.
func (s *Server) probeSessionAuthKeyConsistency(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	stats, err := s.store.GetSessionConsistencyStats(ctx, 24*time.Hour)
	if err != nil {
		return nil, "session consistency skipped: " + err.Error()
	}
	if stats.StaleUnconfirmedSessions > 0 || stats.GhostMTSessions > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "sessions:stale_unconfirmed_or_ghost",
			Severity:          "P2",
			Category:          "sessions",
			Title:             fmt.Sprintf("检测到 %d 个超期未确认会话与 %d 个幽灵会话", stats.StaleUnconfirmedSessions, stats.GhostMTSessions),
			Summary:           "存在超过 24 小时未确认登录会话或无绑定密钥的幽灵 MTProto 会话，可一键安全清理（绝不触碰任何已确认设备）。",
			RootCause:         "用户登录未确认即关闭客户端，或历史退登未彻底清理会话记录。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "prune_stale_unconfirmed_sessions",
			SampleJSON:        mustMarshalSample(stats),
		})
	}
	return findings, fmt.Sprintf("confirmed=%d stale_unconfirmed=%d ghost=%d", stats.ConfirmedSessions, stats.StaleUnconfirmedSessions, stats.GhostMTSessions)
}

// Probe 8: cdn_variant_isolation — verify /orig, /m, /x, /poster produce distinct paths & HMAC signatures.
func (s *Server) probeCDNVariantIsolation(_ context.Context) ([]models.InspectorFinding, string) {
	uOrig := s.signMediaURL("probe_variant_test", "")
	uM := s.signMediaURL("probe_variant_test", "m")
	uX := s.signMediaURL("probe_variant_test", "x")
	uPoster := s.signMediaURL("probe_variant_test", "poster")

	distinct := map[string]struct{}{
		uOrig:   {},
		uM:      {},
		uX:      {},
		uPoster: {},
	}
	hasPaths := strings.Contains(uOrig, "/orig?") &&
		strings.Contains(uM, "/m?") &&
		strings.Contains(uX, "/x?") &&
		strings.Contains(uPoster, "/poster?")

	if len(distinct) != 4 || !hasPaths {
		return []models.InspectorFinding{{
			Fingerprint:       "cdn:variant_url_collision",
			Severity:          "P0",
			Category:          "cdn",
			Title:             "CDN 媒体变体 URL 隔离异常（存在串图风险）",
			Summary:           "signMediaURL 生成的 /orig /m /x /poster 地址未完全区分路径或签名。",
			RootCause:         "CDN 缓存路径变体拼接逻辑被破坏。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "warm_cdn_media_cache",
			SampleJSON:        mustMarshalSample(map[string]string{"orig": uOrig, "m": uM, "x": uX, "poster": uPoster}),
		}}, "CDN variant collision detected"
	}
	return nil, "CDN /orig /m /x /poster path & HMAC isolation verified"
}

// Probe 9: db_health_and_bloat — PG pool saturation, >5s slow queries, dead tuples, watchdog_runs & pts_log bloat.
func (s *Server) probeDBHealthAndBloat(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	m, err := s.store.GetDBHealthMetrics(ctx)
	if err != nil {
		return nil, "db health skipped: " + err.Error()
	}
	if m.Engine == "postgres" && m.MaxConns > 1 && float64(m.OpenConns)/float64(m.MaxConns) > 0.85 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "db:pool_near_saturation",
			Severity:          "P0",
			Category:          "database",
			Title:             fmt.Sprintf("数据库连接池水位过高（%d/%d）", m.OpenConns, m.MaxConns),
			Summary:           "活跃连接占比超过 85%，高并发下可能出现请求排队超时。",
			RootCause:         "慢查询占用连接或并发流量突增。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "db_maintenance_safe",
			SampleJSON:        mustMarshalSample(m),
		})
	}
	if m.SlowQueryCount > 0 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "db:slow_queries_active",
			Severity:          "P1",
			Category:          "database",
			Title:             fmt.Sprintf("发现 %d 条执行超过 5 秒的慢查询", m.SlowQueryCount),
			Summary:           "PostgreSQL 当前存在耗时 >5s 的活跃查询，可能拖慢聊天加载。",
			RootCause:         "统计信息陈旧或索引缺失。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "db_maintenance_safe",
			SampleJSON:        mustMarshalSample(m),
		})
	}
	if m.MaxDeadTupleRatio > 0.25 || m.OldWatchdogRuns > 500 || m.OldPtsLogRows > 10000 {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "db:bloat_or_old_logs",
			Severity:          "P2",
			Category:          "database",
			Title:             "数据库存在历史巡检/PTS 日志膨胀或死元组偏高",
			Summary:           fmt.Sprintf("死元组比例 %.1f%%，超 30 天巡检记录 %d 条，超 30 天 PTS 日志 %d 条，可安全无锁清理。", m.MaxDeadTupleRatio*100, m.OldWatchdogRuns, m.OldPtsLogRows),
			RootCause:         "历史运行日志持续累积，建议执行无锁分批清理与 ANALYZE。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "db_maintenance_safe",
			SampleJSON:        mustMarshalSample(m),
		})
	}
	return findings, fmt.Sprintf("pool=%d/%d slow=%d dead_ratio=%.3f", m.OpenConns, m.MaxConns, m.SlowQueryCount, m.MaxDeadTupleRatio)
}

// Probe 10: mtproto_framing_loopback — verifies server-side Abridged QuickAck (0x80) and PaddedIntermediate (0..15B) framing.
func (s *Server) probeMTProtoFramingLoopback(ctx context.Context) ([]models.InspectorFinding, string) {
	h := s.getInspectorHooks()
	if h.ProbeMTProtoFraming == nil {
		return nil, "mtproto framing hook not wired (standalone API mode)"
	}
	ok, detail := h.ProbeMTProtoFraming(ctx)
	if !ok {
		return []models.InspectorFinding{{
			Fingerprint:       "mtproto:framing_loopback_failed",
			Severity:          "P0",
			Category:          "mtproto",
			Title:             "MTProto 帧编解码回环自检失败（QuickAck / PaddedIntermediate）",
			Summary:           detail,
			RootCause:         "服务端 Abridged QuickAck (0x80) 或 PaddedIntermediate (0..15B) 帧处理异常，可能导致 iOS/Android 连接卡死或断流。",
			AffectedPlatforms: "ios,android,windows",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"detail": detail}),
		}}, detail
	}
	return nil, detail
}

// Probe 11: rest_mtproto_text_parity — verifies REST {"content":"..."} payloads normalize to non-empty text for MTProto clients.
func (s *Server) probeRestMTProtoTextParity(ctx context.Context) ([]models.InspectorFinding, string) {
	p := map[string]any{"type": models.MsgTypeText, "content": "round12_probe_text"}
	normalizeMessageTextPayload(p)
	if got, _ := p["text"].(string); got != "round12_probe_text" {
		return []models.InspectorFinding{{
			Fingerprint:       "parity:rest_content_norm_failed",
			Severity:          "P0",
			Category:          "parity",
			Title:             "REST content -> text 标准化失败",
			Summary:           "Web/REST 发送的 content 字段未能规范化为 text 字段，原生端可能渲染为空白气泡。",
			RootCause:         "normalizeMessageTextPayload 未正确回填 text。",
			AffectedPlatforms: "web,windows,android,ios",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"got": got}),
		}}, "rest normalize failed"
	}
	if h := s.getInspectorHooks(); h.ProbeTextParity != nil {
		if ok, detail := h.ProbeTextParity(ctx); !ok {
			return []models.InspectorFinding{{
				Fingerprint:       "parity:mtproto_map_audit_text_failed",
				Severity:          "P0",
				Category:          "parity",
				Title:             "MTProto mapAuditMessage 跨端文本回退失败",
				Summary:           detail,
				RootCause:         "MTProto mapAuditMessage 未读取历史消息的 content/caption 字段。",
				AffectedPlatforms: "windows,android,ios",
				RepairAction:      "",
				SampleJSON:        mustMarshalSample(map[string]any{"detail": detail}),
			}}, detail
		}
	}
	return nil, "rest content->text and mtproto mapAuditMessage parity verified"
}

// Probe 12: reconnect_device_metadata — verifies device display sanitization & reconnect session metadata preservation.
func (s *Server) probeReconnectDeviceMetadata(ctx context.Context) ([]models.InspectorFinding, string) {
	dev, plat := SanitizeDeviceDisplay("go1.26.0", "linux", "unknownAndroid")
	low := strings.ToLower(dev + " " + plat)
	if strings.Contains(low, "go1.") || strings.Contains(low, "linux") || strings.Contains(low, "unknownandroid") {
		return []models.InspectorFinding{{
			Fingerprint:       "auth:device_sanitize_leak",
			Severity:          "P1",
			Category:          "auth",
			Title:             "设备名技术词汇脱敏未生效",
			Summary:           fmt.Sprintf("SanitizeDeviceDisplay 仍返回技术词汇: device=%q platform=%q", dev, plat),
			RootCause:         "SanitizeDeviceDisplay 规则不完整。",
			AffectedPlatforms: "ios,android,windows,web",
			RepairAction:      "",
			SampleJSON:        mustMarshalSample(map[string]any{"device": dev, "platform": plat}),
		}}, "sanitize check failed"
	}
	if h := s.getInspectorHooks(); h.ProbeReconnectDeviceMeta != nil {
		if ok, detail := h.ProbeReconnectDeviceMeta(ctx); !ok {
			return []models.InspectorFinding{{
				Fingerprint:       "auth:reconnect_device_meta_loss",
				Severity:          "P1",
				Category:          "auth",
				Title:             "断线重连后设备元数据或平台 API ID 识别异常",
				Summary:           detail,
				RootCause:         "重连会话未从 DB/authKeyEntry 回填设备名或 Windows apiID 被误覆盖。",
				AffectedPlatforms: "windows,android,ios",
				RepairAction:      "prune_stale_unconfirmed_sessions",
				SampleJSON:        mustMarshalSample(map[string]any{"detail": detail}),
			}}, detail
		}
	}
	return nil, "device display sanitization and reconnect metadata retention verified"
}

// Probe 13: media_oss_cdn_and_assets — checks OSS store connectivity (if configured), CDN signed URLs, and emoji assets.
func (s *Server) probeMediaOSSCDNAndAssets(ctx context.Context) ([]models.InspectorFinding, string) {
	var findings []models.InspectorFinding
	signed := s.SignMediaURL("probe_file_id", "orig")
	if !strings.Contains(signed, "sig=") || !strings.Contains(signed, "exp=") {
		findings = append(findings, models.InspectorFinding{
			Fingerprint:       "media:cdn_signing_broken",
			Severity:          "P1",
			Category:          "media",
			Title:             "媒体 CDN 签名 URL 生成异常",
			Summary:           "SignMediaURL 未产出有效的 exp/sig 签名参数。",
			RootCause:         "JWTSecret 或媒体签名配置异常。",
			AffectedPlatforms: "web,ios,android,windows",
			RepairAction:      "warm_cdn_media_cache",
			SampleJSON:        mustMarshalSample(map[string]any{"sample_url": signed}),
		})
	}
	ossStatus := "disabled"
	if ossStore := s.getMediaOSS(); ossStore != nil {
		ossStatus = "configured"
		checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		_, _, _, hErr := ossStore.HeadObject(checkCtx, "_health_probe_nonexistent")
		cancel()
		if hErr != nil {
			ossStatus = "error"
			findings = append(findings, models.InspectorFinding{
				Fingerprint:       "media:oss_unreachable",
				Severity:          "P1",
				Category:          "media",
				Title:             "媒体 OSS 对象存储连通性检查失败",
				Summary:           fmt.Sprintf("OSS HEAD 探针失败: %v", hErr),
				RootCause:         "OSS 凭证、Endpoint 或网络连通性异常。",
				AffectedPlatforms: "web,ios,android,windows",
				RepairAction:      "refresh_routes_and_oss_sync",
				SampleJSON:        mustMarshalSample(map[string]any{"error": hErr.Error()}),
			})
		}
	}
	emojiStatus := "not_applicable"
	if wd := strings.TrimSpace(s.cfg.WebDistDir); wd != "" {
		emojiDir := filepath.Join(wd, "img-apple-64")
		if info, err := os.Stat(emojiDir); err == nil && info.IsDir() {
			if entries, rErr := os.ReadDir(emojiDir); rErr == nil && len(entries) > 0 {
				emojiStatus = fmt.Sprintf("ok(%d)", len(entries))
			} else {
				emojiStatus = "empty"
				findings = append(findings, models.InspectorFinding{
					Fingerprint:       "assets:emoji_apple64_empty",
					Severity:          "P2",
					Category:          "assets",
					Title:             "Web 端苹果高清表情包目录 (img-apple-64) 为空",
					Summary:           "WEB_DIST_DIR/img-apple-64 中无表情资源文件，可能导致表情面板退回系统字体。",
					RootCause:         "前端构建产物未打包 img-apple-64 资源。",
					AffectedPlatforms: "web",
					RepairAction:      "",
					SampleJSON:        mustMarshalSample(map[string]any{"dir": emojiDir}),
				})
			}
		} else {
			emojiStatus = "missing"
		}
	}
	return findings, fmt.Sprintf("cdn_sign=ok oss=%s emoji=%s", ossStatus, emojiStatus)
}

// ==================== 7 Strictly Whitelisted Safe Repair Actions ====================

func (s *Server) executeRepairAction(ctx context.Context, action string, dryRun bool) (preview map[string]any, result map[string]any, err error) {
	switch action {
	case "repair_media_derivatives":
		files, fErr := s.store.ListMediaFilesForBackfill(ctx, 500)
		if fErr != nil {
			return nil, nil, fErr
		}
		preview = map[string]any{
			"candidates": len(files),
			"limit":      500,
		}
		if dryRun {
			return preview, map[string]any{"dry_run": true, "would_repair": len(files)}, nil
		}
		updated, skipped, failed := 0, 0, 0
		for i := range files {
			mf := files[i]
			rel := filepath.ToSlash(filepath.Clean(mf.StorageKey))
			if rel == "" || strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, "/") {
				skipped++
				continue
			}
			absPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(rel))
			tmpDownloadPath := ""
			if _, stErr := os.Stat(absPath); stErr != nil {
				// W24-04: If local file was evicted/missing but OSSSynced, download from OSS to a temp file,
				// generate derivatives, upload derivatives to OSS, and clean up temp files!
				ossStore := s.getMediaOSS()
				if !mf.OSSSynced || ossStore == nil {
					skipped++
					continue
				}
				ext := filepath.Ext(rel)
				tmpF, tErr := os.CreateTemp("", "fdb-repair-*"+ext)
				if tErr != nil {
					failed++
					continue
				}
				tmpDownloadPath = tmpF.Name()
				_ = tmpF.Close()
				if dlErr := ossStore.DownloadToLocalCache(ctx, rel, tmpDownloadPath); dlErr != nil {
					_ = os.Remove(tmpDownloadPath)
					failed++
					continue
				}
				absPath = tmpDownloadPath
			}
			ext := filepath.Ext(rel)
			blobBaseRel := strings.TrimSuffix(rel, ext)
			kindLower := strings.ToLower(strings.TrimSpace(mf.Kind))
			mimeLower := strings.ToLower(strings.TrimSpace(mf.MimeType))
			changed := false
			isVideo := strings.HasPrefix(mimeLower, "video/") || kindLower == "video" || kindLower == "video_note"
			isImage := !isVideo && (strings.HasPrefix(mimeLower, "image/") || kindLower == "image" || kindLower == "avatar") && mimeLower != "image/gif" && mimeLower != "image/svg+xml"
			var newlyGeneratedKeys []string
			if isImage {
				if tk, pk, uri, wPx, hPx, ok := GenerateImagePyramid(absPath, s.cfg.MediaDir, blobBaseRel); ok {
					if tk != "" && mf.ThumbKey == "" {
						mf.ThumbKey = tk
						if st, sErr := os.Stat(filepath.Join(s.cfg.MediaDir, filepath.FromSlash(tk))); sErr == nil {
							mf.ThumbSizeBytes = st.Size()
						}
						newlyGeneratedKeys = append(newlyGeneratedKeys, tk)
						changed = true
					}
					if pk != "" && mf.PreviewKey == "" {
						mf.PreviewKey = pk
						if st, sErr := os.Stat(filepath.Join(s.cfg.MediaDir, filepath.FromSlash(pk))); sErr == nil {
							mf.PreviewSizeBytes = st.Size()
						}
						newlyGeneratedKeys = append(newlyGeneratedKeys, pk)
						changed = true
					}
					if uri != "" && mf.ThumbDataURI == "" {
						mf.ThumbDataURI = uri
						changed = true
					}
					if wPx > 0 && mf.Width <= 0 {
						mf.Width = wPx
						changed = true
					}
					if hPx > 0 && mf.Height <= 0 {
						mf.Height = hPx
						changed = true
					}
				}
			} else if isVideo {
				// P0-5: Keep original mf.StorageKey and mf.SizeBytes immutable for MTProto upload.getFile!
				unlockKey := lockVideoStorageKey(mf.StorageKey)
				vres := ProcessUploadedVideo(ctx, s.cfg.MediaDir, blobBaseRel+"_faststart", mf.StorageKey, absPath, mf.FileName, mf.PosterKey != "")
				unlockKey()
				if vres != nil {
					if vres.StorageKey != "" && vres.StorageKey != mf.StorageKey && vres.StorageKey != mf.TranscodedKey {
						mf.TranscodedKey = vres.StorageKey
						newlyGeneratedKeys = append(newlyGeneratedKeys, vres.StorageKey)
						changed = true
					}
					if vres.Width > 0 && mf.Width <= 0 {
						mf.Width = vres.Width
						changed = true
					}
					if vres.Height > 0 && mf.Height <= 0 {
						mf.Height = vres.Height
						changed = true
					}
					if vres.DurationMS > 0 && mf.DurationMS <= 0 {
						mf.DurationMS = vres.DurationMS
						changed = true
					}
					if vres.PosterKey != "" && mf.PosterKey == "" {
						mf.PosterKey = vres.PosterKey
						if st, sErr := os.Stat(filepath.Join(s.cfg.MediaDir, filepath.FromSlash(vres.PosterKey))); sErr == nil {
							mf.PosterSizeBytes = st.Size()
						}
						newlyGeneratedKeys = append(newlyGeneratedKeys, vres.PosterKey)
						changed = true
					}
					if vres.ThumbDataURI != "" && mf.ThumbDataURI == "" {
						mf.ThumbDataURI = vres.ThumbDataURI
						changed = true
					}
					if vres.FastStartReady && !mf.FastStartReady {
						mf.FastStartReady = true
						changed = true
					}
				}
			} else if kindLower == "voice" && mf.DurationMS <= 0 {
				if dur := ProbeAudioDurationMS(absPath); dur > 0 {
					mf.DurationMS = dur
					changed = true
				}
			}
			if tmpDownloadPath != "" {
				_ = os.Remove(tmpDownloadPath)
			}
			if !changed {
				skipped++
				continue
			}
			// Upload newly generated derivatives to OSS synchronously when repaired from an OSS-backed source.
			if tmpDownloadPath != "" {
				if ossStore := s.getMediaOSS(); ossStore != nil {
					for _, dk := range newlyGeneratedKeys {
						dAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(dk))
						ct := "image/jpeg"
						if strings.HasSuffix(strings.ToLower(dk), ".mp4") {
							ct = "video/mp4"
						}
						if pErr := ossStore.PutFile(ctx, dk, dAbs, ct); pErr == nil && mf.LocalEvicted {
							_ = os.Remove(dAbs)
						}
					}
				}
			}
			if uErr := s.store.UpdateMediaFileMetadata(ctx, &mf); uErr != nil {
				failed++
				continue
			}
			s.populateMediaURLs(&mf)
			s.mediaCache.Put(&mf)
			BroadcastMediaUpdated(&mf)
			if tmpDownloadPath == "" {
				s.SyncMediaFileToOSS(ctx, &mf)
			}
			updated++
		}
		return preview, map[string]any{"scanned": len(files), "updated": updated, "skipped": skipped, "failed": failed}, nil

	case "reindex_mtproto_msg_ids":
		missingMsgs, _ := s.store.CountMissingMTProtoMsgIDs(ctx)
		_, fileMap, mediaIDs, _ := s.store.ListMTProtoIDMappings(ctx)
		missingFiles := 0
		for _, mid := range mediaIDs {
			if _, ok := fileMap[mid]; !ok {
				missingFiles++
			}
		}
		preview = map[string]any{
			"missing_msg_ids":  missingMsgs,
			"missing_file_ids": missingFiles,
		}
		if dryRun {
			return preview, map[string]any{"dry_run": true, "would_reindex_msgs": missingMsgs, "would_reindex_files": missingFiles}, nil
		}
		reindexedMsgs, rErr := s.store.ReindexMissingMTProtoMsgIDs(ctx)
		if rErr != nil {
			return preview, nil, rErr
		}
		hooks := s.getInspectorHooks()
		reindexedFiles := 0
		for _, mid := range mediaIDs {
			if _, ok := fileMap[mid]; !ok {
				var tgFID int64
				if hooks.DeterministicFileID != nil {
					tgFID = hooks.DeterministicFileID(mid)
				} else {
					tgFID = deterministicFileIDForInspector(mid)
				}
				if err := s.store.UpsertMTProtoFileID(ctx, tgFID, mid); err == nil {
					reindexedFiles++
				}
			}
		}
		if hooks.ReloadIDMap != nil {
			hooks.ReloadIDMap(ctx)
		}
		return preview, map[string]any{"reindexed_msgs": reindexedMsgs, "reindexed_files": reindexedFiles}, nil

	case "prune_stale_unconfirmed_sessions":
		stale, ghost, pErr := s.store.PruneStaleUnconfirmedAndGhostSessions(ctx, 24*time.Hour, dryRun)
		if pErr != nil {
			return nil, nil, pErr
		}
		preview = map[string]any{
			"stale_unconfirmed_sessions": stale,
			"ghost_mtproto_sessions":     ghost,
			"confirmed_sessions_touched": 0,
		}
		return preview, map[string]any{
			"dry_run":                    dryRun,
			"pruned_stale_unconfirmed":   stale,
			"pruned_ghost_mtproto":       ghost,
			"confirmed_sessions_touched": 0,
		}, nil

	case "refresh_routes_and_oss_sync":
		routeFile := strings.TrimSpace(s.cfg.SignedRoutesFile)
		preview = map[string]any{
			"signed_routes_file": routeFile,
			"configured":         routeFile != "",
		}
		if dryRun {
			return preview, map[string]any{"dry_run": true, "would_reload_routes": routeFile != ""}, nil
		}
		reloaded := false
		if h := s.getInspectorHooks(); h.RefreshRoutes != nil {
			reloaded = h.RefreshRoutes()
		}
		return preview, map[string]any{"routes_reloaded": reloaded, "signed_routes_file": routeFile}, nil

	case "warm_cdn_media_cache":
		recent, _ := s.store.ListRecentMediaFiles(ctx, 50)
		preview = map[string]any{
			"recent_media_count": len(recent),
			"cdn_base_url":       s.cfg.MediaCDNBaseURL,
		}
		if dryRun {
			return preview, map[string]any{"dry_run": true, "would_warm": len(recent)}, nil
		}
		warmedRAM := 0
		warmedCDN := 0
		httpClient := &http.Client{Timeout: 3 * time.Second}
		for i := range recent {
			mf := recent[i]
			s.populateMediaURLs(&mf)
			s.mediaCache.Put(&mf)
			warmedRAM++
			if strings.TrimSpace(s.cfg.MediaCDNBaseURL) != "" && mf.PreviewURL != "" && warmedCDN < 12 {
				req, err := http.NewRequestWithContext(ctx, http.MethodHead, mf.PreviewURL, nil)
				if err == nil {
					if resp, rErr := httpClient.Do(req); rErr == nil {
						_ = resp.Body.Close()
						if resp.StatusCode >= 200 && resp.StatusCode < 400 {
							warmedCDN++
						}
					}
				}
			}
		}
		return preview, map[string]any{"warmed_ram": warmedRAM, "warmed_cdn": warmedCDN}, nil

	case "cleanup_stuck_upload_temps":
		mediaDir := strings.TrimSpace(s.cfg.MediaDir)
		if mediaDir == "" {
			mediaDir = "./data/media"
		}
		count, bytesFreed := scanStaleUploadTempFiles(mediaDir, 30*time.Minute)
		preview = map[string]any{
			"stale_temp_files": count,
			"bytes_reclaimable": bytesFreed,
		}
		if dryRun {
			return preview, map[string]any{"dry_run": true, "would_delete_files": count, "would_reclaim_bytes": bytesFreed}, nil
		}
		removed, reclaimed := removeStaleUploadTempFiles(mediaDir, 30*time.Minute)
		sweptMem := 0
		if h := s.getInspectorHooks(); h.SweepUploadTemps != nil {
			sweptMem = h.SweepUploadTemps()
		}
		return preview, map[string]any{"deleted_files": removed, "reclaimed_bytes": reclaimed, "swept_mem_uploads": sweptMem}, nil

	case "db_maintenance_safe":
		prunedW, prunedP, analyzed, mErr := s.store.RunSafeDBMaintenance(ctx, 30, dryRun)
		if mErr != nil {
			return nil, nil, mErr
		}
		preview = map[string]any{
			"old_watchdog_runs": prunedW,
			"old_pts_log_rows":  prunedP,
			"will_analyze":      true,
		}
		return preview, map[string]any{
			"dry_run":             dryRun,
			"pruned_watchdog_runs": prunedW,
			"pruned_pts_log_rows": prunedP,
			"analyzed":            analyzed,
		}, nil

	default:
		return nil, nil, fmt.Errorf("unsupported repair action: %s", action)
	}
}

// ==================== 6 Admin Inspector HTTP Endpoints ====================

func (s *Server) buildInspectorSummary(ctx context.Context) models.InspectorSummary {
	openFindings, _ := s.store.ListInspectorFindings(ctx, "open", "", "", 500)
	var openP0, openP1, openP2 int
	autoRepairable := 0
	codeDefects := 0
	failingProbes := map[string]struct{}{}
	for _, f := range openFindings {
		switch strings.ToUpper(strings.TrimSpace(f.Severity)) {
		case "P0":
			openP0++
		case "P1":
			openP1++
		default:
			openP2++
		}
		if strings.TrimSpace(f.RepairAction) != "" && isAllowedRepairAction(strings.TrimSpace(f.RepairAction)) {
			autoRepairable++
		} else {
			codeDefects++
		}
		if f.ProbeKey != "" {
			failingProbes[f.ProbeKey] = struct{}{}
		}
	}
	s.inspectorMu.RLock()
	lastScan := s.inspectorLastScanAt
	s.inspectorMu.RUnlock()

	failing := len(failingProbes)
	healthy := len(inspectorAllProbeKeys) - failing
	if healthy < 0 {
		healthy = 0
	}
	status := "healthy"
	if openP0 > 0 {
		status = "critical"
	} else if len(openFindings) > 0 {
		status = "degraded"
	}
	return models.InspectorSummary{
		Status:              status,
		OpenTotal:           len(openFindings),
		OpenP0:              openP0,
		OpenP1:              openP1,
		OpenP2:              openP2,
		AutoRepairableCount: autoRepairable,
		CodeDefectCount:     codeDefects,
		LastScanAt:          lastScan,
		ProbesTotal:         len(inspectorAllProbeKeys),
		ProbesHealthy:       healthy,
		ProbesFailing:       failing,
	}
}

// GET /api/v1/admin/inspector/summary
func (s *Server) handleAdminInspectorSummary(w http.ResponseWriter, r *http.Request) {
	summary := s.buildInspectorSummary(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"status":                summary.Status,
		"open_total":            summary.OpenTotal,
		"open_count":            summary.OpenTotal,
		"open_p0":               summary.OpenP0,
		"open_p1":               summary.OpenP1,
		"open_p2":               summary.OpenP2,
		"auto_repairable_count": summary.AutoRepairableCount,
		"code_defect_count":     summary.CodeDefectCount,
		"by_severity": map[string]int{
			"P0": summary.OpenP0,
			"P1": summary.OpenP1,
			"P2": summary.OpenP2,
		},
		"last_scan_at":       summary.LastScanAt,
		"probes_total":       summary.ProbesTotal,
		"probes_healthy":     summary.ProbesHealthy,
		"probes_passing":     summary.ProbesHealthy,
		"probes_failing":     summary.ProbesFailing,
		"repair_in_progress": s.inspectorRepairBusy.Load(),
		"allowed_actions":    AllowedInspectorRepairActions,
	})
}

// GET /api/v1/admin/inspector/findings
func (s *Server) handleAdminInspectorFindings(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	probeKey := strings.TrimSpace(r.URL.Query().Get("probe_key"))
	severity := strings.TrimSpace(r.URL.Query().Get("severity"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	findings, err := s.store.ListInspectorFindings(r.Context(), status, probeKey, severity, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if findings == nil {
		findings = []models.InspectorFinding{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"findings": findings,
		"summary":  s.buildInspectorSummary(r.Context()),
	})
}

// POST /api/v1/admin/inspector/findings/{id}/status
// W24-03: Allows Admin Console to resolve, ignore, or reopen any inspector finding (including client_telemetry),
// syncing mirrored telemetry_issues rows cleanly.
func (s *Server) handleAdminInspectorFindingStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid finding id")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "resolved" && status != "ignored" && status != "open" {
		writeErr(w, http.StatusBadRequest, "status 仅支持 resolved / ignored / open")
		return
	}
	updated, err := s.store.UpdateInspectorFindingStatus(r.Context(), id, status)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "finding not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.HasPrefix(updated.Fingerprint, "telemetry:") {
		tfp := strings.TrimPrefix(updated.Fingerprint, "telemetry:")
		_, _ = s.store.UpdateTelemetryIssueStatusByFingerprint(r.Context(), tfp, status)
	}
	s.recordAdminAction(r, "update_inspector_finding_status", "inspector_finding", strconv.FormatInt(id, 10), map[string]any{
		"status":      updated.Status,
		"probe_key":   updated.ProbeKey,
		"fingerprint": updated.Fingerprint,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"finding": updated,
		"summary": s.buildInspectorSummary(r.Context()),
	})
}

// POST /api/v1/admin/inspector/scan
func (s *Server) handleAdminInspectorScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Probes []string `json:"probes"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	results, err := s.RunAllInspectorProbes(r.Context(), req.Probes...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "inspector_scan", "inspector", "manual", map[string]any{
		"probes": len(results),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"scanned_at": time.Now().UTC(),
		"results":    results,
		"summary":    s.buildInspectorSummary(r.Context()),
	})
}

// POST /api/v1/admin/inspector/repair
func (s *Server) handleAdminInspectorRepair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Actions    []string `json:"actions"`
		ActionKeys []string `json:"action_keys"`
		ActionKey  string   `json:"action_key"`
		FindingIDs []int64  `json:"finding_ids"`
		DryRun     bool     `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	rawActions := make([]string, 0, len(req.Actions)+len(req.ActionKeys)+1)
	rawActions = append(rawActions, req.Actions...)
	rawActions = append(rawActions, req.ActionKeys...)
	if strings.TrimSpace(req.ActionKey) != "" {
		rawActions = append(rawActions, req.ActionKey)
	}

	// Collect requested actions from explicit actions + finding_ids
	actionSet := map[string]struct{}{}
	orderedActions := make([]string, 0, len(rawActions)+len(req.FindingIDs))
	findingIDStrs := make([]string, 0, len(req.FindingIDs))

	for _, a := range rawActions {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !isAllowedRepairAction(a) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("action %q is not in the safe repair whitelist", a))
			return
		}
		if _, dup := actionSet[a]; !dup {
			actionSet[a] = struct{}{}
			orderedActions = append(orderedActions, a)
		}
	}

	for _, fid := range req.FindingIDs {
		if fid <= 0 {
			continue
		}
		findingIDStrs = append(findingIDStrs, strconv.FormatInt(fid, 10))
		f, err := s.store.GetInspectorFinding(r.Context(), fid)
		if err != nil || f == nil {
			continue
		}
		act := strings.TrimSpace(f.RepairAction)
		if act != "" && isAllowedRepairAction(act) {
			if _, dup := actionSet[act]; !dup {
				actionSet[act] = struct{}{}
				orderedActions = append(orderedActions, act)
			}
		}
	}

	// If neither actions nor finding_ids specified, auto-select all repairable actions from open findings!
	if len(orderedActions) == 0 && len(req.Actions) == 0 && len(req.FindingIDs) == 0 {
		openFindings, _ := s.store.ListInspectorFindings(r.Context(), "open", "", "", 500)
		for _, f := range openFindings {
			act := strings.TrimSpace(f.RepairAction)
			if act != "" && isAllowedRepairAction(act) {
				if _, dup := actionSet[act]; !dup {
					actionSet[act] = struct{}{}
					orderedActions = append(orderedActions, act)
				}
			}
		}
	}

	if len(orderedActions) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"dry_run":           req.DryRun,
			"jobs":              []models.RepairJob{},
			"reverified_probes": []InspectorProbeResult{},
			"summary":           s.buildInspectorSummary(r.Context()),
			"message":           "当前没有可执行自动深度修复的异常项",
		})
		return
	}

	// Acquire global repair mutex so live repairs run strictly serially without overlap.
	if !s.inspectorRepairMu.TryLock() {
		writeErr(w, http.StatusConflict, "另一项深度修复任务正在执行，请稍后再试")
		return
	}
	s.inspectorRepairBusy.Store(true)
	defer func() {
		s.inspectorRepairBusy.Store(false)
		s.inspectorRepairMu.Unlock()
	}()

	actor := "admin"
	if claims := getClaims(r.Context()); claims != nil && claims.UID != "" {
		actor = claims.UID
	}
	findingIDsCSV := strings.Join(findingIDStrs, ",")

	jobs := make([]models.RepairJob, 0, len(orderedActions))
	probesToReverify := map[string]struct{}{}

	repairCtx, repairCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer repairCancel()

	for _, action := range orderedActions {
		created, cErr := s.store.CreateRepairJob(repairCtx, &models.RepairJob{
			ActionKey:   action,
			DryRun:      req.DryRun,
			TriggeredBy: actor,
			Status:      "running",
			FindingIDs:  findingIDsCSV,
		})
		if cErr != nil {
			writeErr(w, http.StatusInternalServerError, cErr.Error())
			return
		}

		var (
			preview map[string]any
			result  map[string]any
			runErr  error
			done    bool
		)
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					runErr = fmt.Errorf("repair panic: %v", rec)
				}
				if !done && created != nil && created.ID > 0 {
					errMsg := "repair terminated unexpectedly"
					if runErr != nil {
						errMsg = runErr.Error()
					}
					_, _ = s.store.FinishRepairJob(context.Background(), created.ID, "failed", mustMarshalSample(preview), mustMarshalSample(result), errMsg)
				}
			}()
			preview, result, runErr = s.executeRepairAction(repairCtx, action, req.DryRun)
			done = true
		}()

		previewJSON := mustMarshalSample(preview)
		resultJSON := mustMarshalSample(result)
		status := "succeeded"
		errText := ""
		if runErr != nil {
			status = "failed"
			errText = runErr.Error()
		}
		finished, fErr := s.store.FinishRepairJob(repairCtx, created.ID, status, previewJSON, resultJSON, errText)
		if fErr == nil && finished != nil {
			jobs = append(jobs, *finished)
		} else {
			created.Status = status
			created.PreviewJSON = previewJSON
			created.ResultJSON = resultJSON
			created.ErrorText = errText
			jobs = append(jobs, *created)
		}

		s.recordAdminAction(r, "inspector_repair", "repair_job", action, map[string]any{
			"job_id":  created.ID,
			"dry_run": req.DryRun,
			"status":  status,
			"preview": preview,
			"result":  result,
			"error":   errText,
		})

		if !req.DryRun && runErr == nil {
			for _, pk := range repairActionToProbes[action] {
				probesToReverify[pk] = struct{}{}
			}
		}
	}

	// Automatic post-repair re-verification of matching probes!
	reverified := make([]InspectorProbeResult, 0, len(probesToReverify))
	if !req.DryRun && len(probesToReverify) > 0 {
		keys := make([]string, 0, len(probesToReverify))
		for pk := range probesToReverify {
			keys = append(keys, pk)
		}
		sort.Strings(keys)
		for _, pk := range keys {
			reverified = append(reverified, s.RunInspectorProbe(repairCtx, pk))
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"dry_run":           req.DryRun,
		"jobs":              jobs,
		"reverified_probes": reverified,
		"summary":           s.buildInspectorSummary(repairCtx),
	})
}

// GET /api/v1/admin/inspector/jobs
func (s *Server) handleAdminInspectorJobs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	jobs, err := s.store.ListRepairJobs(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if jobs == nil {
		jobs = []models.RepairJob{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs": jobs,
	})
}

// POST /api/v1/admin/inspector/findings/{id}/ticket
func (s *Server) handleAdminInspectorFindingTicket(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid finding id")
		return
	}
	f, err := s.store.GetInspectorFinding(r.Context(), id)
	if err != nil || f == nil {
		writeErr(w, http.StatusNotFound, "finding not found")
		return
	}
	ticketID := fmt.Sprintf("FDB-INS-%05d", f.ID)
	repairMode := "代码级缺陷（需研发发版修复）"
	if strings.TrimSpace(f.RepairAction) != "" {
		repairMode = fmt.Sprintf("支持后台一键安全修复（动作：%s）", f.RepairAction)
	}
	md := fmt.Sprintf(
		"# 故障排查工单 %s\n\n"+
			"- **严重等级**: `%s`\n"+
			"- **探针 / 来源**: `%s`\n"+
			"- **分类**: `%s`\n"+
			"- **状态**: `%s`（累计触发 %d 次）\n"+
			"- **影响端**: `%s`\n"+
			"- **处置建议**: %s\n"+
			"- **指纹**: `%s`\n"+
			"- **首次发现**: `%s`\n"+
			"- **最近发现**: `%s`\n\n"+
			"## 异常摘要\n%s\n\n"+
			"## 根因定位\n%s\n\n"+
			"## 脱敏诊断样本\n```json\n%s\n```\n",
		ticketID,
		f.Severity,
		f.ProbeKey,
		f.Category,
		f.Status,
		f.OccurrenceCount,
		f.AffectedPlatforms,
		repairMode,
		f.Fingerprint,
		f.FirstSeenAt.UTC().Format(time.RFC3339),
		f.LastSeenAt.UTC().Format(time.RFC3339),
		f.Summary,
		f.RootCause,
		f.SampleJSON,
	)

	s.recordAdminAction(r, "inspector_ticket", "inspector_finding", strconv.FormatInt(f.ID, 10), map[string]any{
		"ticket_id":   ticketID,
		"fingerprint": f.Fingerprint,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"ticket_id": ticketID,
		"finding":   f,
		"markdown":  md,
		"diagnostic": map[string]any{
			"ticket_id":          ticketID,
			"severity":           f.Severity,
			"probe_key":          f.ProbeKey,
			"category":           f.Category,
			"fingerprint":        f.Fingerprint,
			"affected_platforms": f.AffectedPlatforms,
			"auto_repairable":    strings.TrimSpace(f.RepairAction) != "",
			"repair_action":      f.RepairAction,
			"occurrence_count":   f.OccurrenceCount,
			"generated_at":       time.Now().UTC().Format(time.RFC3339),
		},
	})
}

// ==================== Helpers ====================

func mustMarshalSample(v any) string {
	if v == nil {
		return "{}"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func isValidMediaVariantSegmentAPI(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "", "orig", "m", "x", "s", "l", "thumb", "poster", "preview", "raw", "faststart":
		return true
	default:
		return false
	}
}

func hasUnsafeURLCharsOrTraversalAPI(raw string, parsed *url.URL) bool {
	if raw == "" || parsed == nil {
		return true
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return true
		}
	}
	if parsed.Opaque != "" {
		return true
	}
	if parsed.Scheme != "" {
		if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
			return true
		}
		if parsed.Host == "" {
			return true
		}
	} else if parsed.Host != "" {
		// Reject protocol-relative //host/... URLs.
		return true
	}
	escPath := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escPath, "%2e") || strings.Contains(escPath, "%2f") || strings.Contains(escPath, "%5c") {
		return true
	}
	for _, seg := range strings.Split(parsed.Path, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func extractMediaFileIDFromURLAPI(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || hasUnsafeURLCharsOrTraversalAPI(raw, parsed) {
		return ""
	}
	p := parsed.Path
	if !strings.HasPrefix(p, "/api/v1/media/") ||
		!strings.HasPrefix(parsed.EscapedPath(), "/api/v1/media/") ||
		(parsed.RawPath != "" && !strings.HasPrefix(parsed.RawPath, "/api/v1/media/")) {
		return ""
	}
	rest := strings.TrimPrefix(p, "/api/v1/media/")
	if rest == "" || strings.HasPrefix(rest, "/") {
		return ""
	}
	segs := strings.Split(rest, "/")
	if len(segs) > 2 {
		return ""
	}
	fid := strings.TrimSpace(segs[0])
	if fid == "" || fid == "." || fid == ".." || strings.ContainsAny(fid, " \t\r\n?#\\") {
		return ""
	}
	if len(segs) == 2 && !isValidMediaVariantSegmentAPI(segs[1]) {
		return ""
	}
	return fid
}

func minIntAPI(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// deterministicFileIDForInspector matches mtproto.DeterministicFileID identically.
func deterministicFileIDForInspector(goFileID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("file:"))
	_, _ = h.Write([]byte(goFileID))
	return int64(2_000_000_000 + (h.Sum64() % 900_000_000_000))
}

func scanStaleUploadTempFiles(mediaDir string, olderThan time.Duration) (int, int64) {
	cutoff := time.Now().Add(-olderThan)
	count := 0
	var totalBytes int64

	scanDir := func(dir, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if prefix != "" && !strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				count++
				totalBytes += info.Size()
			}
		}
	}
	scanDir(filepath.Join(mediaDir, ".tmp"), "")
	scanDir(os.TempDir(), "fdb_mtproto_upload_")
	return count, totalBytes
}

func removeStaleUploadTempFiles(mediaDir string, olderThan time.Duration) (int, int64) {
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	var reclaimed int64

	cleanDir := func(dir, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if prefix != "" && !strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				full := filepath.Join(dir, e.Name())
				if os.Remove(full) == nil {
					removed++
					reclaimed += info.Size()
				}
			}
		}
	}
	cleanDir(filepath.Join(mediaDir, ".tmp"), "")
	cleanDir(os.TempDir(), "fdb_mtproto_upload_")
	return removed, reclaimed
}

// Ensure Inspector never uses sync.Once/unused logs accidentally
var _ = sync.Mutex{}
var _ = log.Printf
