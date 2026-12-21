import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { isImeEvent } from '../ime';
import {
  Search,
  X,
  Download,
  FileSpreadsheet,
  VolumeX,
  Volume2,
  Snowflake,
  Flame,
  Eraser,
  Unlock,
  Lock,
  LogOut,
  Pencil,
  KeyRound,
  Shield,
  Trash2,
  ChevronLeft,
  ChevronRight,
  RefreshCw,
  SearchX,
  CheckCircle2,
  StickyNote,
  UserCog,
  Copy,
  Check,
  Eye,
  EyeOff,
} from 'lucide-react';
import { copyTextToClipboard, isValidFdbUsername } from '../api';
import type {
  AdminApiClient,
  AdminUserCRMRow,
  BatchAction,
  BatchParams,
  BatchResult,
  CRMFilter,
  CRMStatusFilter,
  StaffRemark,
} from '../api';
import ConfirmActionModal from '../components/ConfirmActionModal';

interface Props {
  client: AdminApiClient;
  currentUserRole?: string;
  currentUserUid?: string;
  reloadKey: number;
}

const STATUS_TABS: { key: CRMStatusFilter; label: string }[] = [
  { key: '', label: '全部' },
  { key: 'active', label: '正常' },
  { key: 'muted', label: '已禁言' },
  { key: 'frozen', label: '已冻结' },
  { key: 'disabled', label: '已停用' },
];

const ROLE_FILTERS: { key: string; label: string }[] = [
  { key: '', label: '全部角色' },
  { key: 'admin,super_admin', label: '管理员' },
  { key: 'member', label: '普通成员' },
];

const PAGE_SIZES = [50, 100, 200];

const MUTE_OPTIONS: { key: string; label: string; minutes: number; permanent?: boolean }[] = [
  { key: '60', label: '1 小时', minutes: 60 },
  { key: '1440', label: '24 小时', minutes: 1440 },
  { key: '10080', label: '7 天', minutes: 10080 },
  { key: '43200', label: '30 天', minutes: 43200 },
  { key: 'permanent', label: '永久', minutes: 0, permanent: true },
];

const PERMANENT_MUTE_ISO = '9999-12-31T00:00:00Z';

type ModalKind =
  | 'export_csv'
  | 'export_xlsx'
  | 'mute'
  | 'unmute'
  | 'freeze'
  | 'unfreeze'
  | 'clear_history'
  | 'unlock_username'
  | 'kick';

export function roleLabel(role?: string): string {
  if (role === 'super_admin') return '超级管理员';
  if (role === 'admin') return '管理员';
  return '普通成员';
}

function isAdminRole(role?: string) {
  return role === 'admin' || role === 'super_admin';
}

function pad(n: number) {
  return String(n).padStart(2, '0');
}

export function formatTime(iso?: string | null): string {
  if (!iso) return '—';
  const t = Date.parse(iso);
  if (Number.isNaN(t) || t <= 0) return '—';
  const d = new Date(t);
  if (d.getFullYear() < 2000) return '—';
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function isMuted(row: AdminUserCRMRow): boolean {
  if (!row.muted_until) return false;
  const t = Date.parse(row.muted_until);
  return !Number.isNaN(t) && t > Date.now();
}

function isPermanentMute(iso?: string | null) {
  if (!iso) return false;
  const t = Date.parse(iso);
  return !Number.isNaN(t) && new Date(t).getUTCFullYear() >= 9999;
}

export function muteRemainingText(iso?: string | null): string {
  if (!iso) return '';
  if (isPermanentMute(iso)) return '永久禁言';
  const diff = Date.parse(iso) - Date.now();
  if (Number.isNaN(diff) || diff <= 0) return '';
  const totalMin = Math.ceil(diff / 60000);
  const days = Math.floor(totalMin / 1440);
  const hours = Math.floor((totalMin % 1440) / 60);
  const mins = totalMin % 60;
  if (days > 0) return `剩余 ${days} 天 ${hours} 小时`;
  if (hours > 0) return `剩余 ${hours} 小时 ${mins} 分钟`;
  return `剩余 ${mins} 分钟`;
}

function formatPhone(phone?: string): string {
  if (!phone) return '';
  const digits = phone.replace(/[^\d]/g, '');
  const cn = digits.startsWith('86') && digits.length === 13 ? digits.slice(2) : digits;
  if (/^1[3-9]\d{9}$/.test(cn)) {
    return `+86 ${cn.slice(0, 3)} ${cn.slice(3, 7)} ${cn.slice(7)}`;
  }
  return phone;
}

function escapeRegExp(s: string) {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function Highlight({ text, words }: { text?: string; words: string[] }) {
  if (!text) return null;
  if (!words.length) return <>{text}</>;
  const re = new RegExp(`(${words.map(escapeRegExp).join('|')})`, 'gi');
  const lower = new Set(words.map((w) => w.toLowerCase()));
  const parts = text.split(re);
  return (
    <>
      {parts.map((part, i) =>
        lower.has(part.toLowerCase()) ? (
          <mark key={i} className="bg-amber-400/30 text-amber-100 rounded px-0.5">
            {part}
          </mark>
        ) : (
          <React.Fragment key={i}>{part}</React.Fragment>
        ),
      )}
    </>
  );
}

function Toggle({
  checked,
  onChange,
  label,
  testId,
}: {
  checked: boolean;
  onChange: (v: boolean) => void;
  label: string;
  testId?: string;
}) {
  return (
    <button
      type="button"
      data-testid={testId}
      role="switch"
      aria-checked={checked}
      onClick={() => onChange(!checked)}
      className="inline-flex items-center gap-2 text-xs text-slate-300 cursor-pointer select-none"
    >
      <span
        className={`relative w-9 h-5 rounded-full transition ${checked ? 'bg-sky-500' : 'bg-slate-700'}`}
      >
        <span
          className={`absolute top-0.5 left-0.5 w-4 h-4 rounded-full bg-white shadow transition-transform ${
            checked ? 'translate-x-4' : ''
          }`}
        />
      </span>
      {label}
    </button>
  );
}

function ModalShell({
  title,
  icon,
  onClose,
  children,
  footer,
  width = 'max-w-lg',
  testId,
}: {
  title: string;
  icon?: React.ReactNode;
  onClose: () => void;
  children: React.ReactNode;
  footer?: React.ReactNode;
  width?: string;
  testId?: string;
}) {
  return (
    <div
      className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4"
      data-testid={testId}
    >
      <div className={`w-full ${width} bg-slate-900 border border-slate-800 rounded-2xl shadow-2xl`}>
        <div className="flex items-center justify-between px-6 pt-5 pb-3">
          <div className="flex items-center gap-2">
            {icon}
            <h3 className="text-lg font-bold text-white">{title}</h3>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="关闭"
            className="w-8 h-8 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
          >
            ✕
          </button>
        </div>
        <div className="px-6 pb-4 space-y-4 text-sm text-slate-300">{children}</div>
        {footer && <div className="px-6 py-4 border-t border-slate-800 flex justify-end gap-2">{footer}</div>}
      </div>
    </div>
  );
}

function RemarkCards({
  row,
  words,
  onSaveAdminRemark,
}: {
  row: AdminUserCRMRow;
  words: string[];
  onSaveAdminRemark?: (row: AdminUserCRMRow, nextRemark: string) => Promise<boolean>;
}) {
  const [expanded, setExpanded] = useState(false);
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(row.admin_remark || '');
  const [saving, setSaving] = useState(false);
  const remarks: StaffRemark[] = (row.staff_remarks || []).filter((r) => (r.remark || '').trim() || (r.note || '').trim());
  const hasAdminRemark = Boolean((row.admin_remark || '').trim());

  const startEdit = () => {
    setDraft(row.admin_remark || '');
    setEditing(true);
  };

  const commitEdit = async () => {
    if (!onSaveAdminRemark) {
      setEditing(false);
      return;
    }
    setSaving(true);
    const ok = await onSaveAdminRemark(row, draft.trim());
    setSaving(false);
    if (ok) setEditing(false);
  };

  const shown = expanded ? remarks : remarks.slice(0, 2);

  return (
    <div className="space-y-1.5 min-w-[200px] max-w-[260px]">
      {editing ? (
        <div
          className="rounded-lg bg-indigo-500/10 border border-indigo-500/40 p-2 space-y-1.5"
          data-testid={`inline-remark-editor-${row.username}`}
        >
          <div className="text-[10px] text-indigo-300 font-semibold">编辑后台备注</div>
          <textarea
            data-testid={`inline-remark-input-${row.username}`}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            rows={2}
            maxLength={500}
            placeholder="输入后台备注，支持按关键词检索"
            className="w-full px-2 py-1.5 bg-slate-950 border border-slate-700 rounded-lg text-xs text-white focus:outline-none focus:border-indigo-400"
          />
          <div className="flex items-center justify-end gap-1.5">
            <button
              type="button"
              onClick={() => setEditing(false)}
              className="px-2 py-1 rounded-md bg-slate-800 hover:bg-slate-700 text-[11px] text-slate-300 cursor-pointer"
            >
              取消
            </button>
            <button
              type="button"
              data-testid="inline-remark-save"
              disabled={saving}
              onClick={() => void commitEdit()}
              className="px-2.5 py-1 rounded-md bg-indigo-600 hover:bg-indigo-500 text-[11px] text-white font-semibold cursor-pointer disabled:opacity-40"
            >
              {saving ? '保存中…' : '保存'}
            </button>
          </div>
        </div>
      ) : hasAdminRemark ? (
        <div className="rounded-lg bg-indigo-500/10 border border-indigo-500/25 px-2.5 py-1.5">
          <div className="flex items-center justify-between gap-2 mb-0.5">
            <span className="text-[10px] text-indigo-300 font-semibold">后台备注</span>
            {onSaveAdminRemark && (
              <button
                type="button"
                data-testid={`inline-remark-edit-${row.username}`}
                onClick={startEdit}
                className="text-[10px] text-indigo-300/80 hover:text-indigo-200 inline-flex items-center gap-0.5 cursor-pointer"
              >
                <Pencil className="w-2.5 h-2.5" />
                编辑
              </button>
            )}
          </div>
          <div className="text-xs text-slate-100 break-all leading-relaxed">
            <Highlight text={row.admin_remark} words={words} />
          </div>
        </div>
      ) : onSaveAdminRemark ? (
        <div className="flex items-center gap-2">
          {!remarks.length && <span className="text-xs text-slate-600">暂无备注</span>}
          <button
            type="button"
            data-testid={`inline-remark-add-${row.username}`}
            onClick={startEdit}
            className="text-[11px] text-indigo-400 hover:text-indigo-300 inline-flex items-center gap-0.5 cursor-pointer"
          >
            <Pencil className="w-2.5 h-2.5" />
            添加后台备注
          </button>
        </div>
      ) : !remarks.length ? (
        <span className="text-xs text-slate-600">暂无备注</span>
      ) : null}

      {shown.map((r, idx) => (
        <div
          key={`${r.author_uid}-${idx}`}
          className="rounded-lg bg-slate-800/70 border border-slate-700/70 px-2.5 py-1.5"
        >
          <div className="text-[10px] text-slate-400 mb-0.5 flex items-center gap-1">
            <StickyNote className="w-3 h-3 text-amber-300/80" />
            <span className="text-sky-300">{roleLabel(r.author_role)}</span>
            <span>·</span>
            <span className="truncate">{r.author_nickname || r.author_username || r.author_uid}</span>
          </div>
          {r.remark && (
            <div className="text-xs font-semibold text-white break-all">
              <Highlight text={r.remark} words={words} />
            </div>
          )}
          {r.note && (
            <div className="text-[11px] text-slate-300 break-all leading-relaxed mt-0.5">
              <Highlight text={r.note} words={words} />
            </div>
          )}
        </div>
      ))}
      {remarks.length > 2 && (
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="text-[11px] text-sky-400 hover:text-sky-300 cursor-pointer"
        >
          {expanded ? '收起' : `展开全部 ${remarks.length} 条备注`}
        </button>
      )}
    </div>
  );
}

function StatusBadges({ row }: { row: AdminUserCRMRow }) {
  const badges: React.ReactNode[] = [];
  if (row.status === 'frozen') {
    badges.push(
      <span key="frozen" className="px-2 py-0.5 rounded-md text-xs font-medium bg-cyan-500/15 text-cyan-300 border border-cyan-500/25">
        已冻结
      </span>,
    );
  } else if (row.status === 'disabled') {
    badges.push(
      <span key="disabled" className="px-2 py-0.5 rounded-md text-xs font-medium bg-rose-500/15 text-rose-300 border border-rose-500/25">
        已停用
      </span>,
    );
  }
  if (isMuted(row)) {
    badges.push(
      <span
        key="muted"
        title={row.muted_reason ? `禁言原因：${row.muted_reason}` : undefined}
        className="px-2 py-0.5 rounded-md text-xs font-medium bg-amber-500/15 text-amber-300 border border-amber-500/25"
      >
        已禁言
      </span>,
    );
  }
  if (!badges.length) {
    badges.push(
      <span key="ok" className="px-2 py-0.5 rounded-md text-xs font-medium bg-emerald-500/15 text-emerald-300">
        正常
      </span>,
    );
  }
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap gap-1">{badges}</div>
      {isMuted(row) && <div className="text-[11px] text-amber-300/80 whitespace-nowrap">{muteRemainingText(row.muted_until)}</div>}
    </div>
  );
}

function skipReasonText(reason: string): string {
  const r = (reason || '').toLowerCase();
  if (r.includes('super')) return '超级管理员不可操作';
  if (r.includes('self')) return '不能对自己操作';
  if (r.includes('not found') || r.includes('not_found')) return '账号不存在';
  if (r.includes('already')) return '状态无需变更';
  return reason || '已跳过';
}

const ACTION_LABEL: Record<BatchAction, string> = {
  mute: '禁言',
  unmute: '解除禁言',
  freeze: '冻结账号',
  unfreeze: '解冻账号',
  clear_history: '清空聊天记录',
  lock_username: '锁定用户名',
  unlock_username: '解锁改名',
  kick: '强制下线',
};

export default function UserCRMWorkbench({ client, currentUserRole, currentUserUid, reloadKey }: Props) {
  const isSuperAdmin = currentUserRole === 'super_admin';
  const [queryInput, setQueryInput] = useState('');
  const [filter, setFilter] = useState<CRMFilter>({
    q: '',
    role: '',
    status: '',
    remark_only: false,
    include_member_remarks: false,
  });
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [rows, setRows] = useState<AdminUserCRMRow[]>([]);
  const [total, setTotal] = useState(0);
  const [counts, setCounts] = useState<Record<string, number>>({});
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [selected, setSelected] = useState<Map<string, AdminUserCRMRow>>(new Map());
  const [scope, setScope] = useState<'selected' | 'filter'>('filter');
  const [toast, setToast] = useState<{ text: string; tone: 'ok' | 'err' } | null>(null);
  const toastTimer = useRef<number | undefined>(undefined);

  // modal state
  const [modal, setModal] = useState<ModalKind | null>(null);
  const [busy, setBusy] = useState(false);
  const [muteKey, setMuteKey] = useState('1440');
  const [reason, setReason] = useState('');
  const [clearScope, setClearScope] = useState<'private' | 'group' | 'all'>('all');
  const [keepAudit, setKeepAudit] = useState(true);
  const [batchResult, setBatchResult] = useState<BatchResult | null>(null);

  // rename / delete / confirm modals
  const [renameRow, setRenameRow] = useState<AdminUserCRMRow | null>(null);
  const [renameValue, setRenameValue] = useState('');
  const [renameLock, setRenameLock] = useState(true);
  const [unlockRow, setUnlockRow] = useState<AdminUserCRMRow | null>(null);
  const [resetPwdRow, setResetPwdRow] = useState<AdminUserCRMRow | null>(null);
  const [resetPwdValue, setResetPwdValue] = useState('');
  const [resetPwdVisible, setResetPwdVisible] = useState(false);
  const [resetPwdError, setResetPwdError] = useState('');
  const [roleConfirmRow, setRoleConfirmRow] = useState<AdminUserCRMRow | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<AdminUserCRMRow | null>(null);
  const [deletingUser, setDeletingUser] = useState(false);

  // edit drawer
  const [editRow, setEditRow] = useState<AdminUserCRMRow | null>(null);

  const keywords = useMemo(() => filter.q.split(/\s+/).map((s) => s.trim()).filter(Boolean), [filter.q]);

  const showToast = useCallback((text: string, tone: 'ok' | 'err' = 'ok') => {
    setToast({ text, tone });
    window.clearTimeout(toastTimer.current);
    toastTimer.current = window.setTimeout(() => setToast(null), 4200);
  }, []);

  useEffect(() => () => window.clearTimeout(toastTimer.current), []);

  const reqSeqRef = useRef(0);
  const countsReqSeqRef = useRef(0);

  const load = useCallback(async () => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setLoadError('');
    let willFallbackPage = false;
    try {
      const res = await client.searchUsersCRM(filter, page, pageSize);
      if (seq !== reqSeqRef.current) return;
      const users = Array.isArray(res.users) ? res.users : [];
      const nextTotal = Number(res.total) || 0;
      if (users.length === 0 && page > 1) {
        const lastValidPage =
          nextTotal > 0 ? Math.max(1, Math.ceil(nextTotal / Math.max(1, pageSize))) : 1;
        if (lastValidPage < page) {
          willFallbackPage = true;
          setRows([]);
          setTotal(nextTotal);
          setPage(lastValidPage);
          return;
        }
      }
      setRows(users);
      setTotal(nextTotal);
    } catch (e) {
      if (seq !== reqSeqRef.current) return;
      setRows([]);
      setTotal(0);
      setLoadError(e instanceof Error ? e.message : String(e));
    } finally {
      if (seq !== reqSeqRef.current) return;
      if (!willFallbackPage) {
        setLoading(false);
      }
    }
  }, [client, filter, page, pageSize]);

  const loadCounts = useCallback(async () => {
    const seq = ++countsReqSeqRef.current;
    const results = await Promise.all(
      STATUS_TABS.map((tab) =>
        client
          .searchUsersCRM({ ...filter, status: tab.key }, 1, 1)
          .then((r) => [tab.key, r.total] as const)
          .catch(() => [tab.key, -1] as const),
      ),
    );
    if (seq !== countsReqSeqRef.current) return;
    const next: Record<string, number> = {};
    results.forEach(([k, v]) => {
      next[k] = v;
    });
    setCounts(next);
  }, [client, filter.q, filter.remark_only, filter.include_member_remarks, filter.role]);

  useEffect(() => {
    void load();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [load, reloadKey]);

  useEffect(() => {
    void loadCounts();
    return () => {
      countsReqSeqRef.current += 1;
    };
  }, [loadCounts, reloadKey]);

  useEffect(() => {
    setScope(selected.size > 0 ? 'selected' : 'filter');
  }, [selected.size]);

  const refreshAll = useCallback(async () => {
    await Promise.all([load(), loadCounts()]);
  }, [load, loadCounts]);

  const applySearch = () => {
    setPage(1);
    setSelected(new Map());
    setFilter((f) => ({ ...f, q: queryInput.trim() }));
  };

  const clearSearch = () => {
    setQueryInput('');
    setPage(1);
    setSelected(new Map());
    setFilter({ q: '', role: '', status: '', remark_only: false, include_member_remarks: false });
  };

  const updateFilter = (patch: Partial<CRMFilter>) => {
    setPage(1);
    setSelected(new Map());
    setFilter((f) => ({ ...f, ...patch }));
  };

  const totalPages = Math.max(1, Math.ceil(total / pageSize));
  const allOnPageSelected = rows.length > 0 && rows.every((r) => selected.has(r.uid));

  const toggleRow = (row: AdminUserCRMRow) => {
    setSelected((prev) => {
      const next = new Map(prev);
      if (next.has(row.uid)) next.delete(row.uid);
      else next.set(row.uid, row);
      return next;
    });
  };

  const togglePage = () => {
    setSelected((prev) => {
      const next = new Map(prev);
      if (allOnPageSelected) rows.forEach((r) => next.delete(r.uid));
      else rows.forEach((r) => next.set(r.uid, r));
      return next;
    });
  };

  const targetCount = scope === 'selected' ? selected.size : total;

  const openModal = (kind: ModalKind) => {
    if (targetCount <= 0) {
      showToast('当前没有可操作的用户，请先勾选或搜索', 'err');
      return;
    }
    setReason('');
    setMuteKey('1440');
    setClearScope('all');
    setKeepAudit(true);
    setModal(kind);
  };

  const runBatch = async (action: BatchAction, params?: BatchParams) => {
    setBusy(true);
    try {
      const payload =
        scope === 'selected'
          ? { select_mode: 'uids' as const, uids: Array.from(selected.keys()), action, params }
          : { select_mode: 'filter' as const, filter, action, params };
      const res = await client.batchUsers(payload);
      const normalized: BatchResult = {
        ok: res.ok !== false,
        action: res.action || action,
        matched: Number(res.matched ?? targetCount),
        affected: Number(res.affected ?? 0),
        skipped: Array.isArray(res.skipped) ? res.skipped : [],
      };
      setModal(null);
      setBatchResult(normalized);
      showToast(
        `${ACTION_LABEL[action]}完成：成功 ${normalized.affected} 人${normalized.skipped.length ? `，跳过 ${normalized.skipped.length} 人` : ''}`,
      );
      setSelected(new Map());
      await refreshAll();
    } catch (e) {
      showToast(`操作失败：${e instanceof Error ? e.message : String(e)}`, 'err');
    } finally {
      setBusy(false);
    }
  };

  const runExport = async (format: 'csv' | 'xlsx') => {
    setBusy(true);
    try {
      const uids = scope === 'selected' ? Array.from(selected.keys()) : undefined;
      const res = await client.exportUsers(format, filter, uids);
      setModal(null);
      showToast(`已导出 ${targetCount} 位用户：${res.fileName}`);
    } catch (e) {
      showToast(e instanceof Error ? e.message : '导出失败', 'err');
    } finally {
      setBusy(false);
    }
  };

  const confirmModal = () => {
    if (!modal) return;
    switch (modal) {
      case 'export_csv':
        void runExport('csv');
        break;
      case 'export_xlsx':
        void runExport('xlsx');
        break;
      case 'mute': {
        const opt = MUTE_OPTIONS.find((o) => o.key === muteKey) || MUTE_OPTIONS[1];
        void runBatch('mute', {
          duration_minutes: opt.permanent ? 0 : opt.minutes,
          permanent: Boolean(opt.permanent),
          reason: reason.trim(),
        });
        break;
      }
      case 'unmute':
        void runBatch('unmute');
        break;
      case 'freeze':
        void runBatch('freeze', { reason: reason.trim() });
        break;
      case 'unfreeze':
        void runBatch('unfreeze');
        break;
      case 'clear_history':
        void runBatch('clear_history', { scope: clearScope, keep_audit: keepAudit });
        break;
      case 'unlock_username':
        void runBatch('unlock_username');
        break;
      case 'kick':
        void runBatch('kick');
        break;
      default:
        break;
    }
  };

  // ----- single-row actions -----
  const [copiedCodeUid, setCopiedCodeUid] = useState('');

  const copyInviteCode = async (uid: string, code: string) => {
    const ok = await copyTextToClipboard(code);
    if (ok) {
      setCopiedCodeUid(uid);
      showToast(`已复制 6 位邀请码：${code}`);
      window.setTimeout(() => setCopiedCodeUid(''), 1800);
    } else {
      showToast(`邀请码：${code}`);
    }
  };

  const patchUser = async (row: AdminUserCRMRow, payload: Record<string, unknown>, okText: string) => {
    try {
      await client.updateUser(row.uid, payload);
      showToast(okText);
      await refreshAll();
      return true;
    } catch (e) {
      showToast(e instanceof Error ? e.message : '保存失败', 'err');
      return false;
    }
  };

  const saveInlineAdminRemark = async (row: AdminUserCRMRow, nextRemark: string) => {
    return patchUser(row, { admin_remark: nextRemark }, `已更新 @${row.username} 的后台备注`);
  };

  const submitRename = async () => {
    if (!renameRow) return;
    const v = renameValue.trim().replace(/^@/, '');
    if (!/^[A-Za-z][A-Za-z0-9_]{4,31}$/.test(v)) {
      showToast('用户名需为 5~32 位，以字母开头，仅含字母、数字或下划线', 'err');
      return;
    }
    setBusy(true);
    const ok = await patchUser(
      renameRow,
      { username: v, username_locked: isAdminRole(renameRow.role) ? false : renameLock },
      `已将用户名改为 @${v}`,
    );
    setBusy(false);
    if (ok) setRenameRow(null);
  };

  const submitUnlock = async () => {
    if (!unlockRow) return;
    setBusy(true);
    const ok = await patchUser(unlockRow, { username_locked: false }, `已为 @${unlockRow.username} 解锁，可再自主修改 1 次用户名`);
    setBusy(false);
    if (ok) setUnlockRow(null);
  };

  const resetPassword = (u: AdminUserCRMRow) => {
    setResetPwdRow(u);
    setResetPwdValue('');
    setResetPwdVisible(false);
    setResetPwdError('');
  };

  const submitResetPassword = async () => {
    if (!resetPwdRow) return;
    const np = resetPwdValue.trim();
    if (np.length < 6) {
      setResetPwdError('新密码长度至少需要 6 位字符');
      return;
    }
    setResetPwdError('');
    setBusy(true);
    const ok = await patchUser(resetPwdRow, { new_password: np }, `已重置 @${resetPwdRow.username} 的登录密码`);
    setBusy(false);
    if (ok) {
      setResetPwdRow(null);
      setResetPwdValue('');
    }
  };

  const toggleAdmin = (u: AdminUserCRMRow) => {
    if (u.role === 'super_admin') return;
    setRoleConfirmRow(u);
  };

  const submitToggleAdmin = async () => {
    if (!roleConfirmRow || roleConfirmRow.role === 'super_admin') return;
    const nextRole = roleConfirmRow.role === 'admin' ? 'member' : 'admin';
    setBusy(true);
    const ok = await patchUser(
      roleConfirmRow,
      { role: nextRole },
      nextRole === 'admin'
        ? `已将 @${roleConfirmRow.username} 升级为管理员`
        : `已将 @${roleConfirmRow.username} 降级为普通成员`,
    );
    setBusy(false);
    if (ok) {
      setRoleConfirmRow(null);
    }
  };

  const deleteUser = (u: AdminUserCRMRow) => {
    if (u.role === 'super_admin') return;
    setDeleteTarget(u);
  };

  const confirmDeleteUser = async () => {
    if (!deleteTarget || deleteTarget.role === 'super_admin' || deletingUser) return;
    const u = deleteTarget;
    setDeletingUser(true);
    try {
      await client.deleteUser(u.uid);
      setDeleteTarget(null);
      showToast(`已永久删除账号 @${u.username}`);
      await refreshAll();
    } catch (err) {
      setDeleteTarget(null);
      showToast(err instanceof Error ? err.message : '删除账号失败', 'err');
    } finally {
      setDeletingUser(false);
    }
  };

  const scopeText = scope === 'selected' ? `已勾选的 ${selected.size} 位用户` : `当前搜索命中的全部 ${total} 位用户`;

  const activeFilterSummary = useMemo(() => {
    const parts: string[] = [];
    if (filter.status) {
      const tabLabel = STATUS_TABS.find((t) => t.key === filter.status)?.label || filter.status;
      parts.push(`状态=${tabLabel}`);
    }
    if (filter.role) {
      const roleFilterLabel = ROLE_FILTERS.find((r) => r.key === filter.role)?.label || filter.role;
      parts.push(`角色=${roleFilterLabel}`);
    }
    if (keywords.length > 0) {
      parts.push(`关键词=${keywords.join('、')}`);
    }
    if (filter.remark_only) parts.push('仅看有备注');
    return parts.join(' · ');
  }, [filter.status, filter.role, filter.remark_only, keywords]);

  const batchImpactSummary = useMemo(() => {
    if (scope === 'selected') {
      const sample = Array.from(selected.values())
        .slice(0, 4)
        .map((u) => `@${u.username}`)
        .join('、');
      const more = selected.size > 4 ? ` 等 ${selected.size} 人` : '';
      return `影响范围：即将影响已勾选的 ${selected.size} 名成员${sample ? `（${sample}${more}）` : ''}；超级管理员与本人账号将自动跳过`;
    }
    const sample = rows
      .slice(0, 3)
      .map((u) => `@${u.username}`)
      .join('、');
    const filterDesc = activeFilterSummary ? `筛选条件：${activeFilterSummary}` : '当前未设筛选，覆盖全站符合条件账号';
    return `影响范围：即将影响 ${total} 名符合筛选条件的成员（${filterDesc}${sample ? `；示例：${sample}${total > 3 ? ' 等' : ''}` : ''}）；超级管理员与本人账号将自动跳过`;
  }, [scope, selected, rows, total, activeFilterSummary]);

  const renderModal = () => {
    if (!modal) return null;
    const targetLine = (
      <div className="rounded-xl bg-slate-950/70 border border-slate-800 px-3.5 py-2.5 text-sm">
        作用对象：<span className="text-white font-semibold">{scopeText}</span>
        {keywords.length > 0 && scope === 'filter' && (
          <div className="text-xs text-slate-500 mt-1">搜索关键词：{keywords.join('、')}</div>
        )}
      </div>
    );

    switch (modal) {
      case 'export_csv':
      case 'export_xlsx': {
        const isCsv = modal === 'export_csv';
        return (
          <ModalShell
            testId="crm-modal-export"
            title={isCsv ? '导出 CSV 表格' : '导出 Excel 表格'}
            icon={isCsv ? <Download className="w-5 h-5 text-sky-400" /> : <FileSpreadsheet className="w-5 h-5 text-emerald-400" />}
            onClose={() => setModal(null)}
            footer={
              <>
                <button
                  type="button"
                  onClick={() => setModal(null)}
                  className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="button"
                  data-testid="crm-modal-confirm"
                  disabled={busy}
                  onClick={confirmModal}
                  className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-40"
                >
                  {busy ? '正在处理…' : `导出 ${targetCount} 位用户`}
                </button>
              </>
            }
          >
            {targetLine}
            <div className="text-xs text-slate-400 leading-relaxed">
              表格包含：UID、用户名（是否锁定）、手机号、昵称、角色、账号状态、禁言截止时间与原因、后台备注、客服/管理员备注汇总、邀请码、注册时间、最后上线。
              {isCsv ? '可直接用 Excel / WPS 打开，中文不乱码。' : ''}
            </div>
          </ModalShell>
        );
      }
      case 'mute':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-mute"
            confirmTestId="crm-modal-confirm"
            title="确认批量禁言"
            description="禁言期间用户仍可登录和查看消息，但不能在任何私聊或群聊中发言。"
            impactSummary={batchImpactSummary}
            confirmText={`确认禁言 ${targetCount} 人`}
            danger={true}
            loading={busy}
            details={
              <div className="space-y-3">
                <div>
                  <div className="text-xs text-slate-400 mb-2">禁言时长</div>
                  <div className="grid grid-cols-5 gap-2">
                    {MUTE_OPTIONS.map((o) => (
                      <button
                        key={o.key}
                        type="button"
                        data-testid={`mute-opt-${o.key}`}
                        onClick={() => setMuteKey(o.key)}
                        className={`py-2 rounded-xl text-xs sm:text-sm border cursor-pointer ${
                          muteKey === o.key
                            ? 'bg-amber-500/20 border-amber-500/50 text-amber-200 font-semibold'
                            : 'bg-slate-950/60 border-slate-800 text-slate-300 hover:border-slate-600'
                        }`}
                      >
                        {o.label}
                      </button>
                    ))}
                  </div>
                </div>
                <div>
                  <div className="text-xs text-slate-400 mb-1.5">禁言原因（用户发消息时会看到）</div>
                  <textarea
                    value={reason}
                    onChange={(e) => setReason(e.target.value)}
                    rows={2}
                    maxLength={200}
                    placeholder="例如：多次发布广告"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-amber-500"
                  />
                </div>
              </div>
            }
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'unmute':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-unmute"
            confirmTestId="crm-modal-confirm"
            title="确认批量解除禁言"
            description="解除后，目标成员可立即恢复正常发言。"
            impactSummary={batchImpactSummary}
            confirmText={`确认解禁 ${targetCount} 人`}
            danger={false}
            loading={busy}
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'freeze':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-freeze"
            confirmTestId="crm-modal-confirm"
            title="确认批量冻结账号"
            description="冻结后将立即强制下线全部设备，再次登录时提示「账号已冻结，请联系客服解冻」。资料、好友、备注与聊天记录全部保留，解冻后可原样恢复。"
            impactSummary={batchImpactSummary}
            confirmText={`确认冻结 ${targetCount} 人`}
            danger={true}
            loading={busy}
            details={
              <div>
                <div className="text-xs text-slate-400 mb-1.5">冻结原因（仅后台可见）</div>
                <input
                  value={reason}
                  onChange={(e) => setReason(e.target.value)}
                  maxLength={200}
                  placeholder="例如：涉嫌诈骗，待核实"
                  className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-cyan-500"
                />
              </div>
            }
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'unfreeze':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-unfreeze"
            confirmTestId="crm-modal-confirm"
            title="确认批量解冻账号"
            description="解冻后，目标成员可立即重新登录，原有资料与聊天记录不受影响。"
            impactSummary={batchImpactSummary}
            confirmText={`确认解冻 ${targetCount} 人`}
            danger={false}
            loading={busy}
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'clear_history':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-clear"
            confirmTestId="crm-modal-confirm"
            title="确认批量清空聊天记录"
            description="清空后在线的网页、电脑、手机端会立即同步清屏，此操作无法撤销。"
            impactSummary={batchImpactSummary}
            confirmText={`确认清空 ${targetCount} 人的记录`}
            danger={true}
            loading={busy}
            details={
              <div className="space-y-3">
                <div>
                  <div className="text-xs text-slate-400 mb-2">清空范围</div>
                  <div className="grid grid-cols-3 gap-2">
                    {(
                      [
                        { key: 'private', label: '仅私聊记录' },
                        { key: 'group', label: '仅群聊中的发言' },
                        { key: 'all', label: '全部聊天记录' },
                      ] as const
                    ).map((o) => (
                      <button
                        key={o.key}
                        type="button"
                        data-testid={`clear-scope-${o.key}`}
                        onClick={() => setClearScope(o.key)}
                        className={`py-2 rounded-xl text-xs sm:text-sm border cursor-pointer ${
                          clearScope === o.key
                            ? 'bg-rose-500/20 border-rose-500/50 text-rose-200 font-semibold'
                            : 'bg-slate-950/60 border-slate-800 text-slate-300 hover:border-slate-600'
                        }`}
                      >
                        {o.label}
                      </button>
                    ))}
                  </div>
                </div>
                <label className="flex items-start gap-2 text-xs text-slate-200 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={keepAudit}
                    onChange={(e) => setKeepAudit(e.target.checked)}
                    className="accent-sky-500 mt-0.5"
                  />
                  <span>
                    保留后台审计留存
                    <span className="block text-[11px] text-slate-500">用户端看不到，但管理员仍可在「消息与防撤回审计」中查阅</span>
                  </span>
                </label>
              </div>
            }
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'unlock_username':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-unlock"
            confirmTestId="crm-modal-confirm"
            title="确认批量解锁改名"
            description="解锁后，这些用户可以再自主修改 1 次用户名，改完后会自动重新锁定。"
            impactSummary={batchImpactSummary}
            confirmText={`确认解锁 ${targetCount} 人`}
            danger={false}
            loading={busy}
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      case 'kick':
        return (
          <ConfirmActionModal
            open={true}
            testId="crm-modal-kick"
            confirmTestId="crm-modal-confirm"
            title="确认批量强制下线"
            description="目标成员的所有在线设备将立即退出登录，需要重新输入账号密码才能使用。"
            impactSummary={batchImpactSummary}
            confirmText={`确认强制下线 ${targetCount} 人`}
            danger={true}
            loading={busy}
            onConfirm={confirmModal}
            onCancel={() => !busy && setModal(null)}
          />
        );
      default:
        return null;
    }
  };

  const bulkButtons: { kind: ModalKind; label: string; icon: React.ReactNode; tone: string }[] = [
    { kind: 'export_xlsx', label: '导出 Excel (.xlsx)', icon: <FileSpreadsheet className="w-3.5 h-3.5" />, tone: 'text-emerald-300' },
    { kind: 'export_csv', label: '导出 CSV (.csv)', icon: <Download className="w-3.5 h-3.5" />, tone: 'text-sky-300' },
    { kind: 'mute', label: '批量禁言', icon: <VolumeX className="w-3.5 h-3.5" />, tone: 'text-amber-300' },
    { kind: 'unmute', label: '批量解禁', icon: <Volume2 className="w-3.5 h-3.5" />, tone: 'text-emerald-300' },
    { kind: 'freeze', label: '批量冻结', icon: <Snowflake className="w-3.5 h-3.5" />, tone: 'text-cyan-300' },
    { kind: 'unfreeze', label: '批量解冻', icon: <Flame className="w-3.5 h-3.5" />, tone: 'text-orange-300' },
    { kind: 'clear_history', label: '批量清空聊天记录', icon: <Eraser className="w-3.5 h-3.5" />, tone: 'text-rose-300' },
    { kind: 'unlock_username', label: '批量解锁改名', icon: <Unlock className="w-3.5 h-3.5" />, tone: 'text-emerald-300' },
    { kind: 'kick', label: '强制下线', icon: <LogOut className="w-3.5 h-3.5" />, tone: 'text-amber-300' },
  ];

  const hasActiveFilter = Boolean(filter.q || filter.role || filter.status || filter.remark_only || filter.include_member_remarks);

  return (
    <div className="space-y-4" data-testid="crm-workbench">
      {toast && (
        <div
          data-testid="crm-toast"
          className={`fixed top-16 right-6 z-[60] max-w-md px-4 py-2.5 rounded-xl text-white text-sm font-medium shadow-xl ${
            toast.tone === 'ok' ? 'bg-emerald-600' : 'bg-rose-600'
          }`}
        >
          {toast.text}
        </div>
      )}

      {/* Search bar */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 space-y-3">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative flex-1 min-w-[280px]">
            <Search className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
            <input
              data-testid="crm-search"
              value={queryInput}
              onChange={(e) => setQueryInput(e.target.value)}
              onKeyDown={(e) => !isImeEvent(e) && e.key === 'Enter' && applySearch()}
              placeholder="搜索 UID / 用户名 / 手机号 / 昵称 / 备注关键词，如：VIP客户 重点跟进"
              className="w-full pl-10 pr-9 py-2.5 bg-slate-950 border border-slate-800 rounded-xl text-sm text-slate-100 focus:outline-none focus:border-sky-500"
            />
            {queryInput && (
              <button
                type="button"
                aria-label="清空输入"
                onClick={() => {
                  setQueryInput('');
                  setPage(1);
                  setSelected(new Map());
                  setFilter((f) => ({ ...f, q: '' }));
                }}
                className="absolute right-2.5 top-1/2 -translate-y-1/2 w-6 h-6 rounded-md text-slate-500 hover:text-white hover:bg-slate-800 flex items-center justify-center cursor-pointer"
              >
                <X className="w-3.5 h-3.5" />
              </button>
            )}
          </div>
          <button
            type="button"
            data-testid="crm-search-btn"
            onClick={applySearch}
            className="px-4 py-2.5 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer"
          >
            <Search className="w-4 h-4" />
            搜索
          </button>
          <button
            type="button"
            onClick={() => void refreshAll()}
            title="刷新"
            className="px-3 py-2.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
          >
            <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          </button>
        </div>
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <div className="flex items-center gap-1 bg-slate-950/70 border border-slate-800 p-1 rounded-xl" data-testid="crm-status-tabs">
              {STATUS_TABS.map((tab) => {
                const active = filter.status === tab.key;
                const count = counts[tab.key];
                return (
                  <button
                    key={tab.key || 'all'}
                    type="button"
                    data-testid={`crm-tab-${tab.key || 'all'}`}
                    onClick={() => updateFilter({ status: tab.key })}
                    className={`px-3 py-1.5 rounded-lg text-xs font-medium transition cursor-pointer inline-flex items-center gap-1.5 ${
                      active
                        ? 'bg-sky-500/20 text-sky-300 border border-sky-500/30'
                        : 'text-slate-400 hover:text-slate-200 border border-transparent'
                    }`}
                  >
                    <span>{tab.label}</span>
                    {count !== undefined && count >= 0 && (
                      <span className="px-1.5 py-0.5 rounded bg-slate-900 text-[10px] text-slate-300">{count}</span>
                    )}
                  </button>
                );
              })}
            </div>

            <div className="flex items-center gap-1 bg-slate-950/70 border border-slate-800 p-1 rounded-xl" data-testid="crm-role-filter">
              {ROLE_FILTERS.map((rf) => {
                const active = filter.role === rf.key;
                return (
                  <button
                    key={rf.key || 'all-roles'}
                    type="button"
                    data-testid={`crm-role-${rf.key === 'admin,super_admin' ? 'admin' : (rf.key || 'all')}`}
                    onClick={() => updateFilter({ role: rf.key })}
                    className={`px-2.5 py-1.5 rounded-lg text-xs font-medium transition cursor-pointer ${
                      active
                        ? 'bg-indigo-500/20 text-indigo-200 border border-indigo-500/35'
                        : 'text-slate-400 hover:text-slate-200 border border-transparent'
                    }`}
                  >
                    {rf.label}
                  </button>
                );
              })}
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-4">
            <Toggle
              testId="crm-remark-only"
              checked={filter.remark_only}
              onChange={(v) => updateFilter({ remark_only: v })}
              label="仅看有备注用户"
            />
            <Toggle
              testId="crm-include-member"
              checked={filter.include_member_remarks}
              onChange={(v) => updateFilter({ include_member_remarks: v })}
              label="包含普通成员备注"
            />
          </div>
        </div>
      </div>

      {/* Bulk action bar */}
      <div
        data-testid="crm-bulk-bar"
        className="sticky top-0 z-20 bg-[#141821]/95 backdrop-blur border border-slate-800 rounded-2xl px-4 py-3 flex flex-wrap items-center gap-3"
      >
        <div className="flex items-center gap-1 bg-slate-950/70 border border-slate-800 p-1 rounded-xl">
          <button
            type="button"
            data-testid="crm-scope-selected"
            disabled={selected.size === 0}
            onClick={() => setScope('selected')}
            className={`px-3 py-1.5 rounded-lg text-xs font-medium cursor-pointer disabled:cursor-not-allowed disabled:opacity-40 ${
              scope === 'selected' ? 'bg-sky-500/20 text-sky-200 border border-sky-500/30' : 'text-slate-400 border border-transparent'
            }`}
          >
            仅作用于当前勾选（{selected.size} 人）
          </button>
          <button
            type="button"
            data-testid="crm-scope-filter"
            onClick={() => setScope('filter')}
            className={`px-3 py-1.5 rounded-lg text-xs font-medium cursor-pointer ${
              scope === 'filter' ? 'bg-sky-500/20 text-sky-200 border border-sky-500/30' : 'text-slate-400 border border-transparent'
            }`}
          >
            作用于当前检索命中的全部（{total} 人）
          </button>
        </div>
        <div className="h-6 w-px bg-slate-800 hidden md:block" />
        <div className="flex flex-wrap items-center gap-1.5">
          {bulkButtons.map((b) => (
            <button
              key={b.kind}
              type="button"
              data-testid={`crm-bulk-${b.kind}`}
              onClick={() => openModal(b.kind)}
              className={`px-2.5 py-1.5 rounded-lg bg-slate-800/80 hover:bg-slate-700 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer ${b.tone}`}
            >
              {b.icon}
              {b.label}
            </button>
          ))}
        </div>
        {selected.size > 0 && (
          <button
            type="button"
            onClick={() => setSelected(new Map())}
            className="ml-auto text-xs text-slate-400 hover:text-white cursor-pointer"
          >
            取消勾选
          </button>
        )}
      </div>

      {/* Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm" data-testid="crm-table">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="pl-3 pr-1.5 py-2.5 w-7">
                  <input
                    type="checkbox"
                    aria-label="全选本页"
                    data-testid="crm-select-page"
                    checked={allOnPageSelected}
                    onChange={togglePage}
                    className="accent-sky-500 cursor-pointer"
                  />
                </th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">UID</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">用户名</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">手机号</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">昵称</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">角色 / 邀请码</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">账号状态</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">前端客服备注 &amp; 后台备注</th>
                <th className="px-2 py-2.5 font-medium whitespace-nowrap">注册 / 上线</th>
                <th className="pl-2 pr-3 py-2.5 font-medium text-right whitespace-nowrap">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {loading && rows.length === 0 &&
                Array.from({ length: 6 }).map((_, i) => (
                  <tr key={`sk-${i}`}>
                    <td colSpan={10} className="px-4 py-3">
                      <div className="h-8 rounded-lg bg-slate-800/50 animate-pulse" />
                    </td>
                  </tr>
                ))}
              {rows.map((u) => {
                const checked = selected.has(u.uid);
                const admin = isAdminRole(u.role);
                return (
                  <tr
                    key={u.uid}
                    data-testid={`crm-row-${u.username}`}
                    className={`align-top transition ${checked ? 'bg-sky-500/[0.07]' : 'hover:bg-slate-800/30'}`}
                  >
                    <td className="pl-3 pr-1.5 py-2.5">
                      <input
                        type="checkbox"
                        aria-label={`勾选 ${u.username}`}
                        checked={checked}
                        onChange={() => toggleRow(u)}
                        className="accent-sky-500 cursor-pointer mt-1"
                      />
                    </td>
                    <td className="px-2 py-2.5 font-mono text-[11px] text-slate-400 whitespace-nowrap max-w-[96px] truncate" title={u.uid}>
                      <Highlight text={u.uid} words={keywords} />
                    </td>
                    <td className="px-2 py-2.5 whitespace-nowrap">
                      <div className="text-slate-100 font-medium text-[13px]">
                        @<Highlight text={u.username} words={keywords} />
                      </div>
                      <div className="flex items-center gap-1 mt-1">
                        {admin ? (
                          <span className="text-[10px] text-slate-500">管理员可随时修改</span>
                        ) : u.username_locked ? (
                          <span
                            data-testid="badge-locked"
                            className="px-1.5 py-0.5 rounded bg-amber-500/15 border border-amber-500/30 text-[10px] text-amber-300 inline-flex items-center gap-0.5"
                          >
                            <Lock className="w-2.5 h-2.5" />
                            已锁定
                          </span>
                        ) : (
                          <span className="px-1.5 py-0.5 rounded bg-emerald-500/10 border border-emerald-500/25 text-[10px] text-emerald-300">
                            可改 1 次
                          </span>
                        )}
                        {!admin && u.username_locked && (
                          <button
                            type="button"
                            data-testid="row-unlock"
                            onClick={() => setUnlockRow(u)}
                            className="text-[10px] px-1.5 py-0.5 rounded bg-slate-800 hover:bg-slate-700 text-emerald-300 cursor-pointer"
                          >
                            解锁
                          </button>
                        )}
                        <button
                          type="button"
                          data-testid="row-rename"
                          onClick={() => {
                            setRenameRow(u);
                            setRenameValue(u.username);
                            setRenameLock(true);
                          }}
                          className="text-[10px] px-1.5 py-0.5 rounded bg-slate-800 hover:bg-slate-700 text-sky-300 cursor-pointer"
                        >
                          改名
                        </button>
                      </div>
                    </td>
                    <td className="px-2 py-2.5 whitespace-nowrap text-[11px] text-slate-200 font-mono">
                      {u.phone ? <Highlight text={formatPhone(u.phone)} words={keywords} /> : <span className="text-slate-600">未绑定</span>}
                    </td>
                    <td className="px-2 py-2.5 text-slate-100 text-[13px] min-w-[76px] max-w-[112px] break-words leading-snug">
                      <Highlight text={u.nickname || u.username} words={keywords} />
                    </td>
                    <td className="px-2 py-2.5 whitespace-nowrap space-y-1">
                      <div>
                        <span
                          className={`px-2 py-0.5 rounded-md text-[11px] font-medium ${
                            u.role === 'super_admin'
                              ? 'bg-purple-500/15 text-purple-300 border border-purple-500/25'
                              : u.role === 'admin'
                                ? 'bg-sky-500/15 text-sky-300 border border-sky-500/25'
                                : 'bg-slate-800 text-slate-300'
                          }`}
                        >
                          {roleLabel(u.role)}
                        </span>
                      </div>
                      {admin && u.personal_invite_code ? (
                        <button
                          type="button"
                          onClick={() => void copyInviteCode(u.uid, u.personal_invite_code!)}
                          title="点击复制 6 位管理员专属邀请码"
                          className="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-sky-500/10 hover:bg-sky-500/20 border border-sky-500/25 text-sky-300 font-mono text-[10px] cursor-pointer"
                        >
                          <span>专属码 {u.personal_invite_code}</span>
                          {copiedCodeUid === u.uid ? (
                            <Check className="w-2.5 h-2.5 text-emerald-300" />
                          ) : (
                            <Copy className="w-2.5 h-2.5 opacity-80" />
                          )}
                        </button>
                      ) : u.invited_by_code ? (
                        <div className="text-[10px] font-mono text-emerald-300/90">
                          来源码 <Highlight text={u.invited_by_code} words={keywords} />
                        </div>
                      ) : null}
                    </td>
                    <td className="px-2 py-2.5 whitespace-nowrap">
                      <StatusBadges row={u} />
                    </td>
                    <td className="px-2 py-2.5">
                      <RemarkCards row={u} words={keywords} onSaveAdminRemark={saveInlineAdminRemark} />
                    </td>
                    <td className="px-2 py-2.5 text-[11px] text-slate-400 whitespace-nowrap leading-5">
                      <div>注册 {formatTime(u.created_at)}</div>
                      <div>上线 {formatTime(u.last_seen_at)}</div>
                    </td>
                    <td className="pl-2 pr-3 py-2.5 whitespace-nowrap">
                      <div className="flex items-center justify-end gap-1">
                        {(() => {
                          const isTargetSuperAdmin = u.role === 'super_admin';
                          const isTargetAdmin = u.role === 'admin' || isTargetSuperAdmin;
                          const isSelf = Boolean(currentUserUid && u.uid === currentUserUid);
                          const canEditOrReset = !isTargetSuperAdmin || isSuperAdmin || isSelf;
                          const canToggleAdmin = isSuperAdmin && !isTargetSuperAdmin && !isSelf;
                          const canDelete = !isTargetSuperAdmin && !isSelf && (isSuperAdmin || !isTargetAdmin);
                          return (
                            <>
                              {canEditOrReset && (
                                <button
                                  type="button"
                                  title="编辑资料"
                                  data-testid="row-edit"
                                  onClick={() => setEditRow(u)}
                                  className="px-2 py-1.5 rounded-lg bg-sky-600/20 hover:bg-sky-600/35 text-sky-200 text-xs inline-flex items-center gap-1 whitespace-nowrap shrink-0 cursor-pointer"
                                >
                                  <UserCog className="w-3.5 h-3.5 shrink-0" />
                                  <span>编辑</span>
                                </button>
                              )}
                              {canEditOrReset && (
                                <button
                                  type="button"
                                  title="重置密码"
                                  onClick={() => void resetPassword(u)}
                                  className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 shrink-0 cursor-pointer"
                                >
                                  <KeyRound className="w-3.5 h-3.5" />
                                </button>
                              )}
                              {canToggleAdmin && (
                                <button
                                  type="button"
                                  title={u.role === 'admin' ? '降级为普通成员' : '升级为管理员'}
                                  onClick={() => void toggleAdmin(u)}
                                  className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-sky-300 shrink-0 cursor-pointer"
                                >
                                  <Shield className="w-3.5 h-3.5" />
                                </button>
                              )}
                              {canDelete && (
                                <button
                                  type="button"
                                  title="永久删除账号"
                                  onClick={() => void deleteUser(u)}
                                  className="p-1.5 rounded-lg bg-slate-800 hover:bg-rose-500/20 text-slate-400 hover:text-rose-300 shrink-0 cursor-pointer"
                                >
                                  <Trash2 className="w-3.5 h-3.5" />
                                </button>
                              )}
                            </>
                          );
                        })()}
                      </div>
                    </td>
                  </tr>
                );
              })}
              {!loading && rows.length === 0 && (
                <tr>
                  <td colSpan={10} className="px-4 py-14">
                    <div className="flex flex-col items-center text-center gap-2" data-testid="crm-empty">
                      <div className="w-12 h-12 rounded-2xl bg-slate-800/80 flex items-center justify-center">
                        <SearchX className="w-6 h-6 text-slate-500" />
                      </div>
                      <div className="text-sm text-slate-200 font-medium">
                        {loadError ? '用户列表加载失败' : '没有找到匹配的用户'}
                      </div>
                      <div className="text-xs text-slate-500 max-w-sm">
                        {loadError
                          ? loadError
                          : hasActiveFilter
                            ? '试试更换关键词、切换状态或角色筛选，或关闭「仅看有备注用户」后再搜索'
                            : '还没有任何用户账号，可点击右上角新增'}
                      </div>
                      {hasActiveFilter && (
                        <button
                          type="button"
                          onClick={clearSearch}
                          className="mt-1 px-3 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-xs text-slate-200 cursor-pointer"
                        >
                          清空搜索条件
                        </button>
                      )}
                    </div>
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>

        {/* Pagination */}
        <div className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 border-t border-slate-800 text-xs text-slate-400">
          <div data-testid="crm-total">
            共 <span className="text-slate-100 font-semibold">{total}</span> 位用户
            {selected.size > 0 && (
              <span className="ml-2 text-sky-300">已勾选 {selected.size} 位</span>
            )}
          </div>
          <div className="flex items-center gap-2">
            <span>每页</span>
            <select
              data-testid="crm-page-size"
              value={pageSize}
              onChange={(e) => {
                setPageSize(Number(e.target.value));
                setPage(1);
              }}
              className="px-2 py-1 bg-slate-950 border border-slate-800 rounded-lg text-slate-200 cursor-pointer"
            >
              {PAGE_SIZES.map((s) => (
                <option key={s} value={s}>
                  {s} 条
                </option>
              ))}
            </select>
            <button
              type="button"
              aria-label="上一页"
              disabled={page <= 1}
              onClick={() => setPage((p) => Math.max(1, p - 1))}
              className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 disabled:opacity-40 disabled:cursor-not-allowed cursor-pointer"
            >
              <ChevronLeft className="w-4 h-4" />
            </button>
            <span className="text-slate-300">
              第 {page} / {totalPages} 页
            </span>
            <button
              type="button"
              aria-label="下一页"
              disabled={page >= totalPages}
              onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
              className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 disabled:opacity-40 disabled:cursor-not-allowed cursor-pointer"
            >
              <ChevronRight className="w-4 h-4" />
            </button>
          </div>
        </div>
      </div>

      {renderModal()}

      {batchResult && (
        <ModalShell
          testId="crm-modal-result"
          title={`${ACTION_LABEL[batchResult.action as BatchAction] || '批量操作'}已完成`}
          icon={<CheckCircle2 className="w-5 h-5 text-emerald-400" />}
          onClose={() => setBatchResult(null)}
          footer={
            <button
              type="button"
              onClick={() => setBatchResult(null)}
              className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold cursor-pointer"
            >
              知道了
            </button>
          }
        >
          <div className="grid grid-cols-3 gap-2 text-center">
            <div className="rounded-xl bg-slate-950/70 border border-slate-800 py-3">
              <div className="text-2xl font-bold text-white">{batchResult.matched}</div>
              <div className="text-xs text-slate-500 mt-0.5">命中用户</div>
            </div>
            <div className="rounded-xl bg-emerald-500/10 border border-emerald-500/25 py-3">
              <div className="text-2xl font-bold text-emerald-300">{batchResult.affected}</div>
              <div className="text-xs text-slate-500 mt-0.5">操作成功</div>
            </div>
            <div className="rounded-xl bg-amber-500/10 border border-amber-500/25 py-3">
              <div className="text-2xl font-bold text-amber-300">{batchResult.skipped.length}</div>
              <div className="text-xs text-slate-500 mt-0.5">已跳过</div>
            </div>
          </div>
          {batchResult.skipped.length > 0 && (
            <div className="max-h-40 overflow-y-auto rounded-xl border border-slate-800 divide-y divide-slate-800">
              {batchResult.skipped.slice(0, 50).map((s) => (
                <div key={s.uid} className="flex items-center justify-between px-3 py-1.5 text-xs">
                  <span className="font-mono text-slate-400">{s.uid}</span>
                  <span className="text-amber-300">{skipReasonText(s.reason)}</span>
                </div>
              ))}
            </div>
          )}
        </ModalShell>
      )}

      {renameRow && (
        <ModalShell
          testId="crm-modal-rename"
          title={`修改 @${renameRow.username} 的用户名`}
          icon={<Pencil className="w-5 h-5 text-sky-400" />}
          onClose={() => setRenameRow(null)}
          footer={
            <>
              <button
                type="button"
                onClick={() => setRenameRow(null)}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
              >
                取消
              </button>
              <button
                type="button"
                data-testid="rename-confirm"
                disabled={busy}
                onClick={() => void submitRename()}
                className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-40"
              >
                {busy ? '正在保存…' : '保存新用户名'}
              </button>
            </>
          }
        >
          <div>
            <div className="text-xs text-slate-400 mb-1.5">新用户名（5~32 位，以字母开头，仅含字母、数字或下划线）</div>
            <div className="relative">
              <span className="absolute left-3 top-1/2 -translate-y-1/2 text-slate-500">@</span>
              <input
                data-testid="rename-input"
                value={renameValue}
                onChange={(e) => setRenameValue(e.target.value)}
                className="w-full pl-7 pr-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-sky-500"
              />
            </div>
          </div>
          {!isAdminRole(renameRow.role) && (
            <label className="flex items-start gap-2 text-sm text-slate-200 cursor-pointer">
              <input
                type="checkbox"
                checked={renameLock}
                onChange={(e) => setRenameLock(e.target.checked)}
                className="accent-sky-500 mt-1"
              />
              <span>
                改名后保持锁定
                <span className="block text-xs text-slate-500">取消勾选则用户还可以再自主修改 1 次</span>
              </span>
            </label>
          )}
        </ModalShell>
      )}

      <ConfirmActionModal
        open={Boolean(unlockRow)}
        testId="crm-modal-unlock-one"
        confirmTestId="unlock-one-confirm"
        title="确认解锁改名"
        danger={false}
        loading={busy}
        confirmText="确认解锁"
        description={
          unlockRow ? (
            <div>
              确定为{' '}
              <span className="text-white font-semibold">
                {unlockRow.nickname || unlockRow.username}（@{unlockRow.username}）
              </span>{' '}
              解锁用户名修改限制吗？
            </div>
          ) : null
        }
        impactSummary="影响范围：解锁后该用户可再自主修改 1 次用户名，改完后系统将自动重新锁定"
        onConfirm={submitUnlock}
        onCancel={() => !busy && setUnlockRow(null)}
      />

      {resetPwdRow && (
        <ModalShell
          testId="crm-modal-reset-password"
          title="重置登录密码"
          icon={<KeyRound className="w-5 h-5 text-sky-400" />}
          onClose={() => setResetPwdRow(null)}
          footer={
            <>
              <button
                type="button"
                onClick={() => setResetPwdRow(null)}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
              >
                取消
              </button>
              <button
                type="button"
                data-testid="reset-password-confirm"
                disabled={busy}
                onClick={() => void submitResetPassword()}
                className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-40"
              >
                {busy ? '提交中…' : '确认重置密码'}
              </button>
            </>
          }
        >
          <div className="space-y-3">
            <div>
              为 <span className="text-white font-semibold">{resetPwdRow.nickname || resetPwdRow.username}（@{resetPwdRow.username}）</span>{' '}
              设置新登录密码（至少 6 位字符）：
            </div>
            <div className="relative">
              <input
                type={resetPwdVisible ? 'text' : 'password'}
                autoFocus
                value={resetPwdValue}
                onChange={(e) => {
                  setResetPwdValue(e.target.value);
                  if (resetPwdError) setResetPwdError('');
                }}
                onKeyDown={(e) => {
                  if (!isImeEvent(e) && e.key === 'Enter') void submitResetPassword();
                }}
                placeholder="请输入至少 6 位新密码"
                className="w-full px-3.5 py-2 pr-10 bg-slate-950 border border-slate-700 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
              />
              <button
                type="button"
                aria-label={resetPwdVisible ? '隐藏密码' : '显示密码'}
                onClick={() => setResetPwdVisible((v) => !v)}
                className="absolute right-2.5 top-1/2 -translate-y-1/2 p-1 rounded text-slate-400 hover:text-white cursor-pointer"
              >
                {resetPwdVisible ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
              </button>
            </div>
            {resetPwdError && (
              <div className="px-3 py-2 rounded-lg bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs">
                {resetPwdError}
              </div>
            )}
          </div>
        </ModalShell>
      )}

      <ConfirmActionModal
        open={Boolean(roleConfirmRow)}
        testId="crm-modal-toggle-admin"
        confirmTestId="toggle-admin-confirm"
        title={roleConfirmRow?.role === 'admin' ? '确认降级为普通成员' : '确认升级为管理员'}
        danger={roleConfirmRow?.role === 'admin'}
        loading={busy}
        confirmText={roleConfirmRow?.role === 'admin' ? '确认降级' : '确认升级为管理员'}
        description={
          roleConfirmRow ? (
            <div>
              确定要将{' '}
              <span className="text-white font-semibold">
                {roleConfirmRow.nickname || roleConfirmRow.username}（@{roleConfirmRow.username}）
              </span>{' '}
              {roleConfirmRow.role === 'admin' ? '降级为普通成员吗？' : '升级为管理员吗？'}
            </div>
          ) : null
        }
        impactSummary={
          roleConfirmRow?.role === 'admin'
            ? '影响范围：降级后将立即失去管理后台权限与管理员豁免标识，受全站功能开关管控'
            : '影响范围：升级后将获得管理后台操作权限，并自动豁免普通成员功能限制'
        }
        onConfirm={submitToggleAdmin}
        onCancel={() => !busy && setRoleConfirmRow(null)}
      />

      <ConfirmActionModal
        open={Boolean(deleteTarget)}
        testId="crm-modal-delete"
        confirmTestId="delete-user-confirm"
        title="确认永久删除账号"
        danger={true}
        loading={deletingUser}
        confirmText="确认永久删除"
        description={
          deleteTarget ? (
            <div>
              确定要永久删除账号「
              <span className="text-white font-semibold">
                {deleteTarget.nickname || deleteTarget.username} (@{deleteTarget.username})
              </span>
              」（<code className="text-xs text-slate-400">{deleteTarget.uid}</code>）吗？
            </div>
          ) : null
        }
        impactSummary="影响范围：将永久删除该用户及所有会话数据，并立即踢出其全部在线设备，该操作不可撤销"
        onConfirm={confirmDeleteUser}
        onCancel={() => !deletingUser && setDeleteTarget(null)}
      />

      {editRow && (
        <UserEditDrawer
          client={client}
          row={editRow}
          currentUserRole={currentUserRole}
          currentUserUid={currentUserUid}
          onClose={() => setEditRow(null)}
          onSaved={async (msg) => {
            setEditRow(null);
            showToast(msg);
            await refreshAll();
          }}
          onError={(msg) => showToast(msg, 'err')}
        />
      )}
    </div>
  );
}

function UserEditDrawer({
  client,
  row,
  currentUserRole,
  currentUserUid,
  onClose,
  onSaved,
  onError,
}: {
  client: AdminApiClient;
  row: AdminUserCRMRow;
  currentUserRole?: string;
  currentUserUid?: string;
  onClose: () => void;
  onSaved: (msg: string) => void | Promise<void>;
  onError: (msg: string) => void;
}) {
  const currentlyMuted = isMuted(row);
  const [nickname, setNickname] = useState(row.nickname || '');
  const [username, setUsername] = useState(row.username || '');
  const [usernameLocked, setUsernameLocked] = useState(Boolean(row.username_locked));
  const [phone, setPhone] = useState(row.phone || '');
  const [adminRemark, setAdminRemark] = useState(row.admin_remark || '');
  const [status, setStatus] = useState<'active' | 'frozen' | 'disabled'>(
    row.status === 'frozen' ? 'frozen' : row.status === 'disabled' ? 'disabled' : 'active',
  );
  const [muteChoice, setMuteChoice] = useState<string>(currentlyMuted ? 'keep' : 'none');
  const [mutedReason, setMutedReason] = useState(row.muted_reason || '');
  const [saving, setSaving] = useState(false);
  const admin = isAdminRole(row.role);
  const isSelf = Boolean(currentUserUid && row.uid === currentUserUid);
  const isSuperAdmin = currentUserRole === 'super_admin';
  const canEditStatus = !isSelf && row.role !== 'super_admin' && (isSuperAdmin || row.role !== 'admin');

  const save = async () => {
    const payload: Record<string, unknown> = {};
    if (nickname.trim() && nickname.trim() !== (row.nickname || '')) payload.nickname = nickname.trim();
    const uname = username.trim().replace(/^@/, '');
    if (uname !== row.username) {
      if (!isValidFdbUsername(uname)) {
        onError('用户名需以字母开头，5–32 位字母、数字或下划线');
        return;
      }
      payload.username = uname;
    }
    if (!admin && usernameLocked !== Boolean(row.username_locked)) payload.username_locked = usernameLocked;
    if (phone.trim() !== (row.phone || '')) payload.phone = phone.trim();
    if (adminRemark !== (row.admin_remark || '')) payload.admin_remark = adminRemark;
    const origStatus = row.status === 'frozen' ? 'frozen' : row.status === 'disabled' ? 'disabled' : 'active';
    if (canEditStatus && status !== origStatus) payload.status = status;
    if (muteChoice === 'none') {
      if (currentlyMuted) payload.muted_until = null;
    } else if (muteChoice !== 'keep') {
      const opt = MUTE_OPTIONS.find((o) => o.key === muteChoice);
      if (opt) {
        payload.muted_until = opt.permanent
          ? PERMANENT_MUTE_ISO
          : new Date(Date.now() + opt.minutes * 60000).toISOString();
        payload.muted_reason = mutedReason.trim();
      }
    } else if (mutedReason !== (row.muted_reason || '')) {
      payload.muted_reason = mutedReason.trim();
    }
    if (Object.keys(payload).length === 0) {
      onClose();
      return;
    }
    setSaving(true);
    try {
      await client.updateUser(row.uid, payload);
      await onSaved(`已保存 @${uname || row.username} 的资料`);
    } catch (e) {
      onError(e instanceof Error ? e.message : '保存失败');
    } finally {
      setSaving(false);
    }
  };

  const inputCls =
    'w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500';

  return (
    <div className="fixed inset-0 z-50 flex justify-end" data-testid="crm-edit-drawer">
      <div className="absolute inset-0 bg-black/60 backdrop-blur-[2px]" onClick={onClose} />
      <aside className="relative w-full max-w-[460px] h-full bg-slate-900 border-l border-slate-800 shadow-2xl flex flex-col">
        <div className="px-5 h-16 border-b border-slate-800 flex items-center justify-between shrink-0">
          <div className="min-w-0">
            <div className="text-base font-bold text-white truncate">编辑用户资料</div>
            <div className="text-[11px] text-slate-500 font-mono truncate">
              {roleLabel(row.role)} · UID {row.uid}
            </div>
          </div>
          <button
            type="button"
            aria-label="关闭"
            onClick={onClose}
            className="w-8 h-8 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
          >
            ✕
          </button>
        </div>
        <div className="flex-1 overflow-y-auto px-5 py-4 space-y-4 text-sm">
          <div>
            <label className="block text-xs text-slate-400 mb-1">昵称</label>
            <input value={nickname} onChange={(e) => setNickname(e.target.value)} className={inputCls} />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1">用户名</label>
            <div className="relative">
              <span className="absolute left-3 top-1/2 -translate-y-1/2 text-slate-500">@</span>
              <input
                data-testid="drawer-username"
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                className={`${inputCls} pl-7 font-mono`}
              />
            </div>
            {!admin ? (
              <div className="mt-2">
                <Toggle
                  testId="drawer-username-locked"
                  checked={usernameLocked}
                  onChange={setUsernameLocked}
                  label={usernameLocked ? '已锁定（用户不能自行修改）' : '未锁定（用户还能自主修改 1 次）'}
                />
              </div>
            ) : (
              <div className="text-[11px] text-slate-500 mt-1">管理员账号不受用户名锁定限制</div>
            )}
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1">手机号</label>
            <input
              data-testid="drawer-phone"
              value={phone}
              onChange={(e) => setPhone(e.target.value)}
              placeholder="11 位手机号，例如 13800000001"
              className={`${inputCls} font-mono`}
            />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1">后台备注（仅管理员可见，可被搜索）</label>
            <textarea
              data-testid="drawer-admin-remark"
              value={adminRemark}
              onChange={(e) => setAdminRemark(e.target.value)}
              rows={3}
              maxLength={500}
              placeholder="例如：VIP 客户，上级 张三"
              className={inputCls}
            />
            <div className="text-right text-[10px] text-slate-600 mt-0.5">{adminRemark.length} / 500</div>
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">账号状态</label>
            <div className="grid grid-cols-3 gap-2">
              {(
                [
                  { key: 'active', label: '正常', tone: 'bg-emerald-500/20 border-emerald-500/50 text-emerald-200' },
                  { key: 'frozen', label: '冻结', tone: 'bg-cyan-500/20 border-cyan-500/50 text-cyan-200' },
                  { key: 'disabled', label: '停用', tone: 'bg-rose-500/20 border-rose-500/50 text-rose-200' },
                ] as const
              ).map((o) => (
                <button
                  key={o.key}
                  type="button"
                  data-testid={`drawer-status-${o.key}`}
                  disabled={!canEditStatus}
                  onClick={() => setStatus(o.key)}
                  className={`py-2 rounded-xl text-sm border cursor-pointer disabled:cursor-not-allowed disabled:opacity-50 ${
                    status === o.key ? `${o.tone} font-semibold` : 'bg-slate-950/60 border-slate-800 text-slate-300 hover:border-slate-600'
                  }`}
                >
                  {o.label}
                </button>
              ))}
            </div>
            {status === 'frozen' && (
              <div className="text-[11px] text-cyan-300/80 mt-1.5">冻结后立即强制下线，资料与聊天记录完整保留。</div>
            )}
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">
              禁言
              {currentlyMuted && <span className="ml-2 text-amber-300">当前：{muteRemainingText(row.muted_until)}</span>}
            </label>
            <select
              data-testid="drawer-mute"
              value={muteChoice}
              onChange={(e) => setMuteChoice(e.target.value)}
              className={`${inputCls} cursor-pointer`}
            >
              {currentlyMuted && <option value="keep">保持当前禁言</option>}
              <option value="none">{currentlyMuted ? '立即解除禁言' : '不禁言'}</option>
              {MUTE_OPTIONS.map((o) => (
                <option key={o.key} value={o.key}>
                  禁言 {o.label}
                </option>
              ))}
            </select>
            {muteChoice !== 'none' && (
              <input
                value={mutedReason}
                onChange={(e) => setMutedReason(e.target.value)}
                placeholder="禁言原因（用户发消息时会看到）"
                maxLength={200}
                className={`${inputCls} mt-2`}
              />
            )}
          </div>
          <div>
            <div className="text-xs text-slate-400 mb-1.5">客服 / 管理员备注</div>
            <RemarkCards row={{ ...row, admin_remark: '' }} words={[]} />
          </div>
        </div>
        <div className="px-5 py-4 border-t border-slate-800 flex justify-end gap-2 shrink-0">
          <button
            type="button"
            onClick={onClose}
            className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
          >
            取消
          </button>
          <button
            type="button"
            data-testid="drawer-save"
            disabled={saving}
            onClick={() => void save()}
            className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-40"
          >
            {saving ? '正在保存…' : '保存修改'}
          </button>
        </div>
      </aside>
    </div>
  );
}
