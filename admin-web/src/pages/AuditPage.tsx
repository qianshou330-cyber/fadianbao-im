import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  ShieldAlert,
  Search,
  Download,
  RefreshCw,
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  ScrollText,
  MessageSquare,
  X,
  Film,
  Image as ImageIcon,
  FileText,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminAuditLog,
  AdminGroup,
  AuditMessage,
} from '../api';
import { isImeEvent } from '../ime';
import AuthorizedMedia, { AuthorizedDownloadButton } from '../components/AuthorizedMedia';

type AuditTab = 'recalled' | 'admin_logs' | 'all';

const PAGE_SIZE = 30;

const MSG_TYPE_LABELS: Record<string, string> = {
  '1': '[文本]',
  text: '[文本]',
  '2': '[图片]',
  image: '[图片]',
  photo: '[图片]',
  '3': '[文件]',
  file: '[文件]',
  document: '[文件]',
  '4': '[语音]',
  voice: '[语音]',
  audio: '[音频]',
  '5': '[投票]',
  poll: '[投票]',
  '6': '[合并转发]',
  merged_forward: '[合并转发]',
  forward: '[合并转发]',
  '7': '[贴纸]',
  sticker: '[贴纸]',
  '8': '[相册]',
  album: '[相册]',
  '9': '[视频]',
  video: '[视频]',
  video_note: '[视频消息]',
  gif: '[动图 GIF]',
  '10': '[通话记录]',
  call: '[通话记录]',
  '11': '[待办清单]',
  todo: '[待办清单]',
  checklist: '[待办清单]',
  '12': '[骰子]',
  dice: '[骰子]',
  location: '[位置]',
  system: '[系统消息]',
  contact: '[名片]',
};

const AUDIT_ACTION_LABELS: Record<string, string> = {
  update_settings: '修改系统策略/开关',
  delete_story: '强制下架动态',
  create_user: '创建账号',
  update_user: '更新用户资料',
  delete_user: '永久删除账号',
  kick_user: '强制踢下线',
  batch_freeze: '批量冻结账号',
  batch_unfreeze: '批量解冻账号',
  batch_mute: '批量禁言',
  batch_unmute: '批量解禁',
  batch_kick: '批量强制下线',
  batch_clear_history: '批量清空记录',
  batch_lock_username: '批量锁名',
  batch_unlock_username: '批量解锁改名',
  export_users: '导出用户名单',
  update_group: '修改群组配置',
  delete_group: '解散群组/频道',
  remove_group_member: '移出群成员',
  send_announcement: '下发系统公告',
  send_official_notification: '发送 777000 通知',
  upsert_public_sticker_pack: '发布公共贴纸包',
  delete_sticker_pack: '删除公共贴纸包',
  upload_login_logo: '上传登录动态 Logo',
  reset_login_logo: '重置登录 Logo',
  publish_release: '发布客户端版本',
  create_mini_app: '创建小程序',
  update_mini_app: '修改小程序',
  delete_mini_app: '删除小程序',
  'report.delete_message': '举报处置·删消息',
  'report.ban_user': '举报处置·封禁',
  'report.delete_and_ban': '举报处置·删并封',
  'report.dismiss': '举报处置·驳回',
};

const AUDIT_ACTION_FILTER_OPTIONS: { value: string; label: string }[] = [
  { value: '', label: '全部操作动作' },
  { value: 'update_settings', label: '修改系统策略/开关 (update_settings)' },
  { value: 'delete_story', label: '强制下架动态 (delete_story)' },
  { value: 'delete_user', label: '永久删除账号 (delete_user)' },
  { value: 'update_user', label: '更新用户资料 (update_user)' },
  { value: 'create_user', label: '创建账号 (create_user)' },
  { value: 'kick_user', label: '强制踢下线 (kick_user)' },
  { value: 'batch_freeze', label: '批量冻结 (batch_freeze)' },
  { value: 'batch_mute', label: '批量禁言 (batch_mute)' },
  { value: 'batch_kick', label: '批量强制下线 (batch_kick)' },
  { value: 'batch_clear_history', label: '批量清空记录 (batch_clear_history)' },
  { value: 'delete_group', label: '解散群组 (delete_group)' },
  { value: 'update_group', label: '修改群组 (update_group)' },
  { value: 'send_announcement', label: '下发系统公告 (send_announcement)' },
  { value: 'send_official_notification', label: '发送 777000 通知' },
  { value: 'delete_sticker_pack', label: '删除贴纸包 (delete_sticker_pack)' },
  { value: 'reset_login_logo', label: '重置登录 Logo (reset_login_logo)' },
  { value: 'publish_release', label: '发布客户端版本 (publish_release)' },
];

interface ExtractedMediaInfo {
  kind: 'image' | 'video' | 'file';
  src: string;
  posterSrc?: string;
  fileName?: string;
}

function extractMediaPreview(payloadJson: string, fallbackType?: number): ExtractedMediaInfo | null {
  try {
    const p = JSON.parse(payloadJson || '{}') as Record<string, unknown>;
    const rawType = p.type ?? p.msg_type ?? fallbackType;
    const typeKey = rawType !== undefined && rawType !== null ? String(rawType).toLowerCase() : '';
    const mt = String(p.mime_type || p.mimeType || '').toLowerCase();
    const fileName = String(p.file_name || p.fileName || p.filename || '').trim();
    const rawUrl = String(
      p.media_url ||
        p.mediaUrl ||
        p.url ||
        p.file_url ||
        p.fileUrl ||
        p.image_url ||
        p.video_url ||
        '',
    ).trim();
    const fileId = String(p.file_id || p.fileId || p.media_file_id || '').trim();
    const posterSrc = String(p.poster_url || p.posterUrl || p.thumb_url || p.thumbUrl || '').trim();
    const src = rawUrl || fileId;
    if (!src) return null;

    const lowerSrc = src.toLowerCase().split('?')[0];
    if (
      typeKey === '9' ||
      typeKey === 'video' ||
      typeKey === 'video_note' ||
      mt.startsWith('video/') ||
      /\.(mp4|webm|mov|m4v)$/.test(lowerSrc)
    ) {
      return { kind: 'video', src, posterSrc: posterSrc || undefined, fileName: fileName || undefined };
    }
    if (
      typeKey === '2' ||
      typeKey === 'image' ||
      typeKey === 'photo' ||
      typeKey === 'gif' ||
      mt.startsWith('image/') ||
      /\.(png|jpe?g|webp|gif|bmp|avif)$/.test(lowerSrc)
    ) {
      return { kind: 'image', src, fileName: fileName || undefined };
    }
    if (typeKey === '7' || typeKey === 'sticker') {
      if (lowerSrc.endsWith('.tgs')) {
        return { kind: 'file', src, fileName: fileName || 'sticker.tgs' };
      }
      if (lowerSrc.endsWith('.webm')) {
        return { kind: 'video', src, fileName: fileName || 'sticker.webm' };
      }
      return { kind: 'image', src, fileName: fileName || 'sticker.webp' };
    }
    return { kind: 'file', src, fileName: fileName || 'attachment' };
  } catch {
    return null;
  }
}

function extractText(payloadJson: string, fallbackType?: number): string {
  try {
    const p = JSON.parse(payloadJson || '{}');
    const rawType = p.type ?? p.msg_type ?? fallbackType;
    const typeKey = rawType !== undefined && rawType !== null ? String(rawType).toLowerCase() : '';
    const mt = String(p.mime_type || p.mimeType || '').toLowerCase();
    const isGif =
      Boolean(p.is_gif || p.isGif) ||
      String(p.kind || '').toLowerCase() === 'gif' ||
      mt.startsWith('image/gif');
    const typeLabel =
      isGif && (typeKey === '9' || typeKey === 'video' || typeKey === 'gif' || !typeKey)
        ? '[动图 GIF]'
        : MSG_TYPE_LABELS[typeKey] || '[媒体/消息]';

    const snippet = String(
      p.text ||
        p.content ||
        p.caption ||
        p.message ||
        p.summary ||
        p.question ||
        p.title ||
        p.notice ||
        '',
    ).trim();
    const fileName = String(p.file_name || p.fileName || p.filename || '').trim();
    const emoji = String(p.emoji || p.emoticon || '').trim();

    if (snippet && typeKey && typeKey !== '1' && typeKey !== 'text') {
      return `${typeLabel} ${snippet}`;
    }
    if (snippet) return snippet;
    if (fileName) return `${typeLabel} ${fileName}`;
    if (emoji && (typeKey === '7' || typeKey === 'sticker' || typeKey === '12' || typeKey === 'dice')) {
      return `${typeLabel} ${emoji}`;
    }
    if (mt) {
      if (mt.startsWith('image/gif')) return '[动图 GIF]';
      if (mt.startsWith('image/')) return '[图片]';
      if (mt.startsWith('video/')) return '[视频]';
      if (mt.startsWith('audio/')) return '[语音]';
    }
    return typeLabel;
  } catch {
    return (payloadJson || '').trim() || '[消息内容]';
  }
}

function formatAuditDetail(detail?: string): string {
  const raw = (detail || '').trim();
  if (!raw || raw === '{}' || raw === 'null') return '—';
  return raw;
}

export default function AuditPage({ client }: { client: AdminApiClient }) {
  const [tab, setTab] = useState<AuditTab>('recalled');

  // Recalled / all messages state
  const [messages, setMessages] = useState<AuditMessage[]>([]);
  const [msgTotal, setMsgTotal] = useState(0);
  const [msgPage, setMsgPage] = useState(1);
  const [msgQueryInput, setMsgQueryInput] = useState('');
  const [appliedMsgQuery, setAppliedMsgQuery] = useState('');
  const [channelFilter, setChannelFilter] = useState('');
  const [groups, setGroups] = useState<AdminGroup[]>([]);

  // Admin audit logs state
  const [adminLogs, setAdminLogs] = useState<AdminAuditLog[]>([]);
  const [logTotal, setLogTotal] = useState(0);
  const [logPage, setLogPage] = useState(1);
  const [logQueryInput, setLogQueryInput] = useState('');
  const [appliedLogQuery, setAppliedLogQuery] = useState('');
  const [actionFilter, setActionFilter] = useState('');

  // Media preview modal state
  const [previewMedia, setPreviewMedia] = useState<{
    info: ExtractedMediaInfo;
    senderLabel: string;
    text: string;
  } | null>(null);

  const [loading, setLoading] = useState(true);
  const [errorMsg, setErrorMsg] = useState('');

  const reqSeqRef = useRef(0);
  const groupsReqSeqRef = useRef(0);

  // Load groups once for channel selector + fallback channel name mapping
  useEffect(() => {
    const seq = ++groupsReqSeqRef.current;
    client
      .listGroups('')
      .then((res) => {
        if (seq !== groupsReqSeqRef.current) return;
        setGroups(res.groups || []);
      })
      .catch(() => {
        // Non-fatal fallback
      });
    return () => {
      groupsReqSeqRef.current += 1;
    };
  }, [client]);

  const groupNameMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const g of groups) {
      if (g.group_id && g.name) {
        map[g.group_id] = g.name;
      }
    }
    return map;
  }, [groups]);

  const loadData = useCallback(async () => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setErrorMsg('');
    try {
      if (tab === 'recalled') {
        const offset = (msgPage - 1) * PAGE_SIZE;
        const res = await client.listRecalledAudit({
          limit: PAGE_SIZE,
          offset,
          q: appliedMsgQuery,
          channel_id: channelFilter,
        });
        if (seq !== reqSeqRef.current) return;
        setMessages(res.messages || res.recalled_messages || []);
        setMsgTotal(res.total);
      } else if (tab === 'admin_logs') {
        const offset = (logPage - 1) * PAGE_SIZE;
        const res = await client.listAuditLogs({
          limit: PAGE_SIZE,
          offset,
          q: appliedLogQuery,
          action: actionFilter,
        });
        if (seq !== reqSeqRef.current) return;
        setAdminLogs(res.logs || []);
        setLogTotal(res.total);
      } else {
        const offset = (msgPage - 1) * PAGE_SIZE;
        const res = await client.searchMessages(appliedMsgQuery, '', PAGE_SIZE, offset);
        if (seq !== reqSeqRef.current) return;
        const list = res.messages || [];
        const resolvedTotal = typeof res.total === 'number' ? res.total : res.offset + list.length;
        setMessages(list);
        setMsgTotal(resolvedTotal);
        if (resolvedTotal > 0 && list.length === 0 && msgPage > 1 && offset >= resolvedTotal) {
          setMsgPage(Math.max(1, Math.ceil(resolvedTotal / PAGE_SIZE)));
        }
      }
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载审计记录失败，请稍后重试');
    } finally {
      if (seq !== reqSeqRef.current) return;
      setLoading(false);
    }
  }, [client, tab, msgPage, appliedMsgQuery, channelFilter, logPage, appliedLogQuery, actionFilter]);

  useEffect(() => {
    void loadData();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [loadData]);

  const switchTab = (next: AuditTab) => {
    setTab(next);
    setErrorMsg('');
    if (next === 'admin_logs') {
      setLogPage(1);
    } else {
      setMsgPage(1);
    }
  };

  const applyMsgSearch = () => {
    setMsgPage(1);
    setAppliedMsgQuery(msgQueryInput.trim());
  };

  const clearMsgSearch = () => {
    setMsgQueryInput('');
    setAppliedMsgQuery('');
    setChannelFilter('');
    setMsgPage(1);
  };

  const applyLogSearch = () => {
    setLogPage(1);
    setAppliedLogQuery(logQueryInput.trim());
  };

  const clearLogSearch = () => {
    setLogQueryInput('');
    setAppliedLogQuery('');
    setActionFilter('');
    setLogPage(1);
  };

  const exportJson = () => {
    const payload = tab === 'admin_logs' ? adminLogs : messages;
    const blob = new Blob([JSON.stringify(payload, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `fadianbao-audit-${tab}-${Date.now()}.json`;
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 4000);
  };

  const activeTotal = tab === 'admin_logs' ? logTotal : msgTotal;
  const activePage = tab === 'admin_logs' ? logPage : msgPage;
  const totalPages = Math.max(1, Math.ceil(activeTotal / PAGE_SIZE));

  const setActivePage = (updater: (prev: number) => number) => {
    if (tab === 'admin_logs') {
      setLogPage(updater);
    } else {
      setMsgPage(updater);
    }
  };

  return (
    <div className="space-y-5" data-testid="audit-page">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white">消息审计、防撤回留存与管理员操作日志</h2>
          <p className="text-sm text-slate-400">
            支持分页检索撤回原文、令牌加密预览撤回附件、按频道与操作动作筛选并清晰展示发送人/群组/目标昵称
          </p>
        </div>
        <button
          type="button"
          onClick={exportJson}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
        >
          <Download className="w-4 h-4" />
          导出当前页 JSON
        </button>
      </div>

      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* Tabs + Search & Filter Toolbar */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="inline-flex p-1 rounded-xl bg-slate-950 border border-slate-800">
            <button
              type="button"
              data-audit-tab="recalled"
              onClick={() => switchTab('recalled')}
              className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer ${
                tab === 'recalled' ? 'bg-amber-500/20 text-amber-300' : 'text-slate-400 hover:text-white'
              }`}
            >
              <ShieldAlert className="w-3.5 h-3.5" />
              撤回消息审计
            </button>
            <button
              type="button"
              data-audit-tab="admin_logs"
              onClick={() => switchTab('admin_logs')}
              className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer ${
                tab === 'admin_logs' ? 'bg-sky-500/20 text-sky-300' : 'text-slate-400 hover:text-white'
              }`}
            >
              <ScrollText className="w-3.5 h-3.5" />
              管理员操作日志
            </button>
            <button
              type="button"
              data-audit-tab="all"
              onClick={() => switchTab('all')}
              className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer ${
                tab === 'all' ? 'bg-emerald-500/20 text-emerald-300' : 'text-slate-400 hover:text-white'
              }`}
            >
              <MessageSquare className="w-3.5 h-3.5" />
              全站消息检索
            </button>
          </div>

          <button
            type="button"
            disabled={loading}
            onClick={() => void loadData()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
            刷新
          </button>
        </div>

        {/* Search & Filter Row */}
        {tab === 'admin_logs' ? (
          <div className="flex flex-wrap items-center gap-2.5">
            <select
              data-testid="audit-action-filter"
              value={actionFilter}
              onChange={(e) => {
                setActionFilter(e.target.value);
                setLogPage(1);
              }}
              aria-label="按操作动作筛选"
              className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-200 focus:outline-none focus:border-sky-500"
            >
              {AUDIT_ACTION_FILTER_OPTIONS.map((opt) => (
                <option key={opt.value || 'all'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
            <div className="relative flex-1 min-w-[220px]">
              <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
              <input
                data-testid="audit-logs-search"
                value={logQueryInput}
                onChange={(e) => setLogQueryInput(e.target.value)}
                onKeyDown={(e) => !isImeEvent(e) && e.key === 'Enter' && applyLogSearch()}
                placeholder="搜索管理员昵称/用户名、动作、目标对象、详情或 IP..."
                className="w-full pl-9 pr-8 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white placeholder-slate-500 focus:outline-none focus:border-sky-500"
              />
              {logQueryInput && (
                <button
                  type="button"
                  aria-label="清空搜索"
                  onClick={clearLogSearch}
                  className="absolute right-2 top-1/2 -translate-y-1/2 p-1 text-slate-500 hover:text-white cursor-pointer"
                >
                  <X className="w-3.5 h-3.5" />
                </button>
              )}
            </div>
            <button
              type="button"
              data-testid="audit-logs-search-btn"
              disabled={loading}
              onClick={applyLogSearch}
              className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold cursor-pointer disabled:opacity-50"
            >
              查询日志
            </button>
          </div>
        ) : (
          <div className="flex flex-wrap items-center gap-2.5">
            {tab === 'recalled' && (
              <select
                data-testid="audit-channel-filter"
                value={channelFilter}
                onChange={(e) => {
                  setChannelFilter(e.target.value);
                  setMsgPage(1);
                }}
                aria-label="按群组/频道筛选"
                className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-200 focus:outline-none focus:border-amber-500 max-w-xs"
              >
                <option value="">全部会话 / 群组</option>
                {groups.map((g) => (
                  <option key={g.group_id} value={g.group_id}>
                    {g.name} ({g.group_id})
                  </option>
                ))}
              </select>
            )}
            <div className="relative flex-1 min-w-[220px]">
              <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
              <input
                data-testid="audit-messages-search"
                value={msgQueryInput}
                onChange={(e) => setMsgQueryInput(e.target.value)}
                onKeyDown={(e) => !isImeEvent(e) && e.key === 'Enter' && applyMsgSearch()}
                placeholder={
                  tab === 'recalled'
                    ? '搜索撤回消息原文、发送人昵称/用户名或群名称...'
                    : '输入关键词检索全站历史消息...'
                }
                className="w-full pl-9 pr-8 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white placeholder-slate-500 focus:outline-none focus:border-sky-500"
              />
              {(msgQueryInput || channelFilter) && (
                <button
                  type="button"
                  aria-label="清空搜索"
                  onClick={clearMsgSearch}
                  className="absolute right-2 top-1/2 -translate-y-1/2 p-1 text-slate-500 hover:text-white cursor-pointer"
                >
                  <X className="w-3.5 h-3.5" />
                </button>
              )}
            </div>
            <button
              type="button"
              data-testid="audit-messages-search-btn"
              disabled={loading}
              onClick={applyMsgSearch}
              className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold cursor-pointer disabled:opacity-50"
            >
              查询
            </button>
          </div>
        )}
      </div>

      {/* Main Table Card */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        {tab === 'admin_logs' ? (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-sm min-w-[820px]" data-testid="audit-admin-logs-table">
              <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
                <tr>
                  <th className="px-4 py-3">操作管理员</th>
                  <th className="px-4 py-3">操作动作</th>
                  <th className="px-4 py-3">目标对象</th>
                  <th className="px-4 py-3">详情摘要</th>
                  <th className="px-4 py-3">来源 IP</th>
                  <th className="px-4 py-3">操作时间</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-800/70">
                {adminLogs.map((log) => {
                  const actorName = log.actor_nickname || log.admin_username || log.admin_uid;
                  const actorHandle = log.actor_username || log.admin_username;
                  const targetDisplay = log.target_nickname || log.target_name || '';
                  const actionLabel = AUDIT_ACTION_LABELS[log.action] || log.action;
                  const detailText = formatAuditDetail(log.detail);
                  return (
                    <tr key={log.id} className="hover:bg-slate-800/30 align-top">
                      <td className="px-4 py-3">
                        <div className="text-white font-semibold text-xs">{actorName}</div>
                        <div className="text-[11px] text-sky-400/90 font-mono">
                          {actorHandle ? `@${actorHandle}` : log.admin_uid}
                        </div>
                      </td>
                      <td className="px-4 py-3 whitespace-nowrap">
                        <div className="text-xs font-medium text-emerald-300">{actionLabel}</div>
                        <code className="text-[10px] text-slate-500">{log.action}</code>
                      </td>
                      <td className="px-4 py-3">
                        {targetDisplay ? (
                          <div>
                            <div className="text-xs font-medium text-slate-100">
                              {targetDisplay}
                              {log.target_username ? (
                                <span className="text-sky-400/80 ml-1 font-normal">@{log.target_username}</span>
                              ) : null}
                            </div>
                            <div className="text-[11px] font-mono text-slate-500">
                              {log.target_type}:{log.target_id}
                            </div>
                          </div>
                        ) : (
                          <div className="text-xs font-mono text-slate-300">
                            {log.target_type}:{log.target_id || '—'}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3 max-w-xs">
                        <div
                          className="text-xs text-slate-300 font-mono truncate"
                          title={detailText}
                        >
                          {detailText}
                        </div>
                      </td>
                      <td className="px-4 py-3 font-mono text-xs text-slate-400 whitespace-nowrap">
                        {log.ip_addr || '—'}
                      </td>
                      <td className="px-4 py-3 text-xs text-slate-400 whitespace-nowrap">
                        {new Date(log.created_at).toLocaleString('zh-CN')}
                      </td>
                    </tr>
                  );
                })}
                {adminLogs.length === 0 && (
                  <tr>
                    <td colSpan={6} className="px-4 py-10 text-center text-slate-500 text-sm">
                      {loading ? '正在加载管理员操作日志…' : '暂无符合条件的管理员操作日志'}
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-sm min-w-[820px]" data-testid="audit-messages-table">
              <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
                <tr>
                  <th className="px-4 py-3">发送人</th>
                  <th className="px-4 py-3">会话 / 群组</th>
                  <th className="px-4 py-3">原始消息内容与媒体</th>
                  <th className="px-4 py-3">状态</th>
                  <th className="px-4 py-3">发送时间</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-800/70">
                {messages.map((m) => {
                  const senderNickname = m.from_nickname || m.from_username || m.from_uid;
                  const senderHandle = m.from_username ? `@${m.from_username}` : '';
                  const channelLabel =
                    m.channel_name ||
                    groupNameMap[m.channel_id] ||
                    (m.channel_type === 1 ? '私聊会话' : '群组/频道');
                  const textContent = extractText(m.payload_json, m.msg_type);
                  const mediaInfo = extractMediaPreview(m.payload_json, m.msg_type);

                  return (
                    <tr key={m.message_id} className="hover:bg-slate-800/30 align-top">
                      <td className="px-4 py-3 whitespace-nowrap">
                        <div className="text-xs font-semibold text-white">{senderNickname}</div>
                        <div className="text-[11px] text-sky-400/90 font-mono">
                          {senderHandle || m.from_uid}
                        </div>
                        {senderHandle && (
                          <div className="text-[10px] font-mono text-slate-600 truncate max-w-[140px]" title={m.from_uid}>
                            {m.from_uid}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3">
                        <div className="text-xs font-medium text-slate-200 max-w-[180px] truncate" title={channelLabel}>
                          {channelLabel}
                        </div>
                        <div className="font-mono text-[10px] text-slate-500 max-w-[180px] truncate" title={m.channel_id}>
                          {m.channel_id}
                        </div>
                      </td>
                      <td className="px-4 py-3 max-w-md space-y-2">
                        <div className="text-slate-100 text-xs leading-relaxed break-words">
                          {textContent}
                        </div>
                        {mediaInfo && (
                          <div className="flex items-center gap-2.5 pt-0.5">
                            {mediaInfo.kind === 'image' && (
                              <button
                                type="button"
                                onClick={() =>
                                  setPreviewMedia({
                                    info: mediaInfo,
                                    senderLabel: `${senderNickname}${senderHandle ? ` (${senderHandle})` : ''}`,
                                    text: textContent,
                                  })
                                }
                                className="w-16 h-16 rounded-xl overflow-hidden border border-slate-700 bg-slate-950 hover:border-sky-500 transition cursor-pointer shrink-0"
                                title="点击放大查看留存图片"
                              >
                                <AuthorizedMedia
                                  client={client}
                                  src={mediaInfo.src}
                                  kind="image"
                                  alt={mediaInfo.fileName || '撤回图片留存'}
                                  className="w-full h-full object-cover"
                                />
                              </button>
                            )}
                            {mediaInfo.kind === 'video' && (
                              <div className="flex items-center gap-2">
                                <div className="w-28 h-16 rounded-xl overflow-hidden border border-slate-700 bg-black shrink-0">
                                  <AuthorizedMedia
                                    client={client}
                                    src={mediaInfo.src}
                                    posterSrc={mediaInfo.posterSrc}
                                    kind="video"
                                    videoControls={true}
                                    className="w-full h-full object-contain"
                                    containerClassName="w-full h-full"
                                  />
                                </div>
                                <button
                                  type="button"
                                  onClick={() =>
                                    setPreviewMedia({
                                      info: mediaInfo,
                                      senderLabel: `${senderNickname}${senderHandle ? ` (${senderHandle})` : ''}`,
                                      text: textContent,
                                    })
                                  }
                                  className="px-2 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-[11px] text-sky-300 inline-flex items-center gap-1 cursor-pointer"
                                >
                                  <Film className="w-3 h-3" />
                                  放大播放
                                </button>
                              </div>
                            )}
                            {mediaInfo.kind === 'file' && (
                              <div className="inline-flex items-center gap-2 px-2.5 py-1.5 rounded-lg bg-slate-950 border border-slate-800 text-xs">
                                <FileText className="w-3.5 h-3.5 text-slate-400 shrink-0" />
                                <span className="text-slate-300 truncate max-w-[160px]">
                                  {mediaInfo.fileName || '附件文件'}
                                </span>
                                <AuthorizedDownloadButton
                                  client={client}
                                  url={mediaInfo.src}
                                  fileName={mediaInfo.fileName || 'attachment'}
                                  label="下载"
                                />
                              </div>
                            )}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3 whitespace-nowrap">
                        {m.is_recalled ? (
                          <div className="space-y-1">
                            <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded bg-amber-500/15 text-amber-300 text-xs font-medium">
                              <ShieldAlert className="w-3 h-3" />
                              已撤回 · 原文已留存
                            </span>
                            {(m.recalled_by_nickname || m.recalled_by_username) && (
                              <div className="text-[11px] text-slate-500">
                                操作人：{m.recalled_by_nickname || `@${m.recalled_by_username}`}
                              </div>
                            )}
                          </div>
                        ) : (
                          <span className="text-xs text-slate-500">正常</span>
                        )}
                      </td>
                      <td className="px-4 py-3 text-xs text-slate-400 whitespace-nowrap">
                        <div>{new Date(m.created_at).toLocaleString('zh-CN')}</div>
                        {m.recalled_at && (
                          <div className="text-[11px] text-amber-400/80 mt-0.5">
                            撤回：{new Date(m.recalled_at).toLocaleString('zh-CN')}
                          </div>
                        )}
                      </td>
                    </tr>
                  );
                })}
                {messages.length === 0 && (
                  <tr>
                    <td colSpan={5} className="px-4 py-10 text-center text-slate-500 text-sm">
                      {loading ? '正在加载消息审计记录…' : '暂无符合条件的审计记录'}
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        )}

        {/* Pagination Footer */}
        <div
          data-testid="audit-pagination"
          className="px-4 py-3 border-t border-slate-800 flex flex-wrap items-center justify-between gap-2 text-xs text-slate-400"
        >
          <div>
            共 <span className="text-white font-semibold">{activeTotal}</span> 条记录（每页 {PAGE_SIZE} 条）
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              data-testid="audit-prev-page"
              disabled={activePage <= 1 || loading}
              onClick={() => setActivePage((p) => Math.max(1, p - 1))}
              className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              <ChevronLeft className="w-3.5 h-3.5" />
              上一页
            </button>
            <span className="text-slate-300">
              第 {activePage} / {totalPages} 页
            </span>
            <button
              type="button"
              data-testid="audit-next-page"
              disabled={activePage >= totalPages || loading}
              onClick={() => setActivePage((p) => Math.min(totalPages, p + 1))}
              className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              下一页
              <ChevronRight className="w-3.5 h-3.5" />
            </button>
          </div>
        </div>
      </div>

      {/* Authorized Recalled Media Lightbox Modal */}
      {previewMedia && (
        <div
          className="fixed inset-0 z-50 bg-black/85 backdrop-blur-xs flex items-center justify-center p-4"
          onClick={() => setPreviewMedia(null)}
        >
          <div
            className="w-full max-w-3xl max-h-[90vh] bg-[#111318] border border-slate-800 rounded-2xl overflow-hidden flex flex-col"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-4 py-3 border-b border-slate-800 flex items-center justify-between gap-3">
              <div className="flex items-center gap-2 text-xs text-slate-200 truncate">
                {previewMedia.info.kind === 'video' ? (
                  <Film className="w-4 h-4 text-sky-400 shrink-0" />
                ) : (
                  <ImageIcon className="w-4 h-4 text-emerald-400 shrink-0" />
                )}
                <span className="font-semibold text-white truncate">{previewMedia.senderLabel}</span>
                <span className="text-slate-500">· 审计留存附件预览（Bearer 安全令牌）</span>
              </div>
              <div className="flex items-center gap-2">
                <AuthorizedDownloadButton
                  client={client}
                  url={previewMedia.info.src}
                  fileName={previewMedia.info.fileName || (previewMedia.info.kind === 'video' ? 'audit_video.mp4' : 'audit_image.jpg')}
                  label="下载附件"
                />
                <button
                  type="button"
                  onClick={() => setPreviewMedia(null)}
                  className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
                >
                  <X className="w-4 h-4" />
                </button>
              </div>
            </div>
            <div className="flex-1 bg-black flex items-center justify-center p-3 overflow-auto max-h-[72vh]">
              <AuthorizedMedia
                client={client}
                src={previewMedia.info.src}
                posterSrc={previewMedia.info.posterSrc}
                kind={previewMedia.info.kind === 'video' ? 'video' : 'image'}
                videoControls={true}
                alt={previewMedia.info.fileName || '留存附件预览'}
                className="max-w-full max-h-[68vh] object-contain"
              />
            </div>
            {previewMedia.text && (
              <div className="px-4 py-3 border-t border-slate-800 text-xs text-slate-300 break-words">
                {previewMedia.text}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
