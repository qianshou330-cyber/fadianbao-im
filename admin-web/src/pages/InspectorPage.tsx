import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  Check,
  CheckCircle2,
  Clock,
  Code2,
  Copy,
  Download,
  FileText,
  History,
  Play,
  RefreshCw,
  Search,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Wrench,
  X,
  XCircle,
} from 'lucide-react';
import {
  AdminApiClient,
  copyTextToClipboard,
  InspectorFinding,
  InspectorRepairJob,
  InspectorRepairResponse,
  InspectorSummary,
  InspectorTicketResponse,
} from '../api';
import HealthWatchdogPage from './HealthWatchdogPage';

interface InspectorPageProps {
  client: AdminApiClient;
  autoOpenRepair?: boolean;
  onConsumedAutoOpenRepair?: () => void;
  onSummaryChange?: (summary: InspectorSummary | null) => void;
  unreadHealthAlerts?: number;
  onUnreadAlertsChange?: (count: number) => void;
}

const REPAIR_ACTION_LABELS: Record<string, { title: string; desc: string }> = {
  repair_media_derivatives: {
    title: '媒体衍生图与封面安全回填',
    desc: '补齐存量图片金字塔缩略图、视频封面与音频时长（单次上限 500 条）',
  },
  reindex_mtproto_msg_ids: {
    title: '重索引 MTProto 消息/文件映射',
    desc: '幂等补建缺失的 mtproto_msg_ids 映射并热刷网关内存缓存',
  },
  prune_stale_unconfirmed_sessions: {
    title: '清理超期未确认/幽灵会话',
    desc: '严格仅清理 >24h 未确认及无密钥幽灵会话，绝不触碰任何已确认设备',
  },
  refresh_routes_and_oss_sync: {
    title: '刷新签名路由并同步 OSS 一致性',
    desc: '重验 Ed25519 路由并广播 UpdateConfig，校验托管一致性',
  },
  warm_cdn_media_cache: {
    title: '预热边缘 CDN 媒体与头像缓存',
    desc: '并发预热近期热点媒体与头像至边缘加速节点',
  },
  cleanup_stuck_upload_temps: {
    title: '清理滞留上传临时文件',
    desc: '仅清理 >30 分钟无人使用的孤儿 .tmp 上传分片并释放内存',
  },
  db_maintenance_safe: {
    title: '安全数据库维护与统计刷新',
    desc: '滚动清理 >30 天巡检历史并执行无锁 ANALYZE 刷新查询计划',
  },
};

const SEVERITY_ORDER = ['P0', 'P1', 'P2'] as const;

function severityMeta(sev: string) {
  const s = (sev || 'P2').toUpperCase();
  if (s === 'P0') {
    return {
      key: 'P0',
      label: 'P0 严重阻塞',
      badge: 'bg-rose-500/20 text-rose-300 border-rose-500/40',
      ring: 'border-rose-500/35 bg-rose-500/[0.04]',
      heading: 'text-rose-300',
    };
  }
  if (s === 'P1') {
    return {
      key: 'P1',
      label: 'P1 重要异常',
      badge: 'bg-amber-500/20 text-amber-300 border-amber-500/40',
      ring: 'border-amber-500/30 bg-amber-500/[0.03]',
      heading: 'text-amber-300',
    };
  }
  return {
    key: 'P2',
    label: 'P2 优化提示',
    badge: 'bg-sky-500/20 text-sky-300 border-sky-500/40',
    ring: 'border-sky-500/25 bg-sky-500/[0.02]',
    heading: 'text-sky-300',
  };
}

function findingStatusMeta(status: string) {
  switch ((status || '').toLowerCase()) {
    case 'verified_fixed':
      return { label: '已自动复验转绿', cls: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35' };
    case 'resolved':
      return { label: '已解决', cls: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35' };
    case 'ignored':
      return { label: '已忽略', cls: 'bg-slate-700/50 text-slate-400 border-slate-600' };
    default:
      return { label: '待处理', cls: 'bg-rose-500/15 text-rose-300 border-rose-500/35' };
  }
}

function formatDateTime(raw?: string | null): string {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function parsePlatforms(raw?: string): string[] {
  if (!raw) return [];
  return raw
    .split(/[,，/\s]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function safePrettyJson(raw?: string | Record<string, any> | null): string {
  if (!raw) return '';
  if (typeof raw === 'object') {
    try {
      return JSON.stringify(raw, null, 2);
    } catch {
      return String(raw);
    }
  }
  const trimmed = String(raw).trim();
  if (!trimmed || trimmed === '{}' || trimmed === '[]') return '';
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return trimmed;
  }
}

export default function InspectorPage({
  client,
  autoOpenRepair,
  onConsumedAutoOpenRepair,
  onSummaryChange,
  unreadHealthAlerts = 0,
  onUnreadAlertsChange,
}: InspectorPageProps) {
  const [subTab, setSubTab] = useState<'inspector' | 'watchdog'>('inspector');
  const [summary, setSummary] = useState<InspectorSummary | null>(null);
  const [findings, setFindings] = useState<InspectorFinding[]>([]);
  const [jobs, setJobs] = useState<InspectorRepairJob[]>([]);
  const [loading, setLoading] = useState(true);
  const [scanning, setScanning] = useState(false);
  const [statusFilter, setStatusFilter] = useState<'open' | 'verified_fixed' | 'resolved' | 'ignored' | 'all'>('open');
  const [severityFilter, setSeverityFilter] = useState<'all' | 'P0' | 'P1' | 'P2'>('all');
  const [query, setQuery] = useState('');
  const [toast, setToast] = useState<{ type: 'ok' | 'err'; text: string } | null>(null);
  const [updatingFindingId, setUpdatingFindingId] = useState<number | null>(null);

  // Dry-run & Execute modal state
  const [repairModal, setRepairModal] = useState<{
    open: boolean;
    title: string;
    findingIds?: number[];
    actionKeys?: string[];
    loadingDryRun: boolean;
    executing: boolean;
    dryRunRes?: InspectorRepairResponse;
    liveRes?: InspectorRepairResponse;
    error?: string;
  }>({
    open: false,
    title: '',
    loadingDryRun: false,
    executing: false,
  });

  // Ticket modal state
  const [ticketModal, setTicketModal] = useState<{
    open: boolean;
    loading: boolean;
    finding?: InspectorFinding;
    ticket?: InspectorTicketResponse;
    error?: string;
    copied?: boolean;
  }>({
    open: false,
    loading: false,
  });

  const onSummaryChangeRef = useRef(onSummaryChange);
  onSummaryChangeRef.current = onSummaryChange;
  const reqSeqRef = useRef(0);
  const dryRunReqSeqRef = useRef(0);
  const ticketReqSeqRef = useRef(0);
  const isMountedRef = useRef(true);
  const isLiveRepairingRef = useRef(false);
  const toastTimerRef = useRef<number | null>(null);
  const ticketCopyTimerRef = useRef<number | null>(null);

  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      isLiveRepairingRef.current = false;
      dryRunReqSeqRef.current += 1;
      ticketReqSeqRef.current += 1;
      if (toastTimerRef.current !== null) {
        window.clearTimeout(toastTimerRef.current);
      }
      if (ticketCopyTimerRef.current !== null) {
        window.clearTimeout(ticketCopyTimerRef.current);
      }
    };
  }, []);

  const closeDryRunModal = useCallback(() => {
    if (isLiveRepairingRef.current) return;
    dryRunReqSeqRef.current += 1;
    setRepairModal({
      open: false,
      title: '',
      loadingDryRun: false,
      executing: false,
    });
  }, []);

  const closeTicketModal = useCallback(() => {
    ticketReqSeqRef.current += 1;
    if (ticketCopyTimerRef.current !== null) {
      window.clearTimeout(ticketCopyTimerRef.current);
      ticketCopyTimerRef.current = null;
    }
    setTicketModal({ open: false, loading: false });
  }, []);

  useEffect(() => {
    if (!repairModal.open && !ticketModal.open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      if (ticketModal.open) {
        closeTicketModal();
      } else if (repairModal.open && !repairModal.executing) {
        closeDryRunModal();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [repairModal.open, repairModal.executing, ticketModal.open, closeDryRunModal, closeTicketModal]);

  const showToast = useCallback((type: 'ok' | 'err', text: string) => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast({ type, text });
    toastTimerRef.current = window.setTimeout(() => {
      setToast(null);
      toastTimerRef.current = null;
    }, 5000);
  }, []);

  const probeTotal = summary && summary.probes_total > 0 ? summary.probes_total : 15;

  const loadAll = useCallback(async (silent = false): Promise<InspectorSummary | null> => {
    const seq = ++reqSeqRef.current;
    if (!silent) setLoading(true);
    try {
      const [sum, fRes, jRes] = await Promise.all([
        client.getInspectorSummary(),
        client.listInspectorFindings({ status: statusFilter }),
        client.listInspectorJobs(30),
      ]);
      if (seq !== reqSeqRef.current) return null;
      setSummary(sum);
      setFindings(fRes.findings || []);
      setJobs(jRes.jobs || []);
      onSummaryChangeRef.current?.(sum);
      return sum;
    } catch (err) {
      if (seq !== reqSeqRef.current) return null;
      if (!silent) {
        showToast('err', `加载自动巡检数据失败：${err instanceof Error ? err.message : '未知错误'}`);
      }
      return null;
    } finally {
      if (seq === reqSeqRef.current && !silent) setLoading(false);
    }
  }, [client, statusFilter, showToast]);

  useEffect(() => {
    void loadAll();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [loadAll]);

  const handleScanNow = async () => {
    if (scanning) return;
    setScanning(true);
    try {
      const scanRes = await client.triggerInspectorScan();
      const freshSummary = await loadAll(true);
      const scannedTotal =
        (freshSummary && freshSummary.probes_total > 0 ? freshSummary.probes_total : 0) ||
        (scanRes?.summary && scanRes.summary.probes_total > 0 ? scanRes.summary.probes_total : 0) ||
        (Array.isArray(scanRes?.results) && scanRes.results.length > 0 ? scanRes.results.length : 0) ||
        (Array.isArray(scanRes?.probes) && scanRes.probes.length > 0 ? scanRes.probes.length : 0) ||
        probeTotal;
      showToast('ok', `已完成 ${scannedTotal} 大核心业务域全面巡检并更新缺陷清单`);
    } catch (err) {
      showToast('err', `触发全面巡检失败：${err instanceof Error ? err.message : '未知错误'}`);
    } finally {
      setScanning(false);
    }
  };

  const handleUpdateFindingStatus = async (
    finding: InspectorFinding,
    nextStatus: 'resolved' | 'ignored' | 'open',
  ) => {
    if (updatingFindingId !== null) return;
    setUpdatingFindingId(finding.id);
    try {
      await client.updateInspectorFindingStatus(finding.id, nextStatus);
      await loadAll(true);
      const msg = nextStatus === 'resolved'
        ? `已将「${finding.title}」标记为已处理，巡检横幅与统计已实时更新`
        : nextStatus === 'ignored'
          ? `已忽略「${finding.title}」，巡检横幅与统计已实时更新`
          : `已重新打开「${finding.title}」，该异常已回到待处理异常清单`;
      showToast('ok', msg);
    } catch (err) {
      showToast('err', `更新异常状态失败：${err instanceof Error ? err.message : '未知错误'}`);
    } finally {
      setUpdatingFindingId(null);
    }
  };

  const openDryRunRepair = useCallback(
    async (opts: { title: string; findingIds?: number[]; actionKeys?: string[] }) => {
      if (isLiveRepairingRef.current) return;
      const seq = ++dryRunReqSeqRef.current;
      setRepairModal({
        open: true,
        title: opts.title,
        findingIds: opts.findingIds,
        actionKeys: opts.actionKeys,
        loadingDryRun: true,
        executing: false,
      });
      try {
        const res = await client.runInspectorRepair({
          dry_run: true,
          ...(opts.findingIds?.length ? { finding_ids: opts.findingIds } : {}),
          ...(opts.actionKeys?.length === 1
            ? { action_key: opts.actionKeys[0] }
            : opts.actionKeys?.length
              ? { action_keys: opts.actionKeys }
              : {}),
        });
        if (seq !== dryRunReqSeqRef.current) return;
        setRepairModal((prev) => ({
          ...prev,
          loadingDryRun: false,
          dryRunRes: res,
        }));
      } catch (err) {
        if (seq !== dryRunReqSeqRef.current) return;
        setRepairModal((prev) => ({
          ...prev,
          loadingDryRun: false,
          error: err instanceof Error ? err.message : 'Dry-Run 影响评估失败',
        }));
      } finally {
        if (seq !== dryRunReqSeqRef.current) return;
        setRepairModal((prev) => (prev.loadingDryRun ? { ...prev, loadingDryRun: false } : prev));
      }
    },
    [client],
  );

  // Auto-open Dry-Run modal when triggered from global top alert banner
  useEffect(() => {
    if (!autoOpenRepair) return;
    if (subTab !== 'inspector') {
      setSubTab('inspector');
    }
    if (statusFilter !== 'open') {
      setStatusFilter('open');
      return;
    }
    if (loading) return;
    onConsumedAutoOpenRepair?.();
    if (summary && summary.auto_repairable_count > 0) {
      const repairableFindings = findings.filter(
        (f) => f.status === 'open' && Boolean(f.repair_action?.trim()),
      );
      const ids = repairableFindings.map((f) => f.id);
      const actionKeys = Array.from(
        new Set(repairableFindings.map((f) => (f.repair_action || '').trim()).filter(Boolean)),
      );
      void openDryRunRepair({
        title: `一键深度修复全部可自愈异常（${summary.auto_repairable_count} 项）`,
        findingIds: ids.length ? ids : undefined,
        actionKeys: actionKeys.length ? actionKeys : undefined,
      });
    }
  }, [autoOpenRepair, subTab, statusFilter, loading, summary, findings, onConsumedAutoOpenRepair, openDryRunRepair]);

  const handleConfirmLiveRepair = async () => {
    if (repairModal.executing || isLiveRepairingRef.current) return;
    const seq = ++dryRunReqSeqRef.current;
    const targetFindingIds = repairModal.findingIds;
    const targetActionKeys = repairModal.actionKeys;
    isLiveRepairingRef.current = true;
    setRepairModal((prev) => ({ ...prev, executing: true, error: undefined }));
    try {
      let res: InspectorRepairResponse;
      try {
        res = await client.runInspectorRepair({
          dry_run: false,
          ...(targetFindingIds?.length ? { finding_ids: targetFindingIds } : {}),
          ...(targetActionKeys?.length === 1
            ? { action_key: targetActionKeys[0] }
            : targetActionKeys?.length
              ? { action_keys: targetActionKeys }
              : {}),
        });
      } finally {
        isLiveRepairingRef.current = false;
      }
      if (seq === dryRunReqSeqRef.current) {
        setRepairModal((prev) => ({
          ...prev,
          executing: false,
          liveRes: res,
          error: undefined,
        }));
      }
      if (isMountedRef.current) {
        await loadAll(true);
      }
      if (seq === dryRunReqSeqRef.current) {
        showToast('ok', '深度修复执行完成，已自动复验相关探针并刷新缺陷清单与历史记录');
      }
    } catch (err) {
      if (seq !== dryRunReqSeqRef.current) return;
      isLiveRepairingRef.current = false;
      setRepairModal((prev) => ({
        ...prev,
        executing: false,
        error: err instanceof Error ? err.message : '执行深度修复失败',
      }));
    } finally {
      if (seq === dryRunReqSeqRef.current) {
        isLiveRepairingRef.current = false;
        setRepairModal((prev) => (prev.executing ? { ...prev, executing: false } : prev));
      }
    }
  };

  const handleExportTicket = async (finding: InspectorFinding) => {
    const seq = ++ticketReqSeqRef.current;
    if (ticketCopyTimerRef.current !== null) {
      window.clearTimeout(ticketCopyTimerRef.current);
      ticketCopyTimerRef.current = null;
    }
    setTicketModal({ open: true, loading: true, finding });
    try {
      const ticket = await client.exportInspectorFindingTicket(finding.id);
      if (seq !== ticketReqSeqRef.current) return;
      setTicketModal({ open: true, loading: false, finding, ticket });
    } catch (err) {
      if (seq !== ticketReqSeqRef.current) return;
      setTicketModal({
        open: true,
        loading: false,
        finding,
        error: err instanceof Error ? err.message : '导出诊断工单失败',
      });
    } finally {
      if (seq !== ticketReqSeqRef.current) return;
      setTicketModal((prev) => (prev.loading ? { ...prev, loading: false } : prev));
    }
  };

  const handleCopyTicket = async () => {
    const md = ticketModal.ticket?.markdown || '';
    if (!md) return;
    const seq = ticketReqSeqRef.current;
    const ok = await copyTextToClipboard(md);
    if (seq !== ticketReqSeqRef.current) return;
    if (ok) {
      if (ticketCopyTimerRef.current !== null) {
        window.clearTimeout(ticketCopyTimerRef.current);
      }
      setTicketModal((prev) => ({ ...prev, copied: true }));
      ticketCopyTimerRef.current = window.setTimeout(() => {
        ticketCopyTimerRef.current = null;
        if (seq !== ticketReqSeqRef.current) return;
        setTicketModal((prev) => ({ ...prev, copied: false }));
      }, 2500);
    } else {
      showToast('err', '剪贴板写入受限，请直接点击「下载 .md 工单」');
    }
  };

  const handleDownloadTicket = () => {
    const md = ticketModal.ticket?.markdown || '';
    if (!md) return;
    const fid = ticketModal.finding?.id ?? ticketModal.ticket?.finding_id ?? 'report';
    const blob = new Blob([md], { type: 'text/markdown;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `fadianbao-defect-ticket-${fid}.md`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  const filteredFindings = useMemo(() => {
    const q = query.trim().toLowerCase();
    return findings.filter((f) => {
      if (severityFilter !== 'all' && (f.severity || '').toUpperCase() !== severityFilter) return false;
      if (!q) return true;
      return (
        (f.title || '').toLowerCase().includes(q) ||
        (f.summary || '').toLowerCase().includes(q) ||
        (f.root_cause || '').toLowerCase().includes(q) ||
        (f.probe_key || '').toLowerCase().includes(q) ||
        (f.category || '').toLowerCase().includes(q) ||
        (f.affected_platforms || '').toLowerCase().includes(q)
      );
    });
  }, [findings, severityFilter, query]);

  const groupedFindings = useMemo(() => {
    const groups: Record<string, InspectorFinding[]> = { P0: [], P1: [], P2: [] };
    for (const f of filteredFindings) {
      const k = (f.severity || 'P2').toUpperCase();
      if (k === 'P0' || k === 'P1' || k === 'P2') {
        groups[k].push(f);
      } else {
        groups.P2.push(f);
      }
    }
    return groups;
  }, [filteredFindings]);

  const openRepairableFindings = useMemo(
    () => findings.filter((f) => f.status === 'open' && Boolean(f.repair_action?.trim())),
    [findings],
  );

  const openCount = summary?.open_count ?? 0;
  const repairableCount = summary?.auto_repairable_count ?? openRepairableFindings.length;
  const codeDefectCount = summary?.code_defect_count ?? Math.max(0, openCount - repairableCount);

  return (
    <div className="space-y-6">
      {/* Unified Sub-Tab Switcher (Dynamic 15-Probe Auto-Inspector + System Component Health & Timeline) */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/90 pb-3">
        <div className="inline-flex p-1 rounded-xl bg-slate-900 border border-slate-800">
          <button
            type="button"
            onClick={() => setSubTab('inspector')}
            className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer transition ${
              subTab === 'inspector'
                ? 'bg-sky-500/20 text-sky-300 border border-sky-500/35'
                : 'text-slate-400 hover:text-white border border-transparent'
            }`}
          >
            <ShieldCheck className="w-3.5 h-3.5" />
            <span>{probeTotal} 大探针与深度修复工作台</span>
            {openCount > 0 && (
              <span className="px-1.5 py-0.5 rounded-full bg-amber-500 text-slate-950 text-[10px] font-bold leading-none">
                {openCount}
              </span>
            )}
          </button>
          <button
            type="button"
            onClick={() => setSubTab('watchdog')}
            className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer transition ${
              subTab === 'watchdog'
                ? 'bg-emerald-500/20 text-emerald-300 border border-emerald-500/35'
                : 'text-slate-400 hover:text-white border border-transparent'
            }`}
          >
            <Activity className="w-3.5 h-3.5" />
            <span>系统组件健康与告警时间线</span>
            {unreadHealthAlerts > 0 && (
              <span className="px-1.5 py-0.5 rounded-full bg-rose-500 text-white text-[10px] font-bold leading-none">
                {unreadHealthAlerts}
              </span>
            )}
          </button>
        </div>
        <span className="text-[11px] text-slate-500">
          已合并智能探针巡检与节点看门狗 · 统一入口管理
        </span>
      </div>

      {subTab === 'watchdog' ? (
        <HealthWatchdogPage client={client} onUnreadAlertsChange={onUnreadAlertsChange} />
      ) : (
        <>
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2.5 flex-wrap">
            <h2 className="text-xl font-bold text-white flex items-center gap-2">
              <ShieldCheck className="w-6 h-6 text-sky-400" />
              7×24 智能巡检与深度修复中心
            </h2>
            {summary && (
              <span
                className={`px-2.5 py-0.5 rounded-full text-xs font-semibold border ${
                  openCount === 0
                    ? 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35'
                    : summary.open_p0 > 0
                      ? 'bg-rose-500/15 text-rose-300 border-rose-500/35'
                      : 'bg-amber-500/15 text-amber-300 border-amber-500/35'
                }`}
              >
                {openCount === 0 ? '全部探针健康 · 0 缺陷' : `发现 ${openCount} 项待处理异常`}
              </span>
            )}
          </div>
          <p className="text-xs text-slate-400 mt-1">
            7×24 覆盖 {probeTotal} 大核心业务域合成探针与四端异常聚合；所有深度修复严格限定于 7 大安全幂等白名单，先 Dry-Run 影响预览、确认后执行并自动复验转绿。
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <button
            type="button"
            disabled={scanning}
            onClick={() => void handleScanNow()}
            data-testid="inspector-scan-now"
            className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 border border-slate-700 text-slate-100 text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${scanning ? 'animate-spin' : ''}`} />
            {scanning ? '全面巡检中…' : '立即全面巡检'}
          </button>

          {repairableCount > 0 && (
            <button
              type="button"
              data-testid="inspector-repair-all"
              onClick={() =>
                void openDryRunRepair({
                  title: `一键深度修复全部可自愈异常（${repairableCount} 项）`,
                  findingIds: openRepairableFindings.map((f) => f.id),
                  actionKeys: Array.from(
                    new Set(openRepairableFindings.map((f) => f.repair_action.trim()).filter(Boolean)),
                  ),
                })
              }
              className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 shadow-sm shadow-sky-900/50 cursor-pointer"
            >
              <Wrench className="w-3.5 h-3.5" />
              一键深度修复全部（{repairableCount} 项 · Dry-Run 预览）
            </button>
          )}
        </div>
      </div>

      {/* Toast */}
      {toast && (
        <div
          className={`px-4 py-3 rounded-xl border text-xs flex items-center gap-2 ${
            toast.type === 'ok'
              ? 'bg-emerald-500/15 border-emerald-500/35 text-emerald-200'
              : 'bg-rose-500/15 border-rose-500/35 text-rose-200'
          }`}
        >
          {toast.type === 'ok' ? (
            <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
          ) : (
            <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          )}
          <span>{toast.text}</span>
        </div>
      )}

      {/* KPI Cards */}
      <div className="grid grid-cols-2 lg:grid-cols-5 gap-3.5">
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-[11px] text-slate-400 flex items-center gap-1.5">
            <ShieldAlert className="w-3.5 h-3.5 text-rose-400" />
            待处理异常总计
          </div>
          <div className="text-2xl font-bold text-white mt-1.5">{openCount}</div>
          <div className="text-[11px] text-slate-400 mt-1 flex items-center gap-2">
            <span className="text-rose-300">P0: {summary?.open_p0 ?? 0}</span>
            <span className="text-amber-300">P1: {summary?.open_p1 ?? 0}</span>
            <span className="text-sky-300">P2: {summary?.open_p2 ?? 0}</span>
          </div>
        </div>

        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-[11px] text-slate-400 flex items-center gap-1.5">
            <Wrench className="w-3.5 h-3.5 text-emerald-400" />
            可安全一键深度修复
          </div>
          <div className="text-2xl font-bold text-emerald-300 mt-1.5">{repairableCount}</div>
          <div className="text-[11px] text-slate-500 mt-1">白名单幂等动作 · 先演练再执行</div>
        </div>

        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-[11px] text-slate-400 flex items-center gap-1.5">
            <Code2 className="w-3.5 h-3.5 text-amber-400" />
            代码/架构级缺陷
          </div>
          <div className="text-2xl font-bold text-amber-300 mt-1.5">{codeDefectCount}</div>
          <div className="text-[11px] text-slate-500 mt-1">严禁热改 · 支持一键导出工单</div>
        </div>

        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-[11px] text-slate-400 flex items-center gap-1.5">
            <Sparkles className="w-3.5 h-3.5 text-sky-400" />
            业务合成探针健康率
          </div>
          <div className="text-2xl font-bold text-sky-300 mt-1.5">
            {summary ? `${summary.probes_healthy} / ${summary.probes_total}` : '-'}
          </div>
          <div className="text-[11px] text-slate-500 mt-1">
            {summary?.probes_failing ? `${summary.probes_failing} 项探针告警` : '全部探针通过'}
          </div>
        </div>

        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 col-span-2 lg:col-span-1">
          <div className="text-[11px] text-slate-400 flex items-center gap-1.5">
            <Clock className="w-3.5 h-3.5 text-slate-400" />
            最近自动巡检时间
          </div>
          <div className="text-sm font-semibold text-slate-100 mt-2 break-all">
            {formatDateTime(summary?.last_scan_at)}
          </div>
          <div className="text-[11px] text-slate-500 mt-1">自动轮询 · 零打扰用户</div>
        </div>
      </div>

      {/* Filters */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <div className="inline-flex rounded-xl bg-slate-950 border border-slate-800 p-1 text-xs">
            {(
              [
                { k: 'open', label: '待处理异常' },
                { k: 'verified_fixed', label: '已复验转绿' },
                { k: 'resolved', label: '已人工处理' },
                { k: 'ignored', label: '已忽略' },
                { k: 'all', label: '全部记录' },
              ] as const
            ).map((opt) => (
              <button
                key={opt.k}
                type="button"
                onClick={() => setStatusFilter(opt.k)}
                className={`px-3 py-1 rounded-lg transition cursor-pointer ${
                  statusFilter === opt.k
                    ? 'bg-sky-500/20 text-sky-300 font-semibold'
                    : 'text-slate-400 hover:text-slate-200'
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>

          <div className="inline-flex rounded-xl bg-slate-950 border border-slate-800 p-1 text-xs">
            {(['all', 'P0', 'P1', 'P2'] as const).map((sev) => (
              <button
                key={sev}
                type="button"
                onClick={() => setSeverityFilter(sev)}
                className={`px-2.5 py-1 rounded-lg transition cursor-pointer ${
                  severityFilter === sev
                    ? 'bg-slate-800 text-white font-semibold'
                    : 'text-slate-400 hover:text-slate-200'
                }`}
              >
                {sev === 'all' ? '全部等级' : sev}
              </button>
            ))}
          </div>
        </div>

        <div className="relative w-full sm:w-72">
          <Search className="w-3.5 h-3.5 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
          <input
            type="text"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="搜索标题、根因、探针名或受影响端…"
            className="w-full pl-8 pr-3 py-1.5 rounded-xl bg-slate-950 border border-slate-800 text-xs text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
          />
        </div>
      </div>

      {/* Findings grouped by P0 / P1 / P2 */}
      {loading ? (
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-10 text-center text-xs text-slate-400">
          正在加载 24h 自动巡检缺陷清单…
        </div>
      ) : filteredFindings.length === 0 ? (
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-10 text-center space-y-2">
          <CheckCircle2 className="w-9 h-9 text-emerald-400 mx-auto" />
          <div className="text-sm font-semibold text-white">当前筛选条件下暂无异常项</div>
          <p className="text-xs text-slate-400">
            所有业务探针均运行平稳，可点击右上角「立即全面巡检」主动执行一轮实时核查。
          </p>
        </div>
      ) : (
        <div className="space-y-5">
          {SEVERITY_ORDER.map((sev) => {
            const list = groupedFindings[sev];
            if (!list || list.length === 0) return null;
            const meta = severityMeta(sev);
            return (
              <section key={sev} className="space-y-3">
                <div className="flex items-center justify-between">
                  <h3 className={`text-sm font-bold flex items-center gap-2 ${meta.heading}`}>
                    <span className={`px-2 py-0.5 rounded-md text-[11px] border ${meta.badge}`}>{meta.label}</span>
                    <span>共 {list.length} 项</span>
                  </h3>
                </div>

                <div className="space-y-3">
                  {list.map((finding) => {
                    const isRepairable = Boolean(finding.repair_action && finding.repair_action.trim());
                    const actionMeta = isRepairable ? REPAIR_ACTION_LABELS[finding.repair_action.trim()] : undefined;
                    const platforms = parsePlatforms(finding.affected_platforms);
                    const stMeta = findingStatusMeta(finding.status);
                    const isUpdatingThis = updatingFindingId === finding.id;
                    return (
                      <div
                        key={finding.id}
                        data-finding-id={finding.id}
                        className={`rounded-2xl border p-4 space-y-3 ${meta.ring}`}
                      >
                        <div className="flex flex-wrap items-start justify-between gap-3">
                          <div className="space-y-1 min-w-0 flex-1">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className={`px-2 py-0.5 rounded-md text-[11px] font-bold border ${meta.badge}`}>
                                {finding.severity}
                              </span>
                              <span className={`px-2 py-0.5 rounded-md text-[11px] font-medium border ${stMeta.cls}`}>
                                {stMeta.label}
                              </span>
                              {isRepairable ? (
                                <span className="px-2 py-0.5 rounded-md text-[11px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/35 inline-flex items-center gap-1">
                                  <Wrench className="w-3 h-3" />
                                  可安全一键深度修复 · {actionMeta?.title || finding.repair_action}
                                </span>
                              ) : (
                                <span className="px-2 py-0.5 rounded-md text-[11px] font-medium bg-purple-500/15 text-purple-300 border border-purple-500/35 inline-flex items-center gap-1">
                                  <Code2 className="w-3 h-3" />
                                  代码/架构级缺陷（需研发修复）
                                </span>
                              )}
                              <code className="text-[11px] text-slate-500">{finding.probe_key}</code>
                            </div>

                            <h4 className="text-sm font-semibold text-white">{finding.title}</h4>
                            {finding.summary && (
                              <p className="text-xs text-slate-300 leading-relaxed">{finding.summary}</p>
                            )}
                          </div>

                          <div className="flex flex-wrap items-center gap-2 shrink-0">
                            {isRepairable && finding.status === 'open' && (
                              <button
                                type="button"
                                onClick={() =>
                                  void openDryRunRepair({
                                    title: `深度修复：${finding.title}`,
                                    findingIds: [finding.id],
                                    actionKeys: [finding.repair_action.trim()],
                                  })
                                }
                                className="px-3 py-1.5 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer"
                              >
                                <Play className="w-3.5 h-3.5" />
                                Dry-Run 预览并修复
                              </button>
                            )}
                            {finding.status === 'open' && (
                              <>
                                <button
                                  type="button"
                                  data-testid={`inspector-finding-resolve-${finding.id}`}
                                  disabled={updatingFindingId !== null}
                                  onClick={() => void handleUpdateFindingStatus(finding, 'resolved')}
                                  className="px-3 py-1.5 rounded-xl bg-emerald-600/90 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                                >
                                  <Check className="w-3.5 h-3.5" />
                                  {isUpdatingThis ? '处理中…' : '标记已处理'}
                                </button>
                                <button
                                  type="button"
                                  data-testid={`inspector-finding-ignore-${finding.id}`}
                                  disabled={updatingFindingId !== null}
                                  onClick={() => void handleUpdateFindingStatus(finding, 'ignored')}
                                  className="px-3 py-1.5 rounded-xl bg-slate-800/90 hover:bg-slate-700 border border-slate-700 text-slate-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                                >
                                  <X className="w-3.5 h-3.5" />
                                  忽略
                                </button>
                              </>
                            )}
                            {(finding.status === 'resolved' || finding.status === 'ignored') && (
                              <button
                                type="button"
                                data-testid={`inspector-finding-reopen-${finding.id}`}
                                disabled={updatingFindingId !== null}
                                onClick={() => void handleUpdateFindingStatus(finding, 'open')}
                                className="px-3 py-1.5 rounded-xl bg-amber-600/20 hover:bg-amber-600/35 border border-amber-500/35 text-amber-200 text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                              >
                                <RefreshCw className={`w-3.5 h-3.5 ${isUpdatingThis ? 'animate-spin' : ''}`} />
                                {isUpdatingThis ? '处理中…' : '重新打开'}
                              </button>
                            )}
                            <button
                              type="button"
                              onClick={() => void handleExportTicket(finding)}
                              className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 border border-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer"
                            >
                              <FileText className="w-3.5 h-3.5" />
                              导出诊断工单
                            </button>
                          </div>
                        </div>

                        <div className="grid grid-cols-1 md:grid-cols-2 gap-3 text-xs bg-slate-950/60 border border-slate-800/80 rounded-xl p-3">
                          <div>
                            <div className="text-[11px] text-slate-500 mb-0.5">根因定位</div>
                            <div className="text-slate-200 leading-relaxed">
                              {finding.root_cause || '待结合探针样本进一步排查'}
                            </div>
                          </div>
                          <div className="space-y-1.5">
                            <div className="text-[11px] text-slate-500">影响端与频次</div>
                            <div className="flex flex-wrap items-center gap-1.5">
                              {platforms.length > 0 ? (
                                platforms.map((pl) => (
                                  <span
                                    key={pl}
                                    className="px-2 py-0.5 rounded-md bg-slate-800 text-slate-300 text-[11px]"
                                  >
                                    {pl}
                                  </span>
                                ))
                              ) : (
                                <span className="text-slate-400">全端 / 服务端</span>
                              )}
                              <span className="text-slate-500 ml-auto">
                                累计检出 {finding.occurrence_count || 1} 次 · 最近：{formatDateTime(finding.last_seen_at)}
                              </span>
                            </div>
                          </div>
                        </div>
                      </div>
                    );
                  })}
                </div>
              </section>
            );
          })}
        </div>
      )}

      {/* Repair Job Audit History */}
      <section className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex items-center justify-between gap-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <History className="w-4 h-4 text-sky-400" />
            深度修复执行审计记录（最近 30 条）
          </div>
          <button
            type="button"
            onClick={() => void loadAll(true)}
            className="text-xs text-slate-400 hover:text-slate-200 inline-flex items-center gap-1 cursor-pointer"
          >
            <RefreshCw className="w-3.5 h-3.5" />
            刷新记录
          </button>
        </div>

        {jobs.length === 0 ? (
          <div className="text-xs text-slate-500 py-6 text-center">暂无深度修复或 Dry-Run 演练记录</div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs">
              <thead className="text-[11px] text-slate-400 border-b border-slate-800">
                <tr>
                  <th className="py-2 pr-3">ID</th>
                  <th className="py-2 pr-3">修复动作</th>
                  <th className="py-2 pr-3">模式</th>
                  <th className="py-2 pr-3">状态</th>
                  <th className="py-2 pr-3">操作人</th>
                  <th className="py-2 pr-3">时间</th>
                  <th className="py-2">影响预览 / 执行结果</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-800/70">
                {jobs.map((job) => {
                  const label = REPAIR_ACTION_LABELS[job.action_key]?.title || job.action_key;
                  const summaryStr =
                    job.error_text ||
                    safePrettyJson(job.dry_run ? job.preview_json : job.result_json || job.preview_json);
                  return (
                    <tr key={job.id} className="align-top">
                      <td className="py-2.5 pr-3 text-slate-400 font-mono">#{job.id}</td>
                      <td className="py-2.5 pr-3">
                        <div className="text-slate-100 font-medium">{label}</div>
                        <code className="text-[10px] text-slate-500">{job.action_key}</code>
                      </td>
                      <td className="py-2.5 pr-3">
                        <span
                          className={`px-2 py-0.5 rounded-full text-[10px] font-medium border ${
                            job.dry_run
                              ? 'bg-sky-500/15 text-sky-300 border-sky-500/30'
                              : 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30'
                          }`}
                        >
                          {job.dry_run ? 'Dry-Run 演练' : '正式执行'}
                        </span>
                      </td>
                      <td className="py-2.5 pr-3">
                        <span
                          className={`inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[10px] font-medium ${
                            job.status === 'succeeded'
                              ? 'bg-emerald-500/15 text-emerald-300'
                              : job.status === 'failed'
                                ? 'bg-rose-500/15 text-rose-300'
                                : 'bg-amber-500/15 text-amber-300'
                          }`}
                        >
                          {job.status === 'succeeded' ? (
                            <CheckCircle2 className="w-3 h-3" />
                          ) : job.status === 'failed' ? (
                            <XCircle className="w-3 h-3" />
                          ) : (
                            <Clock className="w-3 h-3" />
                          )}
                          {job.status}
                        </span>
                      </td>
                      <td className="py-2.5 pr-3 text-slate-300">{job.triggered_by || '-'}</td>
                      <td className="py-2.5 pr-3 text-slate-400 whitespace-nowrap">
                        {formatDateTime(job.started_at)}
                      </td>
                      <td className="py-2.5 max-w-md">
                        {summaryStr ? (
                          <pre className="text-[10px] text-slate-300 bg-slate-950/80 border border-slate-800 rounded-lg p-2 overflow-x-auto max-h-24 whitespace-pre-wrap break-all">
                            {summaryStr}
                          </pre>
                        ) : (
                          <span className="text-slate-500">-</span>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* Dry-Run Impact Preview & Confirmation Modal */}
      {repairModal.open && (
        <div
          className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4"
          onClick={(e) => {
            if (e.target === e.currentTarget && !repairModal.executing) closeDryRunModal();
          }}
        >
          <div className="w-full max-w-2xl bg-[#111318] border border-slate-700/80 rounded-2xl shadow-2xl overflow-hidden">
            <div className="px-5 py-4 border-b border-slate-800 flex items-center justify-between gap-3">
              <div className="flex items-center gap-2 text-sm font-bold text-white">
                <Wrench className="w-4 h-4 text-sky-400" />
                <span>{repairModal.title || '安全深度修复影响预览'}</span>
              </div>
              <button
                type="button"
                disabled={repairModal.executing}
                onClick={closeDryRunModal}
                className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="p-5 space-y-4 max-h-[70vh] overflow-y-auto">
              <div className="p-3 rounded-xl bg-sky-500/10 border border-sky-500/25 text-xs text-sky-200 flex items-start gap-2">
                <ShieldCheck className="w-4 h-4 text-sky-400 shrink-0 mt-0.5" />
                <div>
                  所有深度修复动作均经服务端白名单校验与互斥锁保护，不执行任意 SQL/Shell，且绝不触碰任何已确认设备会话。请先核对下方 Dry-Run 影响评估结果。
                </div>
              </div>

              {repairModal.loadingDryRun && (
                <div className="py-8 text-center text-xs text-slate-400 flex flex-col items-center gap-2">
                  <RefreshCw className="w-5 h-5 text-sky-400 animate-spin" />
                  正在执行 Dry-Run 影响预演（只读不改写数据）…
                </div>
              )}

              {repairModal.error && (
                <div className="p-3 rounded-xl bg-rose-500/15 border border-rose-500/35 text-xs text-rose-200 flex items-center gap-2">
                  <AlertTriangle className="w-4 h-4 text-rose-400 shrink-0" />
                  <span>{repairModal.error}</span>
                </div>
              )}

              {!repairModal.loadingDryRun && repairModal.dryRunRes && !repairModal.liveRes && (
                <div className="space-y-3">
                  <div className="text-xs font-semibold text-slate-200">Dry-Run 影响评估结果：</div>
                  {Array.isArray(repairModal.dryRunRes.jobs) && repairModal.dryRunRes.jobs.length > 0 ? (
                    <div className="space-y-2.5">
                      {repairModal.dryRunRes.jobs.map((j, idx) => (
                        <div key={j.id || idx} className="p-3 rounded-xl bg-slate-950 border border-slate-800 space-y-1.5">
                          <div className="flex items-center justify-between gap-2 text-xs">
                            <span className="font-semibold text-white">
                              {REPAIR_ACTION_LABELS[j.action_key]?.title || j.action_key}
                            </span>
                            <code className="text-[11px] text-sky-300">{j.action_key}</code>
                          </div>
                          {REPAIR_ACTION_LABELS[j.action_key]?.desc && (
                            <p className="text-[11px] text-slate-400">{REPAIR_ACTION_LABELS[j.action_key].desc}</p>
                          )}
                          <pre className="text-[11px] text-emerald-200 bg-slate-900/90 border border-slate-800 rounded-lg p-2.5 overflow-x-auto whitespace-pre-wrap">
                            {safePrettyJson(j.preview_json || j.result_json) || '预计影响 0 条记录（无需变更）'}
                          </pre>
                        </div>
                      ))}
                    </div>
                  ) : (
                    <pre className="text-[11px] text-emerald-200 bg-slate-950 border border-slate-800 rounded-xl p-3 overflow-x-auto whitespace-pre-wrap">
                      {safePrettyJson(repairModal.dryRunRes.preview || repairModal.dryRunRes.previews || repairModal.dryRunRes)}
                    </pre>
                  )}
                </div>
              )}

              {repairModal.liveRes && (
                <div className="space-y-3">
                  <div className="p-3 rounded-xl bg-emerald-500/15 border border-emerald-500/35 text-xs text-emerald-200 flex items-center gap-2">
                    <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
                    <span>深度修复已完成，已自动复验探针并刷新缺陷清单！</span>
                  </div>
                  <pre className="text-[11px] text-slate-200 bg-slate-950 border border-slate-800 rounded-xl p-3 overflow-x-auto whitespace-pre-wrap max-h-60">
                    {safePrettyJson(repairModal.liveRes.jobs || repairModal.liveRes.results || repairModal.liveRes)}
                  </pre>
                </div>
              )}
            </div>

            <div className="px-5 py-3.5 border-t border-slate-800 flex items-center justify-end gap-2.5">
              <button
                type="button"
                disabled={repairModal.executing}
                onClick={closeDryRunModal}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
              >
                {repairModal.liveRes ? '完成关闭' : '取消'}
              </button>
              {!repairModal.liveRes && (
                <button
                  type="button"
                  disabled={repairModal.loadingDryRun || repairModal.executing || Boolean(repairModal.error)}
                  data-testid="inspector-confirm-live-repair"
                  onClick={() => void handleConfirmLiveRepair()}
                  className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                >
                  {repairModal.executing ? (
                    <>
                      <RefreshCw className="w-3.5 h-3.5 animate-spin" />
                      正在执行深度修复并复验…
                    </>
                  ) : (
                    <>
                      <Wrench className="w-3.5 h-3.5" />
                      确认执行深度修复
                    </>
                  )}
                </button>
              )}
            </div>
          </div>
        </div>
      )}

      {/* Diagnostic Ticket Modal */}
      {ticketModal.open && (
        <div
          className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4"
          onClick={(e) => {
            if (e.target === e.currentTarget) closeTicketModal();
          }}
        >
          <div className="w-full max-w-2xl bg-[#111318] border border-slate-700/80 rounded-2xl shadow-2xl overflow-hidden">
            <div className="px-5 py-4 border-b border-slate-800 flex items-center justify-between gap-3">
              <div className="flex items-center gap-2 text-sm font-bold text-white">
                <FileText className="w-4 h-4 text-amber-400" />
                <span>{ticketModal.ticket?.title || '结构化诊断工单'}</span>
              </div>
              <button
                type="button"
                onClick={closeTicketModal}
                className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="p-5 space-y-3 max-h-[70vh] overflow-y-auto">
              {ticketModal.loading && (
                <div className="py-8 text-center text-xs text-slate-400">正在生成结构化研发诊断工单…</div>
              )}
              {ticketModal.error && (
                <div className="p-3 rounded-xl bg-rose-500/15 border border-rose-500/35 text-xs text-rose-200">
                  {ticketModal.error}
                </div>
              )}
              {!ticketModal.loading && ticketModal.ticket && (
                <pre className="text-xs text-slate-200 bg-slate-950 border border-slate-800 rounded-xl p-4 overflow-x-auto whitespace-pre-wrap leading-relaxed font-mono">
                  {ticketModal.ticket.markdown}
                </pre>
              )}
            </div>

            <div className="px-5 py-3.5 border-t border-slate-800 flex items-center justify-end gap-2.5">
              <button
                type="button"
                onClick={closeTicketModal}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium cursor-pointer"
              >
                关闭
              </button>
              {ticketModal.ticket && (
                <>
                  <button
                    type="button"
                    onClick={() => void handleCopyTicket()}
                    className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 border border-slate-700 text-slate-100 text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer"
                  >
                    {ticketModal.copied ? <Check className="w-3.5 h-3.5 text-emerald-400" /> : <Copy className="w-3.5 h-3.5" />}
                    {ticketModal.copied ? '已复制 Markdown' : '复制工单内容'}
                  </button>
                  <button
                    type="button"
                    onClick={handleDownloadTicket}
                    className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer"
                  >
                    <Download className="w-3.5 h-3.5" />
                    下载 .md 工单
                  </button>
                </>
              )}
            </div>
          </div>
        </div>
      )}
        </>
      )}
    </div>
  );
}
