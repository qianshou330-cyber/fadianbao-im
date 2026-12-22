import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  BellRing,
  CheckCircle2,
  AlertCircle,
  Users,
  Search,
  Send,
  RefreshCw,
  Copy,
  Filter,
  Sparkles,
  UserCheck,
  ShieldCheck,
  X,
  CheckSquare,
  Square,
  Clock,
  Megaphone,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminUserCRMRow,
  NotificationRecipient,
  NotificationTargetMode,
  NotificationTaskItem,
} from '../api';
import { isImeEvent } from '../ime';

function formatDateTime(raw?: string | null): string {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function modeLabel(mode: string): string {
  if (mode === 'all') return '全体活跃用户';
  if (mode === 'keyword') return '关键词精准筛选';
  if (mode === 'uids') return '手工指定客户';
  return mode || '-';
}

function splitKeywords(raw: string): string[] {
  return raw
    .split(/[\s,，、;；|]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function renderHighlightedText(text: string, keywords: string[]): React.ReactNode {
  if (!text) return null;
  if (!keywords.length) return text;
  const escaped = keywords.map((k) => k.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).filter(Boolean);
  if (!escaped.length) return text;
  const regex = new RegExp(`(${escaped.join('|')})`, 'gi');
  const parts = text.split(regex);
  return parts.map((part, idx) => {
    const isHit = keywords.some((k) => part.toLowerCase() === k.toLowerCase());
    return isHit ? (
      <mark key={idx} className="bg-amber-500/30 text-amber-200 px-1 rounded font-semibold">
        {part}
      </mark>
    ) : (
      <React.Fragment key={idx}>{part}</React.Fragment>
    );
  });
}

function collectRemarks(r: NotificationRecipient): string[] {
  const out: string[] = [];
  if (r.matched_remark && r.matched_remark.trim()) {
    out.push(r.matched_remark.trim());
  }
  if (r.admin_remark && r.admin_remark.trim() && !out.includes(r.admin_remark.trim())) {
    out.push(`后台备注：${r.admin_remark.trim()}`);
  }
  if (Array.isArray(r.staff_remarks)) {
    for (const sr of r.staff_remarks) {
      const text = (sr.remark || sr.note || '').trim();
      if (!text) continue;
      const author = sr.author_nickname || sr.author_username || sr.author_uid || '客服';
      const label = `${author}：${text}`;
      if (!out.includes(label)) out.push(label);
    }
  }
  return out;
}

export default function NotificationsPage({ client }: { client: AdminApiClient }) {
  // Audience mode & filters
  const [targetMode, setTargetMode] = useState<NotificationTargetMode>('keyword');
  const [keyword, setKeyword] = useState('');
  const [remarkOnly, setRemarkOnly] = useState(true);
  const [includeMemberRemarks, setIncludeMemberRemarks] = useState(false);

  // Manual user picker state (for targetMode === 'uids')
  const [manualSearch, setManualSearch] = useState('');
  const [manualCandidates, setManualCandidates] = useState<AdminUserCRMRow[]>([]);
  const [searchingManual, setSearchingManual] = useState(false);
  const [manualSelectedMap, setManualSelectedMap] = useState<Record<string, NotificationRecipient>>({});

  // Preview state
  const [previewLoading, setPreviewLoading] = useState(false);
  const [hasPreviewed, setHasPreviewed] = useState(false);
  const [previewTotal, setPreviewTotal] = useState(0);
  const [previewRecipients, setPreviewRecipients] = useState<NotificationRecipient[]>([]);
  const [excludedUids, setExcludedUids] = useState<Set<string>>(() => new Set());
  const [excludeAll, setExcludeAll] = useState(false);
  const [includedOverrideUids, setIncludedOverrideUids] = useState<Set<string>>(() => new Set());

  // Compose state
  const [title, setTitle] = useState('');
  const [body, setBody] = useState('');
  const [showBanner, setShowBanner] = useState(true);

  // Send & confirm modal state
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [sending, setSending] = useState(false);

  // History state
  const [history, setHistory] = useState<NotificationTaskItem[]>([]);
  const [loadingHistory, setLoadingHistory] = useState(true);

  // Feedback
  const [toast, setToast] = useState('');
  const [errorMsg, setErrorMsg] = useState('');
  const toastTimerRef = useRef<number | null>(null);

  const clearToastTimer = () => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
      toastTimerRef.current = null;
    }
  };

  useEffect(() => () => clearToastTimer(), []);

  const showToast = (msg: string) => {
    clearToastTimer();
    setToast(msg);
    setErrorMsg('');
    toastTimerRef.current = window.setTimeout(() => {
      setToast('');
      toastTimerRef.current = null;
    }, 5000);
  };

  const loadHistory = async () => {
    setLoadingHistory(true);
    try {
      const res = await client.listNotificationHistory(50);
      setHistory(res.tasks || []);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '加载历史官方通知记录失败');
    } finally {
      setLoadingHistory(false);
    }
  };

  useEffect(() => {
    void loadHistory();
  }, [client]);

  const searchManualUsers = async (qStr = manualSearch) => {
    setSearchingManual(true);
    setErrorMsg('');
    try {
      const res = await client.searchUsersCRM(
        {
          q: qStr,
          role: '',
          status: 'active',
          remark_only: false,
          include_member_remarks: true,
        },
        1,
        50,
      );
      setManualCandidates((res.users || []).filter((u) => u.uid !== 'sys_777000'));
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '检索客户列表失败');
    } finally {
      setSearchingManual(false);
    }
  };

  useEffect(() => {
    if (targetMode === 'uids' && manualCandidates.length === 0) {
      void searchManualUsers('');
    }
  }, [targetMode]);

  const toggleManualPick = (user: AdminUserCRMRow) => {
    setManualSelectedMap((prev) => {
      const next = { ...prev };
      if (next[user.uid]) {
        delete next[user.uid];
      } else {
        next[user.uid] = {
          uid: user.uid,
          username: user.username,
          nickname: user.nickname,
          phone: user.phone,
          role: user.role,
          status: user.status,
          admin_remark: user.admin_remark,
          staff_remarks: user.staff_remarks,
        };
      }
      return next;
    });
    setHasPreviewed(false);
    setExcludeAll(false);
    setIncludedOverrideUids(new Set());
  };

  const manualSelectedUids = useMemo(() => Object.keys(manualSelectedMap), [manualSelectedMap]);

  const handleModeChange = (nextMode: NotificationTargetMode) => {
    setTargetMode(nextMode);
    setHasPreviewed(false);
    setPreviewRecipients([]);
    setPreviewTotal(0);
    setExcludedUids(new Set());
    setExcludeAll(false);
    setIncludedOverrideUids(new Set());
    setErrorMsg('');
  };

  const runPreview = async (): Promise<number> => {
    setErrorMsg('');
    if (targetMode === 'keyword' && !keyword.trim()) {
      setErrorMsg('请输入要筛选的关键词（例如客服备注「VIP客户」「重点跟进」、昵称、用户名或手机号）');
      return -1;
    }
    if (targetMode === 'uids' && manualSelectedUids.length === 0) {
      setErrorMsg('请先在下方客户列表中勾选至少一位目标客户');
      return -1;
    }

    setPreviewLoading(true);
    try {
      const res = await client.previewNotification({
        target_mode: targetMode,
        keyword: targetMode === 'keyword' ? keyword.trim() : undefined,
        remark_only: targetMode === 'keyword' ? remarkOnly : undefined,
        include_member_remarks: targetMode === 'keyword' ? includeMemberRemarks : undefined,
        uids: targetMode === 'uids' ? manualSelectedUids : undefined,
        limit: 200,
      });
      const list = res.recipients || [];
      const matchedCount = res.matched_count ?? res.total ?? list.length;
      setPreviewRecipients(list);
      setPreviewTotal(matchedCount);
      setExcludedUids(new Set());
      setExcludeAll(false);
      setIncludedOverrideUids(new Set());
      setHasPreviewed(true);
      return matchedCount;
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '预览受众名单失败');
      return -1;
    } finally {
      setPreviewLoading(false);
    }
  };

  const toggleExcludeUid = (uid: string) => {
    if (excludeAll) {
      setIncludedOverrideUids((prev) => {
        const next = new Set(prev);
        if (next.has(uid)) next.delete(uid);
        else next.add(uid);
        return next;
      });
      return;
    }
    setExcludedUids((prev) => {
      const next = new Set(prev);
      if (next.has(uid)) next.delete(uid);
      else next.add(uid);
      return next;
    });
  };

  const toggleAllPreviewRows = () => {
    if (excludeAll) {
      if (previewTotal > previewRecipients.length) {
        if (includedOverrideUids.size >= previewRecipients.length) {
          setIncludedOverrideUids(new Set());
        } else {
          setIncludedOverrideUids(new Set(previewRecipients.map((r) => r.uid)));
        }
      } else {
        setExcludeAll(false);
        setExcludedUids(new Set());
        setIncludedOverrideUids(new Set());
      }
      return;
    }
    if (excludedUids.size >= previewRecipients.length) {
      setExcludedUids(new Set());
    } else {
      setExcludedUids(new Set(previewRecipients.map((r) => r.uid)));
    }
  };

  const toggleExcludeAllMatched = () => {
    if (excludeAll) {
      setExcludeAll(false);
      setExcludedUids(new Set());
      setIncludedOverrideUids(new Set());
    } else {
      setExcludeAll(true);
      setExcludedUids(new Set(previewRecipients.map((r) => r.uid)));
      setIncludedOverrideUids(new Set());
    }
  };

  const effectiveSendCount = useMemo(() => {
    if (excludeAll) return includedOverrideUids.size;
    if (targetMode === 'uids' && !hasPreviewed) {
      return manualSelectedUids.length;
    }
    if (!hasPreviewed) return 0;
    return Math.max(0, previewTotal - excludedUids.size);
  }, [excludeAll, includedOverrideUids.size, targetMode, hasPreviewed, manualSelectedUids.length, previewTotal, excludedUids.size]);

  const highlightKeywords = useMemo(
    () => (targetMode === 'keyword' ? splitKeywords(keyword) : splitKeywords(manualSearch)),
    [targetMode, keyword, manualSearch],
  );

  const openConfirmModal = async () => {
    setErrorMsg('');
    if (!title.trim()) {
      setErrorMsg('请填写官方通知标题');
      return;
    }
    if (!body.trim()) {
      setErrorMsg('请填写官方通知正文内容');
      return;
    }
    if (!hasPreviewed) {
      const matchedCount = await runPreview();
      if (matchedCount < 0) return;
      if (matchedCount === 0) {
        setErrorMsg('未匹配到符合条件的客户（0 人），请调整筛选条件后再发送');
        return;
      }
    } else if (effectiveSendCount <= 0) {
      setErrorMsg('当前实际可发送受众为 0 人，请调整筛选条件或取消排除项');
      return;
    }
    setConfirmOpen(true);
  };

  const handleConfirmSend = async () => {
    if (sending) return;
    if (effectiveSendCount <= 0) {
      setErrorMsg('当前实际可发送受众为 0 人，请调整筛选条件或取消排除项');
      setConfirmOpen(false);
      return;
    }

    setSending(true);
    setErrorMsg('');
    try {
      const useOverrideUids = excludeAll && includedOverrideUids.size > 0;
      const excludedArr = Array.from(excludedUids);
      const effectiveTargetMode: NotificationTargetMode = useOverrideUids ? 'uids' : targetMode;
      const effectiveUids = useOverrideUids
        ? Array.from(includedOverrideUids)
        : targetMode === 'uids'
          ? manualSelectedUids.filter((id) => !excludedUids.has(id))
          : undefined;

      const res = await client.sendNotification({
        target_mode: effectiveTargetMode,
        keyword: effectiveTargetMode === 'keyword' ? keyword.trim() : undefined,
        remark_only: effectiveTargetMode === 'keyword' ? remarkOnly : undefined,
        include_member_remarks: effectiveTargetMode === 'keyword' ? includeMemberRemarks : undefined,
        uids: effectiveUids,
        exclude_uids: effectiveTargetMode !== 'uids' && excludedArr.length > 0 ? excludedArr : undefined,
        exclude_all: effectiveTargetMode !== 'uids' && excludeAll ? true : undefined,
        title: title.trim(),
        body: body.trim(),
        show_banner: showBanner,
        delivery_mode: 'service_777000',
      });

      setConfirmOpen(false);
      const sent = res.sent_count ?? res.task?.sent_count ?? effectiveSendCount;
      const failed = res.failed_count ?? res.task?.failed_count ?? 0;
      const matched = res.matched_count ?? res.task?.matched_count ?? effectiveSendCount;
      if (effectiveTargetMode === 'uids' && res.task?.id && effectiveUids && effectiveUids.length > 0) {
        try {
          const previewByUid: Record<string, NotificationRecipient> = {};
          for (const item of previewRecipients) {
            previewByUid[item.uid] = item;
          }
          const fullSnapshot = effectiveUids.map(
            (id) => manualSelectedMap[id] || previewByUid[id] || { uid: id, username: id, nickname: id },
          );
          localStorage.setItem(`fdb_admin_notif_uids_${res.task.id}`, JSON.stringify(fullSnapshot));
        } catch {
          // ignore storage quota errors
        }
      }
      showToast(
        `官方通知已成功投递至「发电报 服务通知 (777000)」：精准命中 ${matched} 人，成功送达 ${sent} 人${failed > 0 ? `，失败 ${failed} 人` : ''}`,
      );
      await loadHistory();
    } catch (err) {
      setConfirmOpen(false);
      setErrorMsg(err instanceof Error ? err.message : '发送官方通知失败');
    } finally {
      setSending(false);
    }
  };

  const reuseTemplate = (task: NotificationTaskItem) => {
    const mode: NotificationTargetMode =
      task.target_mode === 'all' || task.target_mode === 'keyword' || task.target_mode === 'uids'
        ? task.target_mode
        : 'all';
    setTargetMode(mode);
    setKeyword(task.keyword || '');
    setRemarkOnly(Boolean(task.remark_only));
    setTitle(task.title || '');
    setBody(task.body || '');
    setShowBanner(task.show_banner !== false);
    setHasPreviewed(false);
    setPreviewRecipients([]);
    setPreviewTotal(0);
    setExcludedUids(new Set());
    setExcludeAll(false);
    setIncludedOverrideUids(new Set());
    setErrorMsg('');

    let truncatedNote = '';
    if (mode === 'uids') {
      const restored: Record<string, NotificationRecipient> = {};
      if (task.id) {
        try {
          const cachedRaw = localStorage.getItem(`fdb_admin_notif_uids_${task.id}`);
          if (cachedRaw) {
            const cachedList = JSON.parse(cachedRaw);
            if (Array.isArray(cachedList)) {
              for (const item of cachedList) {
                if (item && typeof item === 'object' && typeof item.uid === 'string' && item.uid) {
                  restored[item.uid] = item as NotificationRecipient;
                }
              }
            }
          }
        } catch {
          // ignore malformed cache
        }
      }
      const explicitUids = task.uids || task.target_uids || task.recipient_uids || [];
      for (const uid of explicitUids) {
        if (uid && !restored[uid]) {
          restored[uid] = { uid, username: uid, nickname: uid };
        }
      }
      if (task.recipient_preview_json) {
        try {
          const parsed = JSON.parse(task.recipient_preview_json);
          if (Array.isArray(parsed)) {
            for (const item of parsed) {
              if (typeof item === 'string' && item) {
                restored[item] = restored[item] || { uid: item, username: item, nickname: item };
              } else if (item && typeof item === 'object' && typeof item.uid === 'string' && item.uid) {
                restored[item.uid] = {
                  uid: item.uid,
                  username: item.username || item.uid,
                  nickname: item.nickname || item.username || item.uid,
                  phone: item.phone,
                  role: item.role,
                  status: item.status,
                  admin_remark: item.admin_remark,
                  staff_remarks: item.staff_remarks,
                };
              }
            }
          }
        } catch {
          // ignore malformed preview json
        }
      }
      const restoredCount = Object.keys(restored).length;
      setManualSelectedMap(restored);
      const expectedTotal = Math.max(task.matched_count || 0, task.sent_count || 0);
      if (expectedTotal > restoredCount) {
        truncatedNote = `模板已复用，但注意：原任务共指定 ${expectedTotal} 人，历史预览仅保留前 ${restoredCount} 人（超 20 人部分未随服务端摘要返回），请补全其余名单后再发送！`;
      }
    }

    if (truncatedNote) {
      clearToastTimer();
      setToast('');
      setErrorMsg(truncatedNote);
    } else {
      showToast('已一键复用历史模板，请点击「预览受众名单」确认后发送');
    }
    window.scrollTo({ top: 0, behavior: 'smooth' });
  };

  return (
    <div className="space-y-6">
      {/* Page Header */}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="text-xl font-bold text-white flex items-center gap-2">
            <BellRing className="w-5 h-5 text-sky-400" />
            官方通知服务（777000 蓝标直达）
          </h2>
          <p className="text-sm text-slate-400 mt-1">
            通过官方蓝标「发电报 服务通知」向全体活跃用户或按客服备注关键词精准筛选的客群发送重要通知，在线秒推、离线存库必达。
          </p>
        </div>
        <div className="inline-flex items-center gap-2 px-3 py-1.5 rounded-xl bg-sky-500/10 border border-sky-500/25 text-xs text-sky-300">
          <ShieldCheck className="w-4 h-4 text-sky-400 shrink-0" />
          <span>777000 已与系统巡检完全隔离 · 仅投递官方通知与安全验证码</span>
        </div>
      </div>

      {/* Feedback Banners */}
      {toast && (
        <div className="px-4 py-3 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-sm flex items-center gap-2">
          <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
          <span>{toast}</span>
        </div>
      )}
      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-sm flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* Main 2-Column Workspace */}
      <div className="grid grid-cols-1 xl:grid-cols-12 gap-6">
        {/* Step 1: Audience Selection & Live Preview */}
        <section className="xl:col-span-7 bg-slate-900/85 border border-slate-800 rounded-2xl p-5 space-y-5">
          <div className="flex items-center justify-between border-b border-slate-800/80 pb-3">
            <div className="flex items-center gap-2">
              <Filter className="w-4 h-4 text-sky-400" />
              <h3 className="text-sm font-semibold text-white">第一步 · 选择目标受众并实时预览</h3>
            </div>
            {hasPreviewed && (
              <span className="px-2.5 py-1 rounded-full text-xs font-semibold bg-sky-500/15 border border-sky-500/30 text-sky-300">
                实际发送 {effectiveSendCount} 人
              </span>
            )}
          </div>

          {/* 3 Audience Mode Selector Cards */}
          <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
            <button
              type="button"
              onClick={() => handleModeChange('all')}
              className={`p-3.5 rounded-xl border text-left transition cursor-pointer ${
                targetMode === 'all'
                  ? 'bg-sky-500/15 border-sky-500/45 text-white'
                  : 'bg-slate-950/60 border-slate-800 text-slate-400 hover:border-slate-700 hover:text-slate-200'
              }`}
            >
              <div className="flex items-center gap-2 text-sm font-semibold">
                <Users className="w-4 h-4 text-sky-400" />
                <span>全体活跃用户</span>
              </div>
              <p className="text-[11px] text-slate-400 mt-1 leading-relaxed">
                向全站正常状态成员发送（自动跳过封禁账号与系统号）
              </p>
            </button>

            <button
              type="button"
              onClick={() => handleModeChange('keyword')}
              className={`p-3.5 rounded-xl border text-left transition cursor-pointer ${
                targetMode === 'keyword'
                  ? 'bg-sky-500/15 border-sky-500/45 text-white'
                  : 'bg-slate-950/60 border-slate-800 text-slate-400 hover:border-slate-700 hover:text-slate-200'
              }`}
            >
              <div className="flex items-center gap-2 text-sm font-semibold">
                <Search className="w-4 h-4 text-amber-400" />
                <span>按关键词精准筛选</span>
              </div>
              <p className="text-[11px] text-slate-400 mt-1 leading-relaxed">
                支持客服备注（如「VIP客户」「重点跟进」）、昵称、手机号、用户名
              </p>
            </button>

            <button
              type="button"
              onClick={() => handleModeChange('uids')}
              className={`p-3.5 rounded-xl border text-left transition cursor-pointer ${
                targetMode === 'uids'
                  ? 'bg-sky-500/15 border-sky-500/45 text-white'
                  : 'bg-slate-950/60 border-slate-800 text-slate-400 hover:border-slate-700 hover:text-slate-200'
              }`}
            >
              <div className="flex items-center gap-2 text-sm font-semibold">
                <UserCheck className="w-4 h-4 text-emerald-400" />
                <span>手工勾选指定客户</span>
              </div>
              <p className="text-[11px] text-slate-400 mt-1 leading-relaxed">
                逐一检索并勾选特定客户账号（已选 {manualSelectedUids.length} 人）
              </p>
            </button>
          </div>

          {/* Mode-specific Controls */}
          {targetMode === 'keyword' && (
            <div className="bg-slate-950/70 border border-slate-800/90 rounded-xl p-4 space-y-3">
              <div className="flex flex-col sm:flex-row gap-2.5">
                <div className="relative flex-1">
                  <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
                  <input
                    type="text"
                    value={keyword}
                    onChange={(e) => {
                      setKeyword(e.target.value);
                      setHasPreviewed(false);
                    }}
                    onKeyDown={(e) => {
                      if (!isImeEvent(e) && e.key === 'Enter') {
                        e.preventDefault();
                        void runPreview();
                      }
                    }}
                    placeholder="输入筛选关键词（如：VIP客户、重点跟进、区域代理、手机号、用户名，多词用空格分隔）"
                    className="w-full pl-9 pr-3 py-2.5 bg-slate-900 border border-slate-700/90 rounded-xl text-sm text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
                  />
                </div>
                <button
                  type="button"
                  onClick={() => void runPreview()}
                  disabled={previewLoading}
                  className="px-4 py-2.5 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold inline-flex items-center justify-center gap-1.5 cursor-pointer disabled:opacity-50 shrink-0"
                >
                  <Sparkles className={`w-4 h-4 ${previewLoading ? 'animate-spin' : ''}`} />
                  {previewLoading ? '检索中...' : '预览受众名单'}
                </button>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-3 pt-1">
                <div className="flex flex-wrap items-center gap-4">
                  <label className="inline-flex items-center gap-2 text-xs text-slate-200 cursor-pointer select-none">
                    <input
                      type="checkbox"
                      checked={remarkOnly}
                      onChange={(e) => {
                        setRemarkOnly(e.target.checked);
                        setHasPreviewed(false);
                      }}
                      className="rounded border-slate-600 bg-slate-900 text-sky-500 focus:ring-sky-500"
                    />
                    <span>仅匹配客服/管理员备注栏</span>
                  </label>

                  <label className="inline-flex items-center gap-2 text-xs text-slate-400 cursor-pointer select-none">
                    <input
                      type="checkbox"
                      checked={includeMemberRemarks}
                      onChange={(e) => {
                        setIncludeMemberRemarks(e.target.checked);
                        setHasPreviewed(false);
                      }}
                      className="rounded border-slate-600 bg-slate-900 text-sky-500 focus:ring-sky-500"
                    />
                    <span>包含普通成员备注</span>
                  </label>
                </div>

                <div className="flex items-center gap-1.5 text-[11px] text-slate-500">
                  <span>常用标签示例：</span>
                  {['VIP客户', '重点跟进'].map((sample) => (
                    <button
                      key={sample}
                      type="button"
                      onClick={() => {
                        setKeyword(sample);
                        setHasPreviewed(false);
                      }}
                      className="px-2 py-0.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                    >
                      {sample}
                    </button>
                  ))}
                </div>
              </div>
            </div>
          )}

          {targetMode === 'all' && (
            <div className="bg-slate-950/70 border border-slate-800/90 rounded-xl p-4 flex flex-wrap items-center justify-between gap-3">
              <div className="text-xs text-slate-300 leading-relaxed">
                将向系统内所有<strong className="text-white">正常活跃用户</strong>发送官方通知（自动过滤封禁/禁用账号及系统通知号 777000）。
              </div>
              <button
                type="button"
                onClick={() => void runPreview()}
                disabled={previewLoading}
                className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
              >
                <Users className="w-3.5 h-3.5" />
                {previewLoading ? '统计中...' : '预览受众名单'}
              </button>
            </div>
          )}

          {targetMode === 'uids' && (
            <div className="bg-slate-950/70 border border-slate-800/90 rounded-xl p-4 space-y-3">
              <div className="flex gap-2">
                <div className="relative flex-1">
                  <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
                  <input
                    type="text"
                    value={manualSearch}
                    onChange={(e) => setManualSearch(e.target.value)}
                    onKeyDown={(e) => {
                      if (!isImeEvent(e) && e.key === 'Enter') {
                        e.preventDefault();
                        void searchManualUsers(manualSearch);
                      }
                    }}
                    placeholder="搜索客户昵称、用户名、手机号或客服备注，勾选加入发送名单..."
                    className="w-full pl-9 pr-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-xs text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
                  />
                </div>
                <button
                  type="button"
                  onClick={() => void searchManualUsers(manualSearch)}
                  disabled={searchingManual}
                  className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium cursor-pointer disabled:opacity-50"
                >
                  {searchingManual ? '搜索中...' : '搜索客户'}
                </button>
                <button
                  type="button"
                  onClick={() => void runPreview()}
                  disabled={previewLoading || manualSelectedUids.length === 0}
                  className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold cursor-pointer disabled:opacity-50"
                >
                  预览受众名单 ({manualSelectedUids.length})
                </button>
              </div>

              {manualSelectedUids.length > 0 && (
                <div className="flex flex-wrap gap-1.5">
                  {Object.values(manualSelectedMap).map((u) => (
                    <span
                      key={u.uid}
                      className="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-full bg-sky-500/15 border border-sky-500/35 text-xs text-sky-200"
                    >
                      <span>{u.nickname || u.username || u.uid}</span>
                      <button
                        type="button"
                        onClick={() => {
                          setManualSelectedMap((prev) => {
                            const next = { ...prev };
                            delete next[u.uid];
                            return next;
                          });
                          setHasPreviewed(false);
                        }}
                        className="hover:text-white cursor-pointer"
                        aria-label="移除"
                      >
                        <X className="w-3 h-3" />
                      </button>
                    </span>
                  ))}
                </div>
              )}

              <div className="max-h-56 overflow-y-auto divide-y divide-slate-800/80 border border-slate-800 rounded-xl bg-slate-900/60">
                {manualCandidates.length === 0 ? (
                  <div className="p-4 text-center text-xs text-slate-500">
                    {searchingManual ? '正在检索客户...' : '暂无匹配客户，请更换关键词搜索'}
                  </div>
                ) : (
                  manualCandidates.map((u) => {
                    const checked = Boolean(manualSelectedMap[u.uid]);
                    const remarks = collectRemarks(u);
                    return (
                      <div
                        key={u.uid}
                        onClick={() => toggleManualPick(u)}
                        className={`px-3 py-2.5 flex items-center justify-between gap-3 cursor-pointer transition ${
                          checked ? 'bg-sky-500/10' : 'hover:bg-slate-800/50'
                        }`}
                      >
                        <div className="flex items-center gap-2.5 min-w-0">
                          {checked ? (
                            <CheckSquare className="w-4 h-4 text-sky-400 shrink-0" />
                          ) : (
                            <Square className="w-4 h-4 text-slate-600 shrink-0" />
                          )}
                          <div className="min-w-0">
                            <div className="text-xs font-semibold text-white truncate">
                              {u.nickname || u.username}
                              {u.username && (
                                <span className="text-slate-500 font-normal ml-1.5">@{u.username}</span>
                              )}
                            </div>
                            {remarks.length > 0 && (
                              <div className="text-[11px] text-amber-300/90 truncate mt-0.5">
                                {remarks.join(' · ')}
                              </div>
                            )}
                          </div>
                        </div>
                        <span className="text-[11px] text-slate-400 font-mono shrink-0">{u.phone || '-'}</span>
                      </div>
                    );
                  })
                )}
              </div>
            </div>
          )}

          {/* Live Audience Preview Results Table */}
          <div className="space-y-2.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="text-xs font-semibold text-slate-300 flex items-center gap-2">
                <span>精准受众预览名单</span>
                {hasPreviewed && (
                  <span className="text-slate-400 font-normal">
                    共命中 <strong className="text-sky-300">{previewTotal}</strong> 位客户
                    {excludeAll ? (
                      includedOverrideUids.size > 0 ? (
                        <>
                          {' '}· <strong className="text-amber-300">已排除其余全部 · 仅发已勾选 {includedOverrideUids.size} 位</strong>
                        </>
                      ) : (
                        <>
                          {' '}· <strong className="text-amber-300">已全部排除（0 人待发）</strong>
                        </>
                      )
                    ) : excludedUids.size > 0 && (
                      <>
                        {' '}· 已手工排除 <strong className="text-amber-300">{excludedUids.size}</strong> 位
                      </>
                    )}
                    {previewTotal > previewRecipients.length && (
                      <span className="text-slate-500">（下方展示前 {previewRecipients.length} 位）</span>
                    )}
                  </span>
                )}
              </div>
              {hasPreviewed && previewRecipients.length > 0 && (
                <div className="flex items-center gap-3">
                  <button
                    type="button"
                    onClick={toggleAllPreviewRows}
                    className="text-xs text-sky-400 hover:text-sky-300 cursor-pointer"
                  >
                    {excludeAll
                      ? includedOverrideUids.size >= previewRecipients.length
                        ? `取消本页 ${previewRecipients.length} 人`
                        : previewTotal > previewRecipients.length
                          ? `仅勾选本页 ${previewRecipients.length} 人`
                          : '恢复全选'
                      : excludedUids.size >= previewRecipients.length
                        ? previewTotal > previewRecipients.length
                          ? `恢复本页 ${previewRecipients.length} 人`
                          : '恢复全选'
                        : previewTotal > previewRecipients.length
                          ? `取消本页 ${previewRecipients.length} 人`
                          : '全部取消勾选'}
                  </button>
                  {previewTotal > previewRecipients.length && (
                    <button
                      type="button"
                      onClick={toggleExcludeAllMatched}
                      className="text-xs text-amber-400 hover:text-amber-300 cursor-pointer"
                    >
                      {excludeAll ? '恢复全部受众' : `取消全部 ${previewTotal} 人`}
                    </button>
                  )}
                </div>
              )}
            </div>

            <div className="border border-slate-800 rounded-xl overflow-hidden bg-slate-950/60">
              {!hasPreviewed ? (
                <div className="py-10 px-4 text-center text-xs text-slate-500">
                  点击上方「预览受众名单」即可实时核对命中总人数、客服备注高亮及逐行排除名单
                </div>
              ) : previewRecipients.length === 0 ? (
                <div className="py-10 px-4 text-center text-xs text-amber-300/90">
                  未匹配到符合条件的客户，请尝试缩短关键词或取消勾选「仅匹配客服/管理员备注栏」
                </div>
              ) : (
                <div className="max-h-80 overflow-auto">
                  <table className="w-full text-left text-xs min-w-[520px]">
                    <thead className="bg-slate-900/90 text-slate-400 sticky top-0 z-10 border-b border-slate-800">
                      <tr>
                        <th className="py-2.5 px-3 w-10 text-center">发送</th>
                        <th className="py-2.5 px-3">客户信息</th>
                        <th className="py-2.5 px-3">客服 / 管理员备注（命中高亮）</th>
                        <th className="py-2.5 px-3 whitespace-nowrap">手机号</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-slate-800/70">
                      {previewRecipients.map((r) => {
                        const isExcluded = excludeAll
                          ? !includedOverrideUids.has(r.uid)
                          : excludedUids.has(r.uid);
                        const remarks = collectRemarks(r);
                        return (
                          <tr
                            key={r.uid}
                            onClick={() => toggleExcludeUid(r.uid)}
                            className={`cursor-pointer transition ${
                              isExcluded ? 'opacity-45 bg-slate-950/40' : 'hover:bg-slate-900/60'
                            }`}
                          >
                            <td className="py-2.5 px-3 text-center">
                              {isExcluded ? (
                                <Square className="w-4 h-4 text-slate-600 mx-auto" />
                              ) : (
                                <CheckSquare className="w-4 h-4 text-sky-400 mx-auto" />
                              )}
                            </td>
                            <td className="py-2.5 px-3">
                              <div className="font-semibold text-slate-100">
                                {renderHighlightedText(r.nickname || r.username || r.uid, highlightKeywords)}
                              </div>
                              <div className="text-[11px] text-slate-500">
                                {r.username ? `@${r.username}` : r.uid}
                                {r.role && r.role !== 'member' && (
                                  <span className="ml-1.5 px-1.5 py-0.5 rounded bg-indigo-500/20 text-indigo-300 text-[10px]">
                                    {r.role}
                                  </span>
                                )}
                              </div>
                            </td>
                            <td className="py-2.5 px-3">
                              {remarks.length > 0 ? (
                                <div className="flex flex-wrap gap-1.5">
                                  {remarks.map((rm, idx) => (
                                    <span
                                      key={idx}
                                      className="inline-block px-2 py-0.5 rounded-lg bg-amber-500/10 border border-amber-500/25 text-amber-200 text-[11px]"
                                    >
                                      {renderHighlightedText(rm, highlightKeywords)}
                                    </span>
                                  ))}
                                </div>
                              ) : (
                                <span className="text-slate-600">-</span>
                              )}
                            </td>
                            <td className="py-2.5 px-3 font-mono text-slate-400 whitespace-nowrap">
                              {r.phone ? renderHighlightedText(r.phone, highlightKeywords) : '-'}
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          </div>
        </section>

        {/* Step 2: Compose & Dispatch */}
        <section className="xl:col-span-5 bg-slate-900/85 border border-slate-800 rounded-2xl p-5 flex flex-col justify-between space-y-5">
          <div className="space-y-4">
            <div className="flex items-center gap-2 border-b border-slate-800/80 pb-3">
              <Megaphone className="w-4 h-4 text-sky-400" />
              <h3 className="text-sm font-semibold text-white">第二步 · 编辑官方通知内容并投递</h3>
            </div>

            <div>
              <label className="block text-xs font-medium text-slate-300 mb-1.5">通知标题</label>
              <input
                type="text"
                maxLength={80}
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                placeholder="例如：重要服务升级通知 / VIP 客户专属活动通知"
                className="w-full px-3.5 py-2.5 bg-slate-950 border border-slate-800 rounded-xl text-sm text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
              />
            </div>

            <div>
              <div className="flex items-center justify-between mb-1.5">
                <label className="text-xs font-medium text-slate-300">通知正文</label>
                <span className="text-[11px] text-slate-500">{body.length} / 2000 字</span>
              </div>
              <textarea
                rows={6}
                maxLength={2000}
                value={body}
                onChange={(e) => setBody(e.target.value)}
                placeholder="请输入面向客户展示的官方服务通知正文，支持分段换行..."
                className="w-full px-3.5 py-2.5 bg-slate-950 border border-slate-800 rounded-xl text-sm text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500 leading-relaxed resize-y"
              />
            </div>

            {/* Strong Top Banner Toggle */}
            <div className="p-3.5 rounded-xl bg-slate-950/80 border border-slate-800 flex items-center justify-between gap-3">
              <div>
                <div className="text-xs font-semibold text-white">同时弹出顶部强提醒横幅</div>
                <p className="text-[11px] text-slate-400 mt-0.5">
                  开启后，在线客户端除了在 777000 收到消息外，界面顶部还会即时弹出醒目强提醒横幅
                </p>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={showBanner}
                onClick={() => setShowBanner((v) => !v)}
                className={`relative inline-flex h-6 w-11 shrink-0 rounded-full transition-colors cursor-pointer ${
                  showBanner ? 'bg-sky-500' : 'bg-slate-700'
                }`}
              >
                <span
                  className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform mt-1 ${
                    showBanner ? 'translate-x-6' : 'translate-x-1'
                  }`}
                />
              </button>
            </div>

            {/* Live 777000 Message Preview Card */}
            {(title.trim() || body.trim()) && (
              <div className="p-3.5 rounded-xl bg-[#0d1726] border border-sky-500/25 space-y-1.5">
                <div className="flex items-center justify-between text-[11px]">
                  <span className="inline-flex items-center gap-1.5 font-semibold text-sky-300">
                    <span className="w-2 h-2 rounded-full bg-sky-400" />
                    发电报 服务通知（777000 蓝标预览）
                  </span>
                  {showBanner && (
                    <span className="px-1.5 py-0.5 rounded bg-amber-500/20 text-amber-300 text-[10px]">
                      含顶部强提醒横幅
                    </span>
                  )}
                </div>
                {title.trim() && <div className="text-xs font-bold text-white">{title.trim()}</div>}
                {body.trim() && (
                  <div className="text-xs text-slate-300 whitespace-pre-wrap leading-relaxed max-h-28 overflow-y-auto">
                    {body.trim()}
                  </div>
                )}
              </div>
            )}
          </div>

          <div className="pt-2 border-t border-slate-800/80 flex flex-wrap items-center justify-between gap-3">
            <div className="text-xs text-slate-400">
              {hasPreviewed ? (
                <span>
                  待发送受众：<strong className="text-sky-300">{effectiveSendCount} 位客户</strong>
                </span>
              ) : (
                <span>点击发送前将自动校验受众名单并弹出二次确认</span>
              )}
            </div>
            <button
              type="button"
              onClick={() => void openConfirmModal()}
              disabled={sending || previewLoading}
              className="px-5 py-2.5 rounded-xl bg-gradient-to-r from-sky-600 to-blue-600 hover:from-sky-500 hover:to-blue-500 text-white text-sm font-semibold inline-flex items-center gap-2 shadow-lg shadow-sky-900/30 cursor-pointer disabled:opacity-50"
            >
              <Send className="w-4 h-4" />
              发送官方通知
            </button>
          </div>
        </section>
      </div>

      {/* Bottom: Historical Official Notification Records */}
      <section className="bg-slate-900/85 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3">
          <div className="flex items-center gap-2">
            <Clock className="w-4 h-4 text-sky-400" />
            <h3 className="text-sm font-semibold text-white">历史官方通知记录</h3>
            <span className="text-xs text-slate-500">（共 {history.length} 条）</span>
          </div>
          <button
            type="button"
            onClick={() => void loadHistory()}
            disabled={loadingHistory}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loadingHistory ? 'animate-spin' : ''}`} />
            刷新记录
          </button>
        </div>

        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs">
            <thead className="bg-slate-950/80 text-slate-400 border-b border-slate-800">
              <tr>
                <th className="py-2.5 px-3 whitespace-nowrap">发送时间</th>
                <th className="py-2.5 px-3 whitespace-nowrap">发送人</th>
                <th className="py-2.5 px-3 whitespace-nowrap">筛选方式 / 关键词</th>
                <th className="py-2.5 px-3 whitespace-nowrap">受众 / 成功数</th>
                <th className="py-2.5 px-3">通知标题与正文</th>
                <th className="py-2.5 px-3 text-right whitespace-nowrap">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {loadingHistory ? (
                <tr>
                  <td colSpan={6} className="py-8 text-center text-slate-500">
                    正在加载历史通知记录...
                  </td>
                </tr>
              ) : history.length === 0 ? (
                <tr>
                  <td colSpan={6} className="py-8 text-center text-slate-500">
                    暂无历史官方通知发送记录
                  </td>
                </tr>
              ) : (
                history.map((item) => (
                  <tr key={item.id} className="hover:bg-slate-800/35">
                    <td className="py-3 px-3 font-mono text-slate-400 whitespace-nowrap">
                      {formatDateTime(item.created_at)}
                    </td>
                    <td className="py-3 px-3 text-slate-200 whitespace-nowrap">
                      {item.admin_username ? `@${item.admin_username}` : item.admin_uid || '管理员'}
                    </td>
                    <td className="py-3 px-3 whitespace-nowrap">
                      <div className="flex items-center gap-1.5 flex-wrap">
                        <span className="px-2 py-0.5 rounded-lg bg-slate-800 text-slate-200 text-[11px]">
                          {modeLabel(item.target_mode)}
                        </span>
                        {item.keyword && (
                          <span className="px-2 py-0.5 rounded-lg bg-amber-500/15 border border-amber-500/30 text-amber-200 text-[11px]">
                            {item.keyword}
                          </span>
                        )}
                        {item.remark_only && (
                          <span className="px-1.5 py-0.5 rounded bg-sky-500/15 text-sky-300 text-[10px]">
                            仅备注
                          </span>
                        )}
                      </div>
                    </td>
                    <td className="py-3 px-3 font-mono whitespace-nowrap">
                      <span className="text-slate-300">{item.matched_count}</span>
                      <span className="text-slate-600 mx-1">/</span>
                      <span className="text-emerald-400 font-semibold">{item.sent_count}</span>
                      {item.failed_count > 0 && (
                        <span className="ml-1.5 text-rose-400">({item.failed_count} 失败)</span>
                      )}
                    </td>
                    <td className="py-3 px-3 max-w-md">
                      <div className="font-semibold text-white truncate flex items-center gap-1.5">
                        <span className="truncate">{item.title || '官方服务通知'}</span>
                        {item.show_banner && (
                          <span className="px-1.5 py-0.5 rounded bg-amber-500/15 text-amber-300 text-[10px] shrink-0">
                            横幅
                          </span>
                        )}
                      </div>
                      <div className="text-slate-400 truncate mt-0.5" title={item.body}>
                        {item.body}
                      </div>
                    </td>
                    <td className="py-3 px-3 text-right whitespace-nowrap">
                      <button
                        type="button"
                        onClick={() => reuseTemplate(item)}
                        className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-sky-600/30 hover:text-sky-200 text-slate-300 text-[11px] font-medium inline-flex items-center gap-1 cursor-pointer"
                      >
                        <Copy className="w-3 h-3" />
                        一键复用模板
                      </button>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>

      {/* Secondary Confirmation Modal */}
      {confirmOpen && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-lg bg-[#111318] border border-slate-700/90 rounded-2xl p-6 space-y-4 shadow-2xl">
            <div className="flex items-center justify-between">
              <h3 className="text-base font-bold text-white flex items-center gap-2">
                <BellRing className="w-5 h-5 text-sky-400" />
                二次确认 · 发送官方服务通知
              </h3>
              <button
                type="button"
                onClick={() => setConfirmOpen(false)}
                className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="bg-slate-900/90 border border-slate-800 rounded-xl p-4 space-y-2 text-xs">
              <div className="flex justify-between">
                <span className="text-slate-400">投递通道</span>
                <span className="text-sky-300 font-semibold">蓝标「发电报 服务通知 (777000)」</span>
              </div>
              <div className="flex justify-between">
                <span className="text-slate-400">筛选方式</span>
                <span className="text-white">
                  {excludeAll && includedOverrideUids.size > 0
                    ? `手动反选指定客户（排除其余全部匹配）`
                    : `${modeLabel(targetMode)}${targetMode === 'keyword' && keyword.trim() ? `（关键词：${keyword.trim()}）` : ''}`}
                </span>
              </div>
              <div className="flex justify-between">
                <span className="text-slate-400">精确送达人数</span>
                <span className="text-emerald-400 font-bold text-sm">{effectiveSendCount} 位客户</span>
              </div>
              <div className="flex justify-between">
                <span className="text-slate-400">顶部强提醒横幅</span>
                <span className={showBanner ? 'text-amber-300 font-medium' : 'text-slate-400'}>
                  {showBanner ? '开启（在线端顶部弹出横幅）' : '关闭（仅静默送达 777000 会话）'}
                </span>
              </div>
            </div>

            <div className="bg-slate-950 border border-slate-800 rounded-xl p-3.5 space-y-1">
              <div className="text-xs font-bold text-white">{title.trim()}</div>
              <div className="text-xs text-slate-300 whitespace-pre-wrap max-h-40 overflow-y-auto leading-relaxed">
                {body.trim()}
              </div>
            </div>

            <div className="flex items-center justify-end gap-2.5 pt-2">
              <button
                type="button"
                onClick={() => setConfirmOpen(false)}
                disabled={sending}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium cursor-pointer disabled:opacity-50"
              >
                返回修改
              </button>
              <button
                type="button"
                onClick={() => void handleConfirmSend()}
                disabled={sending}
                className="px-5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
              >
                <Send className="w-3.5 h-3.5" />
                {sending ? '正在投递...' : `确认发送给 ${effectiveSendCount} 位客户`}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
