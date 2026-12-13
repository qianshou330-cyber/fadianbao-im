import React, { useEffect, useRef, useState } from 'react';
import {
  Flag,
  CheckCircle2,
  Trash2,
  Ban,
  ShieldX,
  RefreshCw,
  Clock,
  MessageSquareWarning,
  UserX,
  AlertCircle,
  AlertTriangle,
} from 'lucide-react';
import { AdminApiClient, ModerationReport } from '../api';

type StatusFilter = 'pending' | 'resolved' | 'dismissed' | 'all';
type ResolveAction = 'dismiss' | 'delete_message' | 'ban_user' | 'delete_and_ban';

const REASON_LABELS: Record<string, string> = {
  spam: '垃圾广告',
  scam: '诈骗欺诈',
  violence: '暴力威胁',
  pornography: '色情低俗',
  childAbuse: '未成年人不当内容',
  copyright: '侵权抄袭',
  illegalDrugs: '违禁物品',
  personalDetails: '隐私泄露',
  other: '其他违规',
};

const RESOLUTION_LABELS: Record<string, string> = {
  dismiss: '已驳回忽略',
  delete_message: '已删除违规消息',
  ban_user: '已封禁账号并踢下线',
  delete_and_ban: '已删消息并封禁账号',
};

const ACTION_CONFIRM_META: Record<
  Exclude<ResolveAction, 'dismiss'>,
  { title: string; confirmLabel: string; desc: (rep: ModerationReport) => string; danger: boolean }
> = {
  delete_message: {
    title: '确认全端删除违规消息',
    confirmLabel: '确认删消息',
    desc: (rep) =>
      `将立即在全端撤回/删除消息 #${(rep.message_id || '').slice(0, 12)}（对象：${rep.target_name || rep.target_uid || rep.channel_id || '—'}），操作不可撤销。`,
    danger: false,
  },
  ban_user: {
    title: '确认封禁账号并强制踢下线',
    confirmLabel: '确认封禁',
    desc: (rep) =>
      `将立即封禁账号「${rep.target_name || rep.target_uid || '—'}」并踢出其所有在线设备会话，是否继续？`,
    danger: true,
  },
  delete_and_ban: {
    title: '确认删除违规消息并封禁账号',
    confirmLabel: '确认删消息并封禁',
    desc: (rep) =>
      `将同时全端删除涉事消息 #${(rep.message_id || '').slice(0, 12)}，并立即封禁账号「${rep.target_name || rep.target_uid || '—'}」且强制踢下线，是否继续？`,
    danger: true,
  },
};

export default function ReportsPage({ client }: { client: AdminApiClient }) {
  const [status, setStatus] = useState<StatusFilter>('pending');
  const [reports, setReports] = useState<ModerationReport[]>([]);
  const [loading, setLoading] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [toast, setToast] = useState('');
  const [errorMsg, setErrorMsg] = useState('');
  const [confirmTarget, setConfirmTarget] = useState<{
    rep: ModerationReport;
    action: Exclude<ResolveAction, 'dismiss'>;
  } | null>(null);
  const toastTimerRef = useRef<number | null>(null);

  const showToast = (msg: string) => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast(msg);
    setErrorMsg('');
    toastTimerRef.current = window.setTimeout(() => {
      setToast('');
      toastTimerRef.current = null;
    }, 3500);
  };

  useEffect(() => () => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
  }, []);

  const load = async (nextStatus: StatusFilter = status) => {
    setLoading(true);
    setErrorMsg('');
    try {
      const res = await client.listReports(nextStatus);
      setReports(res.reports || []);
    } catch (err) {
      setErrorMsg(`加载失败：${err instanceof Error ? err.message : '未知错误'}`);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load(status);
  }, [client, status]);

  const handleResolve = async (rep: ModerationReport, action: ResolveAction) => {
    setBusyId(rep.report_id);
    setErrorMsg('');
    try {
      await client.resolveReport(rep.report_id, action, `管理员处置: ${RESOLUTION_LABELS[action] || action}`);
      setConfirmTarget(null);
      showToast(`举报 ${rep.report_id} ${RESOLUTION_LABELS[action] || '已处置'}`);
      await load(status);
    } catch (err) {
      setConfirmTarget(null);
      setErrorMsg(`处置失败：${err instanceof Error ? err.message : '未知错误'}`);
    } finally {
      setBusyId(null);
    }
  };

  const statusTabs: { key: StatusFilter; label: string }[] = [
    { key: 'pending', label: '待审核' },
    { key: 'resolved', label: '已处置' },
    { key: 'dismissed', label: '已忽略' },
    { key: 'all', label: '全部记录' },
  ];

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <Flag className="w-5 h-5 text-rose-400" />
            <h2 className="text-xl font-bold text-white">用户举报审核中心</h2>
          </div>
          <p className="text-sm text-slate-400 mt-1">
            实时接收客户端右键举报的消息、群组与账号，支持一键全端撤回违规消息、封禁并强制踢出在线会话。
          </p>
        </div>

        <button
          onClick={() => void load(status)}
          disabled={loading}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer"
        >
          <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
          刷新队列
        </button>
      </div>

      {errorMsg && (
        <div className="flex items-center gap-2 px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-sm">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {toast && (
        <div className="flex items-center gap-2 px-4 py-3 rounded-xl bg-sky-500/15 border border-sky-500/30 text-sky-200 text-sm">
          <CheckCircle2 className="w-4 h-4 text-sky-400 shrink-0" />
          <span>{toast}</span>
        </div>
      )}

      {/* Filter Bar */}
      <div className="flex flex-wrap items-center gap-2">
        {statusTabs.map((t) => (
          <button
            key={t.key}
            data-report-filter={t.key}
            onClick={() => setStatus(t.key)}
            className={`px-3.5 py-2 rounded-xl text-xs font-medium transition cursor-pointer ${
              status === t.key
                ? 'bg-sky-500/20 text-sky-300 border border-sky-500/40'
                : 'bg-slate-900 text-slate-400 border border-slate-800 hover:text-slate-200'
            }`}
          >
            {t.label}
          </button>
        ))}
        <span className="ml-auto text-xs text-slate-500">当前列表共 {reports.length} 条</span>
      </div>

      {/* Report Cards */}
      {reports.length === 0 ? (
        <div className="bg-slate-900/70 border border-slate-800 rounded-2xl p-12 text-center">
          <CheckCircle2 className="w-10 h-10 text-emerald-500/70 mx-auto mb-3" />
          <div className="text-sm font-medium text-slate-300">
            {status === 'pending' ? '当前暂无待审核举报' : '该分类下暂无举报记录'}
          </div>
          <p className="text-xs text-slate-500 mt-1">
            用户在聊天端右键消息或会话提交举报后，记录会实时进入此队列。
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {reports.map((rep) => {
            const busy = busyId === rep.report_id;
            const isPending = rep.status === 'pending';
            return (
              <div
                key={rep.report_id}
                data-report-id={rep.report_id}
                className="bg-slate-900/85 border border-slate-800 rounded-2xl p-5 space-y-3"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <span
                      className={`px-2.5 py-0.5 rounded-full text-[11px] font-semibold ${
                        isPending
                          ? 'bg-rose-500/20 text-rose-300 border border-rose-500/30'
                          : rep.status === 'resolved'
                            ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                            : 'bg-slate-800 text-slate-400 border border-slate-700'
                      }`}
                    >
                      {isPending ? '待审核' : rep.status === 'resolved' ? '已处置' : '已忽略'}
                    </span>
                    <span className="px-2.5 py-0.5 rounded-full text-[11px] bg-amber-500/15 text-amber-300 border border-amber-500/25">
                      {REASON_LABELS[rep.reason] || rep.reason}
                    </span>
                    <code className="text-[11px] text-slate-500">{rep.report_id}</code>
                  </div>

                  <div className="text-xs text-slate-500 flex items-center gap-1.5">
                    <Clock className="w-3.5 h-3.5" />
                    <span>{new Date(rep.created_at).toLocaleString('zh-CN')}</span>
                  </div>
                </div>

                <div className="grid grid-cols-1 md:grid-cols-3 gap-3 text-xs bg-slate-950/70 border border-slate-800/80 rounded-xl p-3">
                  <div>
                    <span className="text-slate-500">举报人：</span>
                    <span className="text-slate-200 font-medium">{rep.reporter_name || rep.reporter_uid}</span>
                  </div>
                  <div>
                    <span className="text-slate-500">被举报对象：</span>
                    <span className="text-rose-300 font-medium">
                      {rep.target_name || rep.target_uid || rep.channel_id || '—'}
                    </span>
                  </div>
                  <div>
                    <span className="text-slate-500">关联会话 / 消息：</span>
                    <code className="text-slate-300">
                      {rep.channel_id || '—'}
                      {rep.message_id ? ` / #${rep.message_id.slice(0, 12)}` : ''}
                    </code>
                  </div>
                </div>

                {(rep.message_snippet || rep.comment) && (
                  <div className="space-y-1.5 text-xs">
                    {rep.message_snippet && (
                      <div className="flex items-start gap-2 bg-rose-500/5 border border-rose-500/20 rounded-xl p-3 text-slate-200">
                        <MessageSquareWarning className="w-4 h-4 text-rose-400 shrink-0 mt-0.5" />
                        <div className="min-w-0">
                          <div className="text-[11px] text-rose-300/80 mb-0.5">涉事消息快照</div>
                          <div className="break-words">{rep.message_snippet}</div>
                        </div>
                      </div>
                    )}
                    {rep.comment && (
                      <div className="text-slate-400 px-1">
                        <span className="text-slate-500">举报说明：</span>
                        {rep.comment}
                      </div>
                    )}
                  </div>
                )}

                {isPending ? (
                  <div className="flex flex-wrap items-center gap-2 pt-1">
                    {rep.message_id && (
                      <button
                        disabled={busy}
                        onClick={() => setConfirmTarget({ rep, action: 'delete_message' })}
                        className="px-3 py-1.5 rounded-lg bg-amber-500/15 hover:bg-amber-500/25 border border-amber-500/30 text-amber-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                        全端删消息
                      </button>
                    )}
                    {rep.target_uid && (
                      <button
                        disabled={busy}
                        onClick={() => setConfirmTarget({ rep, action: 'ban_user' })}
                        className="px-3 py-1.5 rounded-lg bg-rose-500/15 hover:bg-rose-500/25 border border-rose-500/30 text-rose-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                      >
                        <Ban className="w-3.5 h-3.5" />
                        封禁并踢下线
                      </button>
                    )}
                    {rep.message_id && rep.target_uid && (
                      <button
                        disabled={busy}
                        onClick={() => setConfirmTarget({ rep, action: 'delete_and_ban' })}
                        className="px-3 py-1.5 rounded-lg bg-rose-600 hover:bg-rose-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                      >
                        <UserX className="w-3.5 h-3.5" />
                        删消息并封禁
                      </button>
                    )}
                    <button
                      disabled={busy}
                      onClick={() => void handleResolve(rep, 'dismiss')}
                      className="px-3 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer ml-auto disabled:opacity-50"
                    >
                      <ShieldX className="w-3.5 h-3.5" />
                      驳回忽略
                    </button>
                  </div>
                ) : (
                  <div className="text-xs text-slate-400 pt-1 border-t border-slate-800/80 flex items-center justify-between">
                    <span>
                      处置结果：<strong className="text-slate-200">{RESOLUTION_LABELS[rep.resolution || ''] || rep.resolution || '已完成'}</strong>
                    </span>
                    {rep.resolved_at && (
                      <span className="text-slate-500">
                        处理时间：{new Date(rep.resolved_at).toLocaleString('zh-CN')}
                      </span>
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {/* Destructive Report Action Confirmation Modal */}
      {confirmTarget && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-md bg-[#111318] border border-slate-800 rounded-2xl p-5 space-y-4 shadow-2xl">
            <div className="flex items-center gap-2 text-rose-400 font-semibold text-sm">
              <AlertTriangle className="w-4 h-4 shrink-0" />
              {ACTION_CONFIRM_META[confirmTarget.action].title}
            </div>
            <p className="text-sm text-slate-300 leading-relaxed">
              {ACTION_CONFIRM_META[confirmTarget.action].desc(confirmTarget.rep)}
            </p>
            {confirmTarget.rep.message_snippet && (
              <div className="px-3 py-2 rounded-xl bg-slate-950 border border-slate-800 text-xs text-slate-400 break-words">
                涉事快照：{confirmTarget.rep.message_snippet}
              </div>
            )}
            <div className="flex justify-end gap-2.5">
              <button
                type="button"
                disabled={busyId === confirmTarget.rep.report_id}
                onClick={() => setConfirmTarget(null)}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer disabled:opacity-50"
              >
                取消
              </button>
              <button
                type="button"
                disabled={busyId === confirmTarget.rep.report_id}
                onClick={() => void handleResolve(confirmTarget.rep, confirmTarget.action)}
                className={`px-4 py-2 rounded-xl text-white text-sm font-semibold cursor-pointer disabled:opacity-50 ${
                  ACTION_CONFIRM_META[confirmTarget.action].danger
                    ? 'bg-rose-600 hover:bg-rose-500'
                    : 'bg-amber-600 hover:bg-amber-500'
                }`}
              >
                {busyId === confirmTarget.rep.report_id
                  ? '执行中…'
                  : ACTION_CONFIRM_META[confirmTarget.action].confirmLabel}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
