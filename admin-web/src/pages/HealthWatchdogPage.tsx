import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  Bell,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Copy,
  EyeOff,
  Globe,
  Monitor,
  Package,
  RefreshCw,
  RotateCcw,
  Send,
  Server,
  ShieldCheck,
  Sparkles,
  Terminal,
  Wrench,
  XCircle,
  Zap,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminPushStatus,
  copyTextToClipboard,
  HealthComponentStatus,
  HealthIssue,
  HealthIssueStatus,
  HealthOverview,
  HealthProbeCheckItem,
  HealthProbeRun,
  HealthStatusLevel,
} from '../api';
import ConfirmActionModal from '../components/ConfirmActionModal';

type StatusFilter = 'open' | 'resolved' | 'ignored' | 'all';
type PlatformFilter = 'all' | 'web' | 'android' | 'ios' | 'windows' | 'admin';
type SeverityFilter = 'all' | 'P0' | 'P1' | 'P2';

interface NormalizedComponent {
  key: string;
  label: string;
  status: 'healthy' | 'degraded' | 'down' | 'unknown';
  latencyMs?: number;
  detail?: string;
}

interface NormalizedCheck {
  name: string;
  ok: boolean;
  status: 'healthy' | 'degraded' | 'down';
  latencyMs?: number;
  detail?: string;
}

const CORE_COMPONENTS: { key: string; label: string; aliases: string[] }[] = [
  { key: 'api', label: 'API', aliases: ['api', 'http', 'http_api', 'rest', 'backend'] },
  { key: 'websocket', label: 'WebSocket', aliases: ['ws', 'websocket', 'wshub', 'realtime'] },
  { key: 'mtproto', label: 'MTProto', aliases: ['mtproto', 'tcp', 'mtproto_gateway'] },
  { key: 'oss', label: 'OSS 小程序托管', aliases: ['oss', 'oss_hosting', 'oss_miniapps', 'miniapp_oss', 'miniapps_oss', 'static_oss'] },
  { key: 'esa', label: 'ESA 加速', aliases: ['esa', 'cdn', 'cdn_base_url', 'media_cdn_base_url', 'esa_edge', 'edge', 'edge_cdn'] },
];

const PLATFORM_LABELS: Record<string, string> = {
  web: 'Web 网页端',
  android: 'Android',
  ios: 'iOS',
  windows: 'Windows 桌面端',
  admin: '管理后台',
  server: '服务端',
  watchdog: '巡检探针',
};

const ISSUE_STATUS_LABELS: Record<string, string> = {
  open: '未解决',
  resolved: '已解决',
  ignored: '已忽略',
};

function normalizeStatus(status?: HealthStatusLevel, ok?: boolean): 'healthy' | 'degraded' | 'down' | 'unknown' {
  const s = String(status || '').toLowerCase().trim();
  if (
    s === 'healthy' ||
    s === 'ok' ||
    s === 'up' ||
    s === 'pass' ||
    s === 'passed' ||
    s === 'normal' ||
    s === 'enabled' ||
    s === 'configured' ||
    s === 'active' ||
    s.startsWith('https://')
  ) {
    return 'healthy';
  }
  if (s === 'degraded' || s === 'warn' || s === 'warning' || s === 'slow' || s === 'partial') {
    return 'degraded';
  }
  if (s === 'down' || s === 'fail' || s === 'failed' || s === 'error' || s === 'critical' || s === 'unhealthy' || s === 'disabled') {
    return 'down';
  }
  if (ok === true) return 'healthy';
  if (ok === false) return 'down';
  return 'unknown';
}

function statusMeta(level: 'healthy' | 'degraded' | 'down' | 'unknown') {
  switch (level) {
    case 'healthy':
      return {
        label: '健康运行',
        short: '正常',
        dot: 'bg-emerald-400',
        pill: 'bg-emerald-500/15 border-emerald-500/35 text-emerald-300',
        bar: 'bg-emerald-500 hover:bg-emerald-400',
        svgFill: '#10b981',
        text: 'text-emerald-400',
      };
    case 'degraded':
      return {
        label: '部分降级',
        short: '降级',
        dot: 'bg-amber-400',
        pill: 'bg-amber-500/15 border-amber-500/35 text-amber-300',
        bar: 'bg-amber-500 hover:bg-amber-400',
        svgFill: '#f59e0b',
        text: 'text-amber-400',
      };
    case 'down':
      return {
        label: '服务异常',
        short: '异常',
        dot: 'bg-rose-400',
        pill: 'bg-rose-500/15 border-rose-500/35 text-rose-300',
        bar: 'bg-rose-500 hover:bg-rose-400',
        svgFill: '#f43f5e',
        text: 'text-rose-400',
      };
    default:
      return {
        label: '等待巡检',
        short: '待巡检',
        dot: 'bg-slate-400',
        pill: 'bg-slate-700/40 border-slate-700 text-slate-300',
        bar: 'bg-slate-600 hover:bg-slate-500',
        svgFill: '#64748b',
        text: 'text-slate-400',
      };
  }
}

function formatDateTime(raw?: string | null): string {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function formatShortTime(raw?: string | null): string {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function getRunTimestamp(run?: HealthProbeRun | null): string | undefined {
  if (!run) return undefined;
  return run.finished_at || run.created_at || run.started_at || run.timestamp;
}

function getRunLatency(run?: HealthProbeRun | null): number {
  if (!run) return 0;
  const raw = run.latency_ms ?? run.duration_ms ?? 0;
  return Number.isFinite(Number(raw)) ? Math.max(0, Math.round(Number(raw))) : 0;
}

function getRunType(run?: HealthProbeRun | null): 'playwright' | 'protocol' {
  const raw = String(run?.run_type || run?.probe_type || run?.kind || '').toLowerCase();
  if (raw.includes('playwright') || raw.includes('browser') || raw.includes('e2e')) {
    return 'playwright';
  }
  return 'protocol';
}

function extractRunChecks(run?: HealthProbeRun | null): NormalizedCheck[] {
  if (!run) return [];
  let source = run.checks;
  if (!source && run.checks_json) {
    try {
      source = JSON.parse(run.checks_json);
    } catch {
      source = undefined;
    }
  }
  if (!source) return [];

  if (Array.isArray(source)) {
    return source.map((item, idx) => {
      const level = normalizeStatus(item.status, item.ok);
      return {
        name: item.name || `检查项 #${idx + 1}`,
        ok: level === 'healthy',
        status: level === 'unknown' ? 'healthy' : level,
        latencyMs: typeof item.latency_ms === 'number' ? Math.round(item.latency_ms) : undefined,
        detail: item.detail || item.message,
      };
    });
  }

  return Object.entries(source).map(([name, val]) => {
    if (typeof val === 'boolean') {
      return { name, ok: val, status: val ? 'healthy' : 'down' };
    }
    if (typeof val === 'string') {
      const level = normalizeStatus(val);
      return { name, ok: level === 'healthy', status: level === 'unknown' ? 'healthy' : level, detail: val };
    }
    const obj = val as HealthProbeCheckItem;
    const level = normalizeStatus(obj?.status, obj?.ok);
    return {
      name: obj?.name || name,
      ok: level === 'healthy',
      status: level === 'unknown' ? 'healthy' : level,
      latencyMs: typeof obj?.latency_ms === 'number' ? Math.round(obj.latency_ms) : undefined,
      detail: obj?.detail || obj?.message,
    };
  });
}

function normalizeComponents(
  raw?: HealthComponentStatus[] | Record<string, HealthComponentStatus | string>,
): NormalizedComponent[] {
  const incoming: { key: string; label: string; status: 'healthy' | 'degraded' | 'down' | 'unknown'; latencyMs?: number; detail?: string }[] = [];

  if (Array.isArray(raw)) {
    for (const item of raw) {
      const key = String(item.key || item.name || item.label || '').toLowerCase().trim();
      incoming.push({
        key,
        label: item.label || item.name || item.key || '组件',
        status: normalizeStatus(item.status, item.ok),
        latencyMs: typeof item.latency_ms === 'number' ? Math.round(item.latency_ms) : undefined,
        detail: item.detail || item.message,
      });
    }
  } else if (raw && typeof raw === 'object') {
    for (const [k, v] of Object.entries(raw)) {
      if (typeof v === 'string') {
        incoming.push({ key: k.toLowerCase(), label: k, status: normalizeStatus(v) });
      } else if (v && typeof v === 'object') {
        incoming.push({
          key: String(v.key || k).toLowerCase(),
          label: v.label || v.name || k,
          status: normalizeStatus(v.status, v.ok),
          latencyMs: typeof v.latency_ms === 'number' ? Math.round(v.latency_ms) : undefined,
          detail: v.detail || v.message,
        });
      }
    }
  }

  const matchedIndexes = new Set<number>();
  const result: NormalizedComponent[] = CORE_COMPONENTS.map((core) => {
    const idx = incoming.findIndex((item, i) => {
      if (matchedIndexes.has(i)) return false;
      const lowerName = item.label.toLowerCase();
      return core.aliases.some((alias) => item.key === alias || lowerName.includes(alias));
    });
    if (idx >= 0) {
      matchedIndexes.add(idx);
      const found = incoming[idx];
      return {
        key: core.key,
        label: core.label,
        status: found.status,
        latencyMs: found.latencyMs,
        detail: found.detail,
      };
    }
    return {
      key: core.key,
      label: core.label,
      status: 'unknown',
    };
  });

  incoming.forEach((item, idx) => {
    if (!matchedIndexes.has(idx)) {
      result.push(item);
    }
  });

  return result;
}

function isIssueHotUpdatable(issue: HealthIssue): boolean {
  if (typeof issue.hot_updatable === 'boolean') return issue.hot_updatable;
  if (typeof issue.can_hot_update === 'boolean') return issue.can_hot_update;
  if (issue.fix_delivery) {
    const d = issue.fix_delivery.toLowerCase();
    if (d.includes('hot') || d.includes('server') || d.includes('web')) return true;
    if (d.includes('release') || d.includes('native') || d.includes('client')) return false;
  }
  const p = String(issue.platform || '').toLowerCase();
  return p === 'web' || p === 'admin' || p === 'server' || p === 'watchdog';
}

function severityBadgeClass(severity: string): string {
  const s = String(severity || '').toUpperCase();
  if (s === 'P0') return 'bg-rose-500/20 text-rose-300 border-rose-500/40';
  if (s === 'P1') return 'bg-amber-500/20 text-amber-300 border-amber-500/40';
  return 'bg-sky-500/20 text-sky-300 border-sky-500/40';
}

export default function HealthWatchdogPage({
  client,
  onUnreadAlertsChange,
}: {
  client: AdminApiClient;
  onUnreadAlertsChange?: (count: number) => void;
}) {
  const [overview, setOverview] = useState<HealthOverview | null>(null);
  const [issues, setIssues] = useState<HealthIssue[]>([]);
  const [loadingOverview, setLoadingOverview] = useState(true);
  const [loadingIssues, setLoadingIssues] = useState(true);
  const [errorMsg, setErrorMsg] = useState('');
  const [toast, setToast] = useState('');
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [purgingLegacy777000, setPurgingLegacy777000] = useState(false);
  const [confirmPurge777000Open, setConfirmPurge777000Open] = useState(false);
  const [backfillingMedia, setBackfillingMedia] = useState(false);
  const [markingAlertsRead, setMarkingAlertsRead] = useState(false);

  // Filters
  const [statusFilter, setStatusFilter] = useState<StatusFilter>('open');
  const [platformFilter, setPlatformFilter] = useState<PlatformFilter>('all');
  const [severityFilter, setSeverityFilter] = useState<SeverityFilter>('all');

  // Interactive states
  const [expandedIssueId, setExpandedIssueId] = useState<number | null>(null);
  const [busyIssueId, setBusyIssueId] = useState<number | null>(null);
  const [hoveredRunIdx, setHoveredRunIdx] = useState<number | null>(null);
  const [pinnedRunIdx, setPinnedRunIdx] = useState<number | null>(null);

  // R19-M2: Push channel status & admin test-push state
  const [pushStatus, setPushStatus] = useState<AdminPushStatus | null>(null);
  const [loadingPushStatus, setLoadingPushStatus] = useState(true);
  const [pushStatusErr, setPushStatusErr] = useState('');
  const [pushTestTarget, setPushTestTarget] = useState('');
  const [pushTestBody, setPushTestBody] = useState('来自管理后台的锁屏推送连通性测试');
  const [sendingTestPush, setSendingTestPush] = useState(false);
  const [pushTestFeedback, setPushTestFeedback] = useState<{ ok: boolean; text: string } | null>(null);

  const overviewReqSeqRef = useRef(0);
  const issuesReqSeqRef = useRef(0);
  const pushReqSeqRef = useRef(0);
  const toastTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (toastTimerRef.current !== null) {
        window.clearTimeout(toastTimerRef.current);
      }
    };
  }, []);

  const showToast = (msg: string) => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast(msg);
    toastTimerRef.current = window.setTimeout(() => {
      setToast('');
      toastTimerRef.current = null;
    }, 4200);
  };

  const isAlertMarkedRead = (
    alert: { read?: boolean; created_at?: string; timestamp?: string },
    alertsReadAt?: string,
  ): boolean => {
    if (typeof alert.read === 'boolean') return alert.read;
    if (alertsReadAt) {
      const readMs = Date.parse(alertsReadAt);
      const alertMs = Date.parse(alert.created_at || alert.timestamp || '');
      if (Number.isFinite(readMs) && Number.isFinite(alertMs)) {
        return alertMs <= readMs;
      }
    }
    return false;
  };

  const loadOverview = async () => {
    const seq = ++overviewReqSeqRef.current;
    setLoadingOverview(true);
    try {
      const data = await client.getHealthOverview();
      if (seq !== overviewReqSeqRef.current) return;
      setOverview(data);
      const unread =
        typeof data.unread_alerts_count === 'number'
          ? data.unread_alerts_count
          : Array.isArray(data.recent_alerts)
            ? data.recent_alerts.filter((a) => !isAlertMarkedRead(a, data.alerts_read_at)).length
            : 0;
      onUnreadAlertsChange?.(Math.max(0, unread));
      setErrorMsg('');
    } catch (err) {
      if (seq !== overviewReqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载巡检总览失败');
    } finally {
      if (seq !== overviewReqSeqRef.current) return;
      setLoadingOverview(false);
    }
  };

  const loadPushStatus = async () => {
    const seq = ++pushReqSeqRef.current;
    setLoadingPushStatus(true);
    setPushStatusErr('');
    try {
      const data = await client.getPushStatus();
      if (seq !== pushReqSeqRef.current) return;
      setPushStatus(data);
    } catch (err) {
      if (seq !== pushReqSeqRef.current) return;
      setPushStatusErr(err instanceof Error ? err.message : '获取推送通道状态失败');
    } finally {
      if (seq !== pushReqSeqRef.current) return;
      setLoadingPushStatus(false);
    }
  };

  const handleSendTestPush = async (e: React.FormEvent) => {
    e.preventDefault();
    const target = pushTestTarget.trim();
    if (!target || sendingTestPush) return;
    setSendingTestPush(true);
    setPushTestFeedback(null);
    try {
      const looksLikeUid = /^u_/i.test(target) || /^\d{6,}$/.test(target);
      const res = await client.sendTestPush({
        ...(looksLikeUid ? { target_uid: target } : { username: target }),
        title: '发电报推送测试',
        body: pushTestBody.trim() || '来自管理后台的锁屏推送连通性测试',
      });
      const detail = res.message || res.detail || (
        typeof res.sent === 'number'
          ? `已下发 ${res.sent} 台设备${typeof res.failed === 'number' && res.failed > 0 ? `，失败 ${res.failed} 台` : ''}`
          : '测试推送已触发'
      );
      setPushTestFeedback({ ok: res.ok !== false, text: detail });
    } catch (err) {
      setPushTestFeedback({
        ok: false,
        text: err instanceof Error ? err.message : '测试推送发送失败',
      });
    } finally {
      setSendingTestPush(false);
    }
  };

  const handleMarkHealthAlertsRead = async () => {
    if (markingAlertsRead) return;
    setMarkingAlertsRead(true);
    setErrorMsg('');
    try {
      const res = await client.markHealthAlertsRead();
      const persistedReadAt = res.read_at || new Date().toISOString();
      setOverview((prev) =>
        prev
          ? {
              ...prev,
              unread_alerts_count: 0,
              alerts_read_at: persistedReadAt,
              recent_alerts: Array.isArray(prev.recent_alerts)
                ? prev.recent_alerts.map((a) => ({ ...a, read: true }))
                : prev.recent_alerts,
            }
          : prev,
      );
      onUnreadAlertsChange?.(0);
      showToast('已将全部巡检与配额告警标记为已读');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '标记全部已读失败');
    } finally {
      setMarkingAlertsRead(false);
    }
  };

  const handlePurgeLegacy777000 = async () => {
    if (purgingLegacy777000) return;
    setPurgingLegacy777000(true);
    setErrorMsg('');
    try {
      const res = await client.purgeLegacy777000Watchdog();
      const count = res.deleted_count ?? res.purged_count ?? 0;
      showToast(res.message || `已清理 ${count} 条历史 777000 巡检告警消息，并同步广播全端清缓存`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '清理历史 777000 巡检消息失败');
    } finally {
      setPurgingLegacy777000(false);
    }
  };

  const handleBackfillMedia = async () => {
    if (backfillingMedia) return;
    setBackfillingMedia(true);
    setErrorMsg('');
    try {
      const res = await client.backfillMedia(200);
      const updated = res.updated ?? res.processed ?? 0;
      const scanned = res.scanned ?? updated;
      showToast(
        res.message || `存量媒体回填完成：扫描 ${scanned} 项，成功补齐 ${updated} 项缩略图/视频封面/faststart`,
      );
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '执行存量媒体回填失败');
    } finally {
      setBackfillingMedia(false);
    }
  };

  const loadIssues = async (
    s: StatusFilter = statusFilter,
    p: PlatformFilter = platformFilter,
    sev: SeverityFilter = severityFilter,
  ) => {
    const seq = ++issuesReqSeqRef.current;
    setLoadingIssues(true);
    try {
      const res = await client.listHealthIssues({
        status: s,
        platform: p,
        severity: sev,
      });
      if (seq !== issuesReqSeqRef.current) return;
      setIssues(res.issues || []);
    } catch (err) {
      if (seq !== issuesReqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载异常问题列表失败');
    } finally {
      if (seq !== issuesReqSeqRef.current) return;
      setLoadingIssues(false);
    }
  };

  const refreshAll = async () => {
    await Promise.all([loadOverview(), loadIssues(), loadPushStatus()]);
  };

  useEffect(() => {
    void loadOverview();
    void loadPushStatus();
    return () => {
      overviewReqSeqRef.current += 1;
      pushReqSeqRef.current += 1;
    };
  }, [client]);

  useEffect(() => {
    void loadIssues(statusFilter, platformFilter, severityFilter);
    return () => {
      issuesReqSeqRef.current += 1;
    };
  }, [client, statusFilter, platformFilter, severityFilter]);

  useEffect(() => {
    if (!autoRefresh) return undefined;
    const timer = window.setInterval(() => {
      void loadOverview();
      void loadIssues(statusFilter, platformFilter, severityFilter);
      void loadPushStatus();
    }, 60000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, client, statusFilter, platformFilter, severityFilter]);

  const handleUpdateIssueStatus = async (issue: HealthIssue, nextStatus: HealthIssueStatus) => {
    if (busyIssueId !== null) return;
    setBusyIssueId(issue.id);
    try {
      await client.updateHealthIssueStatus(issue.id, nextStatus);
      showToast(`已将异常 #${issue.id} 状态更新为「${ISSUE_STATUS_LABELS[nextStatus]}」`);
      await Promise.all([loadOverview(), loadIssues()]);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '更新异常状态失败');
    } finally {
      setBusyIssueId(null);
    }
  };

  const copyText = (text: string, label: string) => {
    void copyTextToClipboard(text).then((ok) => {
      showToast(ok ? `已复制${label}` : '剪贴板写入受限，请手动复制');
    });
  };

  const overallLevel = normalizeStatus(overview?.status);
  const overallStyle = statusMeta(overallLevel);
  const uptimePct = Number.isFinite(Number(overview?.uptime_24h_pct))
    ? Math.max(0, Math.min(100, Number(overview?.uptime_24h_pct)))
    : 100;

  const components = useMemo(
    () => normalizeComponents(overview?.components),
    [overview?.components],
  );

  const timelineRuns = useMemo(() => {
    const raw = Array.isArray(overview?.recent_runs) ? [...overview.recent_runs] : [];
    // Sort chronologically ascending (oldest left -> newest right)
    raw.sort((a, b) => {
      const ta = new Date(getRunTimestamp(a) || 0).getTime();
      const tb = new Date(getRunTimestamp(b) || 0).getTime();
      return ta - tb;
    });
    return raw.slice(-72);
  }, [overview?.recent_runs]);

  const timelineMetrics = useMemo(() => {
    if (timelineRuns.length === 0) {
      return { maxLatency: 100, avgLatency: 0, p95Latency: 0 };
    }
    const latencies = timelineRuns.map((r) => getRunLatency(r));
    const sorted = [...latencies].sort((a, b) => a - b);
    const maxLatency = Math.max(50, ...latencies);
    const avgLatency = Math.round(latencies.reduce((acc, v) => acc + v, 0) / latencies.length);
    const p95Idx = Math.min(sorted.length - 1, Math.floor(sorted.length * 0.95));
    const p95Latency = sorted[p95Idx] || 0;
    return { maxLatency, avgLatency, p95Latency };
  }, [timelineRuns]);

  const activeRunIdx = hoveredRunIdx ?? pinnedRunIdx ?? (timelineRuns.length > 0 ? timelineRuns.length - 1 : null);
  const activeRun = activeRunIdx !== null && timelineRuns[activeRunIdx] ? timelineRuns[activeRunIdx] : null;
  const activeRunChecks = useMemo(() => extractRunChecks(activeRun), [activeRun]);

  const latestProtocol = overview?.latest_protocol_run;
  const latestPlaywright = overview?.latest_playwright_run;
  const protocolMeta = statusMeta(normalizeStatus(latestProtocol?.status, latestProtocol?.ok));
  const playwrightMeta = statusMeta(normalizeStatus(latestPlaywright?.status, latestPlaywright?.ok));

  const statusTabs: { key: StatusFilter; label: string }[] = [
    { key: 'open', label: '未解决' },
    { key: 'resolved', label: '已解决' },
    { key: 'ignored', label: '已忽略' },
    { key: 'all', label: '全部' },
  ];

  const isLoading = loadingOverview || loadingIssues;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="text-xl font-bold text-white flex items-center gap-2">
            <Activity className="w-5 h-5 text-emerald-400" />
            24×7 健康巡检与修复建议
          </h2>
          <p className="text-sm text-slate-400 mt-0.5">
            融合 5 分钟协议探针、30 分钟真实浏览器巡检与全端匿名异常遥测，自动聚类指纹并提供热更新修复指引
          </p>
        </div>
        <div className="flex items-center gap-2.5">
          <button
            type="button"
            onClick={() => setAutoRefresh((v) => !v)}
            className={`px-3 py-2 rounded-xl border text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer transition ${
              autoRefresh
                ? 'bg-emerald-500/15 border-emerald-500/35 text-emerald-300'
                : 'bg-slate-900 border-slate-800 text-slate-400 hover:text-slate-200'
            }`}
          >
            <span className={`w-2 h-2 rounded-full ${autoRefresh ? 'bg-emerald-400 animate-pulse' : 'bg-slate-600'}`} />
            自动刷新 60s
          </button>
          <button
            type="button"
            onClick={() => void refreshAll()}
            disabled={isLoading}
            className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-60"
          >
            <RefreshCw className={`w-4 h-4 ${isLoading ? 'animate-spin' : ''}`} />
            刷新巡检
          </button>
        </div>
      </div>

      {/* Banners */}
      {toast && (
        <div className="px-4 py-3 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-300 text-xs flex items-center gap-2">
          <CheckCircle2 className="w-4 h-4 shrink-0" />
          <span>{toast}</span>
        </div>
      )}
      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-300 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* Watchdog & Quota Isolation Notice + One-Click Maintenance */}
      <div className="bg-slate-900/90 border border-sky-500/25 rounded-2xl p-4 flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-start gap-2.5 min-w-0">
          <ShieldCheck className="w-4 h-4 text-sky-400 shrink-0 mt-0.5" />
          <div className="text-xs text-slate-300 leading-relaxed">
            <span className="font-semibold text-white">运维告警隔离策略：</span>
            所有健康巡检告警、异常飙升与小程序流量配额提醒均仅留存在管理后台红点与下方告警条，
            <span className="text-sky-300 font-medium">绝不向 777000「发电报 服务通知」打扰用户聊天</span>。
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => setConfirmPurge777000Open(true)}
            disabled={purgingLegacy777000}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-rose-500/20 hover:text-rose-200 border border-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Wrench className={`w-3.5 h-3.5 ${purgingLegacy777000 ? 'animate-spin' : ''}`} />
            {purgingLegacy777000 ? '清理中...' : '清理历史 777000 巡检消息'}
          </button>
          <button
            type="button"
            onClick={() => void handleBackfillMedia()}
            disabled={backfillingMedia}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-sky-500/20 hover:text-sky-200 border border-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Sparkles className={`w-3.5 h-3.5 ${backfillingMedia ? 'animate-spin' : ''}`} />
            {backfillingMedia ? '回填中...' : '存量媒体缩略图/封面回填'}
          </button>
        </div>
      </div>

      {/* Recent Admin Console Alerts (Watchdog / Quota) */}
      {Array.isArray(overview?.recent_alerts) && overview.recent_alerts.length > 0 && (
        <section
          data-testid="health-recent-alerts"
          className="bg-rose-950/25 border border-rose-500/35 rounded-2xl p-4 space-y-3"
        >
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              <AlertTriangle className="w-4 h-4 text-rose-400" />
              <h3 className="text-sm font-semibold text-white">最新巡检与配额告警（仅后台可见）</h3>
              {(() => {
                const effectiveUnread =
                  typeof overview.unread_alerts_count === 'number'
                    ? overview.unread_alerts_count
                    : overview.recent_alerts.filter((a) => !isAlertMarkedRead(a, overview.alerts_read_at)).length;
                return effectiveUnread > 0 ? (
                  <span className="px-2 py-0.5 rounded-full bg-rose-500 text-white text-[11px] font-bold">
                    未读 {effectiveUnread}
                  </span>
                ) : null;
              })()}
            </div>
            <div className="flex items-center gap-2.5">
              {((typeof overview.unread_alerts_count === 'number'
                ? overview.unread_alerts_count
                : overview.recent_alerts.filter((a) => !isAlertMarkedRead(a, overview.alerts_read_at)).length) > 0) && (
                <button
                  type="button"
                  data-testid="health-mark-all-read-btn"
                  disabled={markingAlertsRead}
                  onClick={() => void handleMarkHealthAlertsRead()}
                  className="px-2.5 py-1 rounded-lg bg-rose-500/20 hover:bg-rose-500/30 border border-rose-500/40 text-rose-100 text-[11px] font-medium inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
                >
                  <CheckCircle2 className="w-3 h-3" />
                  {markingAlertsRead ? '标记中...' : '全部已读'}
                </button>
              )}
              <span className="text-[11px] text-rose-200/80">共 {overview.recent_alerts.length} 条近期告警</span>
            </div>
          </div>
          <div className="space-y-2 max-h-60 overflow-y-auto pr-1">
            {overview.recent_alerts.map((alert, idx) => (
              <div
                key={alert.id ?? idx}
                className="px-3.5 py-2.5 rounded-xl bg-[#111318]/90 border border-rose-500/20 flex flex-wrap items-start justify-between gap-3 text-xs"
              >
                <div className="space-y-1 min-w-0 flex-1">
                  <div className="flex items-center gap-2 flex-wrap">
                    {!isAlertMarkedRead(alert, overview.alerts_read_at) && (
                      <span className="w-2 h-2 rounded-full bg-rose-400 shrink-0" />
                    )}
                    {alert.severity && (
                      <span
                        className={`px-1.5 py-0.5 rounded border text-[10px] font-bold ${severityBadgeClass(alert.severity)}`}
                      >
                        {alert.severity}
                      </span>
                    )}
                    {(alert.source || alert.category) && (
                      <span className="px-1.5 py-0.5 rounded bg-slate-800 text-slate-300 text-[10px]">
                        {alert.source || alert.category}
                      </span>
                    )}
                    <span className="font-semibold text-white">
                      {alert.title || alert.message || '运维巡检告警'}
                    </span>
                  </div>
                  {alert.title && alert.message && (
                    <p className="text-slate-300 leading-relaxed">{alert.message}</p>
                  )}
                  {alert.detail && (
                    <p className="text-[11px] text-slate-400 leading-relaxed">{alert.detail}</p>
                  )}
                </div>
                <span className="text-[11px] font-mono text-slate-500 shrink-0">
                  {formatShortTime(alert.created_at || alert.timestamp)}
                </span>
              </div>
            ))}
          </div>
        </section>
      )}

      {/* Top KPI Strip */}
      <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-5 gap-4">
        {/* System Health Badge */}
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
          <div className="flex items-center justify-between mb-3">
            <span className="text-xs font-medium text-slate-400">系统健康状态</span>
            <ShieldCheck className={`w-4 h-4 ${overallStyle.text}`} />
          </div>
          <div className="flex items-center gap-2">
            <span
              className={`inline-flex items-center gap-2 px-3 py-1 rounded-xl border text-sm font-bold ${overallStyle.pill}`}
            >
              <span className={`w-2 h-2 rounded-full ${overallStyle.dot} ${overallLevel === 'healthy' ? 'animate-pulse' : ''}`} />
              {overallStyle.label}
            </span>
          </div>
          <div className="text-[11px] text-slate-500 mt-2 truncate">
            最近更新：{formatShortTime(overview?.updated_at || getRunTimestamp(latestProtocol) || getRunTimestamp(latestPlaywright))}
          </div>
        </div>

        {/* 24h Uptime */}
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
          <div className="flex items-center justify-between mb-2">
            <span className="text-xs font-medium text-slate-400">24 小时可用率</span>
            <Activity className="w-4 h-4 text-sky-400" />
          </div>
          <div
            className={`text-2xl font-bold tracking-tight font-mono ${
              uptimePct >= 99.5 ? 'text-emerald-400' : uptimePct >= 98 ? 'text-amber-400' : 'text-rose-400'
            }`}
          >
            {uptimePct.toFixed(2)}%
          </div>
          <div className="mt-2 space-y-1">
            <div className="w-full h-1.5 bg-slate-800 rounded-full overflow-hidden">
              <div
                className={`h-full rounded-full transition-all duration-500 ${
                  uptimePct >= 99.5 ? 'bg-emerald-500' : uptimePct >= 98 ? 'bg-amber-500' : 'bg-rose-500'
                }`}
                style={{ width: `${uptimePct}%` }}
              />
            </div>
            <div className="text-[11px] text-slate-500">SLA 目标 ≥ 99.50%</div>
          </div>
        </div>

        {/* Open P0/P1/P2 Issues */}
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
          <div className="flex items-center justify-between mb-2">
            <span className="text-xs font-medium text-slate-400">未解决异常</span>
            <AlertTriangle className="w-4 h-4 text-amber-400" />
          </div>
          <div className="text-2xl font-bold text-white tracking-tight font-mono">
            {overview?.total_open_issues ?? 0}
          </div>
          <div className="flex flex-wrap items-center gap-1.5 mt-2">
            <span className="px-1.5 py-0.5 rounded bg-rose-500/20 border border-rose-500/35 text-[11px] font-mono text-rose-300">
              P0: {overview?.open_p0 ?? 0}
            </span>
            <span className="px-1.5 py-0.5 rounded bg-amber-500/20 border border-amber-500/35 text-[11px] font-mono text-amber-300">
              P1: {overview?.open_p1 ?? 0}
            </span>
            <span className="px-1.5 py-0.5 rounded bg-sky-500/20 border border-sky-500/35 text-[11px] font-mono text-sky-300">
              P2: {overview?.open_p2 ?? 0}
            </span>
          </div>
        </div>

        {/* 5-min Protocol Probe */}
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
          <div className="flex items-center justify-between mb-2">
            <span className="text-xs font-medium text-slate-400">5 分钟协议探针</span>
            <Server className="w-4 h-4 text-indigo-400" />
          </div>
          <div className="flex items-center justify-between gap-2">
            <span className={`inline-flex items-center gap-1.5 px-2 py-0.5 rounded-lg border text-xs font-semibold ${protocolMeta.pill}`}>
              <span className={`w-1.5 h-1.5 rounded-full ${protocolMeta.dot}`} />
              {protocolMeta.short}
            </span>
            <span className="text-lg font-bold font-mono text-white">
              {latestProtocol ? `${getRunLatency(latestProtocol)} ms` : '-'}
            </span>
          </div>
          <div className="text-[11px] text-slate-500 mt-2 truncate">
            {latestProtocol ? `最近执行：${formatShortTime(getRunTimestamp(latestProtocol))}` : '尚未收到协议探针记录'}
          </div>
        </div>

        {/* 30-min Playwright Browser Probe */}
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
          <div className="flex items-center justify-between mb-2">
            <span className="text-xs font-medium text-slate-400">30 分钟浏览器巡检</span>
            <Monitor className="w-4 h-4 text-teal-400" />
          </div>
          <div className="flex items-center justify-between gap-2">
            <span className={`inline-flex items-center gap-1.5 px-2 py-0.5 rounded-lg border text-xs font-semibold ${playwrightMeta.pill}`}>
              <span className={`w-1.5 h-1.5 rounded-full ${playwrightMeta.dot}`} />
              {playwrightMeta.short}
            </span>
            <span className="text-lg font-bold font-mono text-white">
              {latestPlaywright ? `${getRunLatency(latestPlaywright)} ms` : '-'}
            </span>
          </div>
          <div className="text-[11px] text-slate-500 mt-2 truncate">
            {latestPlaywright ? `最近执行：${formatShortTime(getRunTimestamp(latestPlaywright))}` : '尚未收到浏览器巡检记录'}
          </div>
        </div>
      </div>

      {/* Component Health Pills */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5">
        <div className="flex flex-wrap items-center justify-between gap-2 mb-3.5">
          <div className="flex items-center gap-2">
            <Globe className="w-4 h-4 text-sky-400" />
            <h3 className="text-sm font-semibold text-white">核心链路与托管组件健康态</h3>
          </div>
          <span className="text-xs text-slate-500">覆盖 API · WebSocket · MTProto · OSS 小程序托管 · ESA 加速</span>
        </div>
        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-5 gap-3">
          {components.map((comp) => {
            const meta = statusMeta(comp.status);
            return (
              <div
                key={comp.key}
                title={comp.detail || `${comp.label}：${meta.short}`}
                className="bg-[#111318] border border-slate-800/90 rounded-xl px-3.5 py-3 flex items-center justify-between gap-2"
              >
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <span className={`w-2 h-2 rounded-full shrink-0 ${meta.dot}`} />
                    <span className="text-xs font-semibold text-slate-100 truncate">{comp.label}</span>
                  </div>
                  {comp.detail && (
                    <div className="text-[11px] text-slate-500 truncate mt-1">{comp.detail}</div>
                  )}
                </div>
                <div className="text-right shrink-0">
                  <span className={`inline-block px-2 py-0.5 rounded-md border text-[11px] font-medium ${meta.pill}`}>
                    {meta.short}
                  </span>
                  {typeof comp.latencyMs === 'number' && (
                    <div className="text-[10px] font-mono text-slate-500 mt-1">{comp.latencyMs} ms</div>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      </div>

      {/* 24h Watchdog Latency & Status Bar / Timeline Visualization */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 className="text-sm font-semibold text-white flex items-center gap-2">
              <Clock className="w-4 h-4 text-emerald-400" />
              近 24 小时巡检耗时与健康时间线
            </h3>
            <p className="text-xs text-slate-400 mt-0.5">
              悬停或点击任意柱体查看当次巡检时间、端到端耗时及各分项探针明细
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-3 text-xs">
            <span className="text-slate-400">
              样本 <strong className="text-white font-mono">{timelineRuns.length}</strong> 次
            </span>
            <span className="text-slate-400">
              平均 <strong className="text-sky-300 font-mono">{timelineMetrics.avgLatency} ms</strong>
            </span>
            <span className="text-slate-400">
              P95 <strong className="text-amber-300 font-mono">{timelineMetrics.p95Latency} ms</strong>
            </span>
            <span className="inline-flex items-center gap-1 text-emerald-400">
              <span className="w-2 h-2 rounded-sm bg-emerald-500" /> 正常
            </span>
            <span className="inline-flex items-center gap-1 text-amber-400">
              <span className="w-2 h-2 rounded-sm bg-amber-500" /> 降级
            </span>
            <span className="inline-flex items-center gap-1 text-rose-400">
              <span className="w-2 h-2 rounded-sm bg-rose-500" /> 异常
            </span>
          </div>
        </div>

        {timelineRuns.length === 0 ? (
          <div className="h-36 rounded-xl bg-[#0B0D11] border border-slate-800/80 flex flex-col items-center justify-center text-slate-500 text-xs gap-1.5">
            <Activity className="w-5 h-5 text-slate-600" />
            <span>暂无 24 小时巡检时间线记录，等待探针上报首个周期</span>
          </div>
        ) : (
          <div className="space-y-3">
            {/* Pure SVG + Interactive Bar Strip */}
            <div className="bg-[#0B0D11] border border-slate-800/90 rounded-xl p-4">
              <div className="relative h-32 w-full">
                {/* Horizontal guide lines */}
                <div className="absolute inset-0 flex flex-col justify-between pointer-events-none">
                  <div className="border-t border-dashed border-slate-800/80 flex justify-end">
                    <span className="text-[10px] font-mono text-slate-600 -mt-2 bg-[#0B0D11] px-1">
                      {timelineMetrics.maxLatency} ms
                    </span>
                  </div>
                  <div className="border-t border-dashed border-slate-800/60 flex justify-end">
                    <span className="text-[10px] font-mono text-slate-600 -mt-2 bg-[#0B0D11] px-1">
                      {Math.round(timelineMetrics.maxLatency / 2)} ms
                    </span>
                  </div>
                  <div className="border-t border-slate-800" />
                </div>

                <svg
                  className="w-full h-full relative z-10 overflow-visible"
                  viewBox={`0 0 ${Math.max(timelineRuns.length * 14, 140)} 120`}
                  preserveAspectRatio="none"
                  role="img"
                  aria-label="24 小时巡检耗时柱状图"
                >
                  {timelineRuns.map((run, idx) => {
                    const level = normalizeStatus(run.status, run.ok);
                    const meta = statusMeta(level);
                    const latency = getRunLatency(run);
                    const heightRatio = Math.max(0.12, Math.min(1, latency / timelineMetrics.maxLatency));
                    const barHeight = Math.round(heightRatio * 102);
                    const y = 114 - barHeight;
                    const x = idx * 14 + 2;
                    const isSelected = activeRunIdx === idx;
                    const isBrowser = getRunType(run) === 'playwright';
                    return (
                      <g
                        key={String(run.id ?? `${idx}_${getRunTimestamp(run) ?? ''}`)}
                        className="cursor-pointer"
                        onMouseEnter={() => setHoveredRunIdx(idx)}
                        onMouseLeave={() => setHoveredRunIdx(null)}
                        onClick={() => setPinnedRunIdx(pinnedRunIdx === idx ? null : idx)}
                      >
                        <rect
                          x={x - 1}
                          y={0}
                          width={12}
                          height={120}
                          fill={isSelected ? 'rgba(56, 189, 248, 0.10)' : 'transparent'}
                          rx={2}
                        />
                        <rect
                          x={x}
                          y={y}
                          width={10}
                          height={barHeight}
                          rx={2}
                          fill={meta.svgFill}
                          opacity={isSelected ? 1 : 0.78}
                          stroke={isSelected ? '#e2e8f0' : 'none'}
                          strokeWidth={isSelected ? 1 : 0}
                        />
                        {isBrowser && (
                          <circle cx={x + 5} cy={Math.max(4, y - 4)} r={2.2} fill="#38bdf8" />
                        )}
                      </g>
                    );
                  })}
                </svg>
              </div>
              <div className="flex items-center justify-between text-[11px] font-mono text-slate-500 mt-2">
                <span>{formatShortTime(getRunTimestamp(timelineRuns[0]))}</span>
                <span className="text-[10px] text-slate-500 font-sans">
                  顶部蓝点标记为 30 分钟真实浏览器巡检，其余为 5 分钟协议探针
                </span>
                <span>{formatShortTime(getRunTimestamp(timelineRuns[timelineRuns.length - 1]))}</span>
              </div>
            </div>

            {/* Active / Hovered Run Inspection Card */}
            {activeRun && (
              <div className="bg-[#111318] border border-slate-800 rounded-xl p-4 space-y-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <span
                      className={`inline-flex items-center gap-1.5 px-2.5 py-0.5 rounded-lg border text-xs font-semibold ${
                        statusMeta(normalizeStatus(activeRun.status, activeRun.ok)).pill
                      }`}
                    >
                      <span
                        className={`w-1.5 h-1.5 rounded-full ${
                          statusMeta(normalizeStatus(activeRun.status, activeRun.ok)).dot
                        }`}
                      />
                      {statusMeta(normalizeStatus(activeRun.status, activeRun.ok)).short}
                    </span>
                    <span className="px-2 py-0.5 rounded-md bg-slate-800 text-xs text-sky-300 font-medium">
                      {getRunType(activeRun) === 'playwright' ? '30 分钟浏览器巡检' : '5 分钟协议探针'}
                    </span>
                    <span className="text-xs font-mono text-slate-300">
                      {formatDateTime(getRunTimestamp(activeRun))}
                    </span>
                  </div>
                  <div className="text-xs font-mono text-white">
                    总耗时：<span className="text-sky-400 font-bold">{getRunLatency(activeRun)} ms</span>
                  </div>
                </div>

                {(activeRun.summary || activeRun.error) && (
                  <div
                    className={`text-xs px-3 py-2 rounded-lg border ${
                      activeRun.error
                        ? 'bg-rose-500/10 border-rose-500/30 text-rose-200'
                        : 'bg-slate-950/70 border-slate-800 text-slate-300'
                    }`}
                  >
                    {activeRun.error || activeRun.summary}
                  </div>
                )}

                {activeRunChecks.length > 0 && (
                  <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-2">
                    {activeRunChecks.map((chk, i) => (
                      <div
                        key={`${chk.name}_${i}`}
                        className="px-3 py-2 rounded-lg bg-slate-950/70 border border-slate-800/80 flex items-center justify-between gap-2 text-xs"
                      >
                        <div className="flex items-center gap-1.5 min-w-0">
                          {chk.ok ? (
                            <CheckCircle2 className="w-3.5 h-3.5 text-emerald-400 shrink-0" />
                          ) : (
                            <XCircle className="w-3.5 h-3.5 text-rose-400 shrink-0" />
                          )}
                          <span className="text-slate-200 truncate" title={chk.detail || chk.name}>
                            {chk.name}
                          </span>
                        </div>
                        <span className="text-[11px] font-mono text-slate-400 shrink-0">
                          {typeof chk.latencyMs === 'number' ? `${chk.latencyMs}ms` : chk.ok ? 'OK' : 'FAIL'}
                        </span>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            )}
          </div>
        )}
      </div>

      {/* Interactive Issue Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="p-4 border-b border-slate-800 flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <Wrench className="w-4 h-4 text-sky-400" />
            <h3 className="text-sm font-semibold text-white mr-2">异常指纹与根因修复建议</h3>
            <div className="inline-flex items-center bg-[#0B0D11] border border-slate-800 rounded-xl p-1 gap-1">
              {statusTabs.map((t) => (
                <button
                  key={t.key}
                  type="button"
                  onClick={() => setStatusFilter(t.key)}
                  className={`px-3 py-1 rounded-lg text-xs font-medium transition cursor-pointer ${
                    statusFilter === t.key
                      ? 'bg-sky-500/20 text-sky-300 border border-sky-500/35'
                      : 'text-slate-400 hover:text-slate-200 border border-transparent'
                  }`}
                >
                  {t.label}
                </button>
              ))}
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <select
              aria-label="端侧筛选"
              value={platformFilter}
              onChange={(e) => setPlatformFilter(e.target.value as PlatformFilter)}
              className="px-3 py-1.5 rounded-xl bg-[#0B0D11] border border-slate-800 text-xs text-slate-200 focus:outline-none focus:border-sky-500"
            >
              <option value="all">全部端侧</option>
              <option value="web">Web 网页端</option>
              <option value="android">Android</option>
              <option value="ios">iOS</option>
              <option value="windows">Windows 桌面端</option>
              <option value="admin">管理后台</option>
            </select>

            <select
              aria-label="级别筛选"
              value={severityFilter}
              onChange={(e) => setSeverityFilter(e.target.value as SeverityFilter)}
              className="px-3 py-1.5 rounded-xl bg-[#0B0D11] border border-slate-800 text-xs text-slate-200 focus:outline-none focus:border-sky-500"
            >
              <option value="all">全部级别</option>
              <option value="P0">P0 紧急阻断</option>
              <option value="P1">P1 重要异常</option>
              <option value="P2">P2 轻微提示</option>
            </select>
          </div>
        </div>

        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">级别与热更新</th>
                <th className="px-4 py-3">异常指纹 / 分类</th>
                <th className="px-4 py-3">端侧与版本</th>
                <th className="px-4 py-3">脱敏异常摘要</th>
                <th className="px-4 py-3">频次</th>
                <th className="px-4 py-3">最近出现</th>
                <th className="px-4 py-3 text-right">处置操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {issues.map((issue) => {
                const isExpanded = expandedIssueId === issue.id;
                const isBusy = busyIssueId === issue.id;
                const hotUpdatable = isIssueHotUpdatable(issue);
                const msg = issue.sanitized_message || issue.message || '（无详细异常消息）';
                const occ = issue.occurrences ?? issue.count ?? 1;
                const ver = issue.version || issue.app_version || '-';
                const isOpenStatus = issue.status === 'open';
                const isResolvedStatus = issue.status === 'resolved';
                const isIgnoredStatus = issue.status === 'ignored';

                return (
                  <React.Fragment key={issue.id}>
                    <tr
                      onClick={() => setExpandedIssueId(isExpanded ? null : issue.id)}
                      className={`cursor-pointer transition ${
                        isExpanded ? 'bg-slate-800/50' : 'hover:bg-slate-800/30'
                      }`}
                    >
                      <td className="px-4 py-3.5 whitespace-nowrap">
                        <div className="flex items-center gap-2">
                          <span className="text-slate-500">
                            {isExpanded ? <ChevronDown className="w-4 h-4" /> : <ChevronRight className="w-4 h-4" />}
                          </span>
                          <div className="flex flex-col gap-1">
                            <span
                              className={`inline-flex w-fit items-center px-2 py-0.5 rounded-md border text-[11px] font-bold font-mono ${severityBadgeClass(
                                issue.severity,
                              )}`}
                            >
                              {String(issue.severity || 'P2').toUpperCase()}
                            </span>
                            <span
                              className={`inline-flex w-fit items-center gap-1 px-1.5 py-0.5 rounded border text-[10px] font-medium ${
                                hotUpdatable
                                  ? 'bg-emerald-500/10 border-emerald-500/30 text-emerald-300'
                                  : 'bg-purple-500/10 border-purple-500/30 text-purple-300'
                              }`}
                            >
                              {hotUpdatable ? <Zap className="w-2.5 h-2.5" /> : <Package className="w-2.5 h-2.5" />}
                              {hotUpdatable ? '可热更新秒级修复' : '需客户端发版'}
                            </span>
                          </div>
                        </div>
                      </td>

                      <td className="px-4 py-3.5">
                        <div className="font-mono text-xs text-sky-300 truncate max-w-[160px]" title={issue.fingerprint}>
                          {issue.fingerprint}
                        </div>
                        <span className="inline-block mt-1 px-2 py-0.5 rounded bg-slate-800 text-[11px] text-slate-300">
                          {issue.category || 'runtime'}
                        </span>
                      </td>

                      <td className="px-4 py-3.5 whitespace-nowrap">
                        <div className="text-xs font-medium text-slate-200">
                          {PLATFORM_LABELS[String(issue.platform || '').toLowerCase()] || issue.platform || '-'}
                        </div>
                        <div className="text-[11px] font-mono text-slate-500 mt-0.5">v{ver}</div>
                      </td>

                      <td className="px-4 py-3.5 max-w-md">
                        <div className="text-xs text-slate-200 line-clamp-2 leading-relaxed">{msg}</div>
                        {issue.route_hint && (
                          <div className="text-[11px] font-mono text-slate-500 truncate mt-0.5">
                            路由：{issue.route_hint}
                          </div>
                        )}
                      </td>

                      <td className="px-4 py-3.5 whitespace-nowrap">
                        <span className="px-2 py-0.5 rounded-lg bg-slate-800 font-mono text-xs text-amber-300 font-semibold">
                          {occ} 次
                        </span>
                      </td>

                      <td className="px-4 py-3.5 whitespace-nowrap">
                        <div className="text-xs font-mono text-slate-300">
                          {formatShortTime(issue.last_seen_at || issue.updated_at || issue.created_at)}
                        </div>
                        <div className="text-[11px] text-slate-500 mt-0.5">
                          {ISSUE_STATUS_LABELS[issue.status] || issue.status}
                        </div>
                      </td>

                      <td
                        className="px-4 py-3.5 text-right whitespace-nowrap"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <div className="inline-flex items-center gap-1.5">
                          {!isResolvedStatus && (
                            <button
                              type="button"
                              disabled={isBusy}
                              onClick={() => void handleUpdateIssueStatus(issue, 'resolved')}
                              className="px-2.5 py-1 rounded-lg bg-emerald-500/15 hover:bg-emerald-500/25 border border-emerald-500/30 text-emerald-300 text-xs font-medium cursor-pointer disabled:opacity-50"
                            >
                              标记已解决
                            </button>
                          )}
                          {!isIgnoredStatus && (
                            <button
                              type="button"
                              disabled={isBusy}
                              onClick={() => void handleUpdateIssueStatus(issue, 'ignored')}
                              className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 text-xs cursor-pointer disabled:opacity-50"
                            >
                              忽略
                            </button>
                          )}
                          {!isOpenStatus && (
                            <button
                              type="button"
                              disabled={isBusy}
                              onClick={() => void handleUpdateIssueStatus(issue, 'open')}
                              className="px-2.5 py-1 rounded-lg bg-amber-500/15 hover:bg-amber-500/25 border border-amber-500/30 text-amber-300 text-xs cursor-pointer disabled:opacity-50"
                            >
                              重新打开
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>

                    {/* Expandable Detail Drawer */}
                    {isExpanded && (
                      <tr className="bg-[#0B0D11]/90">
                        <td colSpan={7} className="px-5 py-4 border-t border-slate-800/80">
                          <div className="space-y-4">
                            {/* Metadata Strip */}
                            <div className="flex flex-wrap items-center justify-between gap-3 pb-3 border-b border-slate-800/80">
                              <div className="flex flex-wrap items-center gap-3 text-xs">
                                <span className="text-slate-400">
                                  完整指纹：
                                  <code className="text-sky-300 ml-1">{issue.fingerprint}</code>
                                </span>
                                <button
                                  type="button"
                                  onClick={() => copyText(issue.fingerprint, '异常指纹')}
                                  className="p-1 rounded bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                                  title="复制指纹"
                                >
                                  <Copy className="w-3 h-3" />
                                </button>
                                <span className="text-slate-400">
                                  路由线索：
                                  <code className="text-slate-200 ml-1">{issue.route_hint || '-'}</code>
                                </span>
                                <span className="text-slate-400">
                                  首次发现：
                                  <span className="text-slate-300 font-mono ml-1">
                                    {formatDateTime(issue.first_seen_at || issue.created_at)}
                                  </span>
                                </span>
                                <span className="text-slate-400">
                                  最近发现：
                                  <span className="text-slate-300 font-mono ml-1">
                                    {formatDateTime(issue.last_seen_at || issue.updated_at)}
                                  </span>
                                </span>
                              </div>

                              <span
                                className={`inline-flex items-center gap-1.5 px-2.5 py-1 rounded-lg border text-xs font-semibold ${
                                  hotUpdatable
                                    ? 'bg-emerald-500/15 border-emerald-500/35 text-emerald-300'
                                    : 'bg-purple-500/15 border-purple-500/35 text-purple-300'
                                }`}
                              >
                                {hotUpdatable ? <Zap className="w-3.5 h-3.5" /> : <Package className="w-3.5 h-3.5" />}
                                {hotUpdatable
                                  ? '可热更新秒级修复（服务端 / 网页端即时生效）'
                                  : '需客户端发版（原生端需构建发布新版本）'}
                              </span>
                            </div>

                            {/* Root-cause & Suggested Fix Card */}
                            <div className="rounded-xl bg-sky-500/10 border border-sky-500/30 p-4 space-y-2">
                              <div className="flex items-center gap-2 text-xs font-semibold text-sky-300">
                                <Sparkles className="w-4 h-4" />
                                自动根因诊断与修复建议
                              </div>
                              {issue.root_cause && (
                                <div className="text-xs text-slate-200 leading-relaxed">
                                  <span className="text-slate-400">可能根因：</span>
                                  {issue.root_cause}
                                </div>
                              )}
                              <div className="text-xs text-sky-100 leading-relaxed whitespace-pre-wrap">
                                {issue.suggested_fix ||
                                  '建议结合下方脱敏堆栈与路由线索定位异常触发路径；如为服务端接口或网页资源异常，可在修复后直接热更新生效。'}
                              </div>
                            </div>

                            {/* Stack Sample */}
                            <div className="space-y-1.5">
                              <div className="flex items-center justify-between">
                                <span className="text-xs font-medium text-slate-400 flex items-center gap-1.5">
                                  <Terminal className="w-3.5 h-3.5 text-slate-400" />
                                  脱敏堆栈采样 (`stack_sample`)
                                </span>
                                {issue.stack_sample && (
                                  <button
                                    type="button"
                                    onClick={() => copyText(issue.stack_sample || '', '脱敏堆栈')}
                                    className="px-2 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-[11px] text-slate-300 inline-flex items-center gap-1 cursor-pointer"
                                  >
                                    <Copy className="w-3 h-3" />
                                    复制堆栈
                                  </button>
                                )}
                              </div>
                              <pre className="p-3.5 rounded-xl bg-slate-950 border border-slate-800 text-[11px] font-mono text-slate-300 overflow-x-auto max-h-56 leading-relaxed whitespace-pre-wrap break-all">
                                {issue.stack_sample || '（该异常未附带堆栈信息）'}
                              </pre>
                            </div>

                            {/* Drawer Actions */}
                            <div className="flex flex-wrap items-center justify-end gap-2 pt-1">
                              {!isResolvedStatus && (
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  onClick={() => void handleUpdateIssueStatus(issue, 'resolved')}
                                  className="px-3.5 py-1.5 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                                >
                                  <CheckCircle2 className="w-3.5 h-3.5" />
                                  标记已解决
                                </button>
                              )}
                              {!isIgnoredStatus && (
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  onClick={() => void handleUpdateIssueStatus(issue, 'ignored')}
                                  className="px-3.5 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                                >
                                  <EyeOff className="w-3.5 h-3.5" />
                                  忽略
                                </button>
                              )}
                              {!isOpenStatus && (
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  onClick={() => void handleUpdateIssueStatus(issue, 'open')}
                                  className="px-3.5 py-1.5 rounded-xl bg-amber-600 hover:bg-amber-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                                >
                                  <RotateCcw className="w-3.5 h-3.5" />
                                  重新打开
                                </button>
                              )}
                            </div>
                          </div>
                        </td>
                      </tr>
                    )}
                  </React.Fragment>
                );
              })}

              {!loadingIssues && issues.length === 0 && (
                <tr>
                  <td colSpan={7} className="px-4 py-12 text-center">
                    <div className="inline-flex flex-col items-center gap-2 text-slate-500">
                      <CheckCircle2 className="w-7 h-7 text-emerald-500/70" />
                      <span className="text-sm text-slate-300 font-medium">当前筛选条件下暂无异常记录</span>
                      <span className="text-xs text-slate-500">
                        24×7 巡检探针与全端匿名异常上报正在静默守护中
                      </span>
                    </div>
                  </td>
                </tr>
              )}

              {loadingIssues && (
                <tr>
                  <td colSpan={7} className="px-4 py-10 text-center text-slate-500 text-sm">
                    正在加载异常巡检列表...
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* R19-M2: Offline Push Channels Status & Connectivity Test Card */}
      <div
        data-testid="push-status-card"
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2.5">
            <div className="w-9 h-9 rounded-xl bg-sky-500/15 border border-sky-500/30 flex items-center justify-center text-sky-300">
              <Bell className="w-4 h-4" />
            </div>
            <div>
              <h3 className="text-sm font-semibold text-white">离线推送通道健康状态与自检</h3>
              <p className="text-xs text-slate-400">
                实时展示 APNs / WebPush / Android 离线通道启用状态与已注册设备数，支持向测试账号发起锁屏推送验证
              </p>
            </div>
          </div>
          <button
            type="button"
            disabled={loadingPushStatus}
            onClick={() => void loadPushStatus()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loadingPushStatus ? 'animate-spin' : ''}`} />
            刷新推送状态
          </button>
        </div>

        {pushStatusErr && (
          <div className="px-3.5 py-2.5 rounded-xl bg-rose-500/15 border border-rose-500/30 text-xs text-rose-200 flex items-center gap-2">
            <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
            <span>{pushStatusErr}</span>
          </div>
        )}

        {!loadingPushStatus && pushStatus && !pushStatus.supported ? (
          <div className="px-3.5 py-3 rounded-xl bg-slate-950/70 border border-slate-800 text-xs text-slate-400">
            当前后端版本暂未开放 <code className="text-slate-300">/api/v1/admin/push/status</code> 接口（升级至 v4.6.10+ 后自动启用）。
          </div>
        ) : (
          <>
            <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
              {/* APNs Channel */}
              <div className="rounded-xl bg-slate-950/75 border border-slate-800 p-3.5 space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-slate-200">Apple APNs (iOS)</span>
                  <span
                    className={`px-2 py-0.5 rounded-full text-[11px] font-medium border ${
                      pushStatus?.apns_enabled
                        ? 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35'
                        : 'bg-slate-800 text-slate-400 border-slate-700'
                    }`}
                  >
                    {pushStatus?.apns_enabled ? '已启用' : '未配置'}
                  </span>
                </div>
                <div className="text-xs text-slate-400 space-y-1">
                  <div>
                    Alert 设备：<span className="text-white font-semibold">{pushStatus?.apns_alert_devices ?? 0}</span>
                    <span className="mx-1.5 text-slate-600">·</span>
                    VoIP 设备：<span className="text-white font-semibold">{pushStatus?.apns_voip_devices ?? 0}</span>
                  </div>
                  {pushStatus?.apns_bundle_id && (
                    <div className="text-[11px] text-slate-500 truncate">
                      Bundle: <code className="text-slate-300">{pushStatus.apns_bundle_id}</code>
                      {pushStatus.apns_sandbox ? ' (Sandbox)' : ' (Prod)'}
                    </div>
                  )}
                </div>
              </div>

              {/* WebPush Channel */}
              <div className="rounded-xl bg-slate-950/75 border border-slate-800 p-3.5 space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-slate-200">WebPush (网页端)</span>
                  <span
                    className={`px-2 py-0.5 rounded-full text-[11px] font-medium border ${
                      pushStatus?.webpush_enabled
                        ? 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35'
                        : 'bg-slate-800 text-slate-400 border-slate-700'
                    }`}
                  >
                    {pushStatus?.webpush_enabled ? '已启用' : '未启用'}
                  </span>
                </div>
                <div className="text-xs text-slate-400">
                  已订阅浏览器：<span className="text-white font-semibold">{pushStatus?.webpush_devices ?? 0}</span>
                </div>
              </div>

              {/* Android Channel */}
              <div className="rounded-xl bg-slate-950/75 border border-slate-800 p-3.5 space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-slate-200">Android 离线通道</span>
                  <span
                    className={`px-2 py-0.5 rounded-full text-[11px] font-medium border ${
                      pushStatus?.android_enabled
                        ? 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35'
                        : 'bg-slate-800 text-slate-400 border-slate-700'
                    }`}
                  >
                    {pushStatus?.android_enabled ? '已启用' : '保活直连模式'}
                  </span>
                </div>
                <div className="text-xs text-slate-400">
                  已注册设备：<span className="text-white font-semibold">{pushStatus?.android_devices ?? 0}</span>
                  <span className="mx-1.5 text-slate-600">·</span>
                  全端设备总计：<span className="text-sky-300 font-semibold">{pushStatus?.total_devices ?? 0}</span>
                </div>
              </div>
            </div>

            {/* Admin Test Push Action */}
            <form
              onSubmit={(e) => void handleSendTestPush(e)}
              className="pt-2 border-t border-slate-800/80 flex flex-wrap items-center gap-2.5"
            >
              <input
                type="text"
                data-testid="push-test-target"
                value={pushTestTarget}
                onChange={(e) => setPushTestTarget(e.target.value)}
                placeholder="目标账号 UID 或用户名（例如 admin）"
                className="flex-1 min-w-[180px] px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
              />
              <input
                type="text"
                value={pushTestBody}
                onChange={(e) => setPushTestBody(e.target.value)}
                placeholder="测试推送正文"
                className="flex-[1.5] min-w-[200px] px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
              />
              <button
                type="submit"
                data-testid="push-test-submit"
                disabled={sendingTestPush || !pushTestTarget.trim()}
                className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 disabled:opacity-50 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer"
              >
                <Send className="w-3.5 h-3.5" />
                {sendingTestPush ? '发送中...' : '发送测试推送'}
              </button>
            </form>

            {pushTestFeedback && (
              <div
                className={`px-3.5 py-2.5 rounded-xl border text-xs flex items-center gap-2 ${
                  pushTestFeedback.ok
                    ? 'bg-emerald-500/15 border-emerald-500/30 text-emerald-200'
                    : 'bg-rose-500/15 border-rose-500/30 text-rose-200'
                }`}
              >
                {pushTestFeedback.ok ? (
                  <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
                ) : (
                  <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
                )}
                <span>{pushTestFeedback.text}</span>
              </div>
            )}
          </>
        )}
      </div>

      <ConfirmActionModal
        open={confirmPurge777000Open}
        danger
        loading={purgingLegacy777000}
        testId="confirm-purge-777000-modal"
        confirmTestId="confirm-purge-777000-submit"
        title="确认清理历史 777000 巡检告警消息？"
        description="将批量删除历史由系统健康巡检写入「发电报 服务通知 (777000)」的旧告警消息，并同步向所有在线客户端广播清理本地缓存。"
        impactSummary="此操作为不可逆的数据清理，仅影响历史巡检告警记录，不会删除正常官方通知与普通聊天记录。"
        confirmText="确认清理"
        onCancel={() => {
          if (!purgingLegacy777000) setConfirmPurge777000Open(false);
        }}
        onConfirm={async () => {
          await handlePurgeLegacy777000();
          setConfirmPurge777000Open(false);
        }}
      />
    </div>
  );
}
