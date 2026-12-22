import React, { useEffect, useMemo, useState } from 'react';
import {
  Megaphone,
  Trash2,
  VolumeX,
  Volume2,
  RefreshCw,
  Users,
  Bell,
  MessagesSquare,
  Layers,
  AlertCircle,
  Search,
  X,
  ShieldCheck,
  Timer,
} from 'lucide-react';
import { AdminApiClient, AdminGroup, AnnouncementChannel } from '../api';
import ConfirmActionModal from '../components/ConfirmActionModal';
import { isImeEvent } from '../ime';

type GroupKindFilter = 'all' | 'group' | 'forum' | 'channel';
type GroupActionField = 'forum' | 'protect' | 'slow' | 'mute' | 'dissolve';

const SLOW_MODE_OPTIONS: { value: number; label: string }[] = [
  { value: 0, label: '关闭' },
  { value: 10, label: '10秒' },
  { value: 30, label: '30秒' },
  { value: 60, label: '1分钟' },
  { value: 300, label: '5分钟' },
  { value: 900, label: '15分钟' },
  { value: 3600, label: '1小时' },
];

export default function GroupsPage({ client }: { client: AdminApiClient }) {
  const [groups, setGroups] = useState<AdminGroup[]>([]);
  const [activeUserCount, setActiveUserCount] = useState<number | null>(null);
  const [loading, setLoading] = useState(true);
  const [busyAction, setBusyAction] = useState<{ groupId: string; field: GroupActionField } | null>(null);
  const busyGroupId = busyAction?.groupId ?? null;
  const [searchQuery, setSearchQuery] = useState('');
  const [kindFilter, setKindFilter] = useState<GroupKindFilter>('all');
  const [dissolveTarget, setDissolveTarget] = useState<AdminGroup | null>(null);
  const [announceText, setAnnounceText] = useState('');
  const [targetGroup, setTargetGroup] = useState('');
  const [deliveryChannel, setDeliveryChannel] = useState<AnnouncementChannel>('service_777000');
  const [showBanner, setShowBanner] = useState(false);
  const [announceConfirmOpen, setAnnounceConfirmOpen] = useState(false);
  const [sendingAnnounce, setSendingAnnounce] = useState(false);
  const [msg, setMsg] = useState('');
  const [errMsg, setErrMsg] = useState('');

  const load = async (qStr?: string) => {
    setLoading(true);
    setErrMsg('');
    try {
      const [res, dashRes] = await Promise.all([
        client.listGroups(qStr),
        client.getDashboard().catch(() => null),
      ]);
      setGroups(res.groups || []);
      if (dashRes?.stats) {
        setActiveUserCount(dashRes.stats.active_users ?? dashRes.stats.total_users ?? null);
      }
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '加载群组列表失败，请稍后重试');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const filteredGroups = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    return groups.filter((g) => {
      const normalizedKind = g.kind === 'channel' ? 'channel' : g.kind === 'forum' ? 'forum' : 'group';
      if (kindFilter !== 'all' && normalizedKind !== kindFilter) return false;
      if (!q) return true;
      return (
        (g.name || '').toLowerCase().includes(q) ||
        (g.group_id || '').toLowerCase().includes(q) ||
        (g.invite_slug || '').toLowerCase().includes(q)
      );
    });
  }, [groups, searchQuery, kindFilter]);

  const msgTimerRef = React.useRef<number | null>(null);
  const showMsg = (text: string, durationMs = 3500) => {
    if (msgTimerRef.current !== null) {
      window.clearTimeout(msgTimerRef.current);
    }
    setMsg(text);
    msgTimerRef.current = window.setTimeout(() => {
      setMsg('');
      msgTimerRef.current = null;
    }, durationMs);
  };

  useEffect(() => {
    return () => {
      if (msgTimerRef.current !== null) {
        window.clearTimeout(msgTimerRef.current);
      }
    };
  }, []);

  const toggleMuteAll = async (g: AdminGroup) => {
    if (busyGroupId) return;
    setBusyAction({ groupId: g.group_id, field: 'mute' });
    setErrMsg('');
    try {
      await client.updateGroup(g.group_id, { is_muted_all: !g.is_muted_all });
      showMsg(`群组「${g.name}」已${g.is_muted_all ? '解除全员禁言' : '开启全员禁言'}`, 3500);
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '更新全员禁言状态失败');
    } finally {
      setBusyAction(null);
    }
  };

  const toggleForumMode = async (g: AdminGroup) => {
    if (busyGroupId || g.kind === 'channel') return;
    const nextKind = g.kind === 'forum' ? 'group' : 'forum';
    setBusyAction({ groupId: g.group_id, field: 'forum' });
    setErrMsg('');
    try {
      await client.updateGroup(g.group_id, { kind: nextKind });
      showMsg(`群组「${g.name}」已切换为${nextKind === 'forum' ? '话题论坛模式' : '普通群组模式'}`, 3500);
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '切换话题论坛模式失败');
    } finally {
      setBusyAction(null);
    }
  };

  const toggleProtectContent = async (g: AdminGroup) => {
    if (busyGroupId) return;
    const nextProtected = !Boolean(g.protect_content);
    setBusyAction({ groupId: g.group_id, field: 'protect' });
    setErrMsg('');
    try {
      const res = await client.updateGroup(g.group_id, { protect_content: nextProtected });
      if (res?.group) {
        setGroups((prev) => prev.map((item) => (item.group_id === g.group_id ? { ...item, ...res.group } : item)));
      }
      showMsg(
        `${g.kind === 'channel' ? '频道' : '群组'}「${g.name}」已${nextProtected ? '开启防转发/防保存/防截屏保护' : '关闭防转发/防保存/防截屏保护'}`,
        3500,
      );
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '更新群内防转发/防保存状态失败');
    } finally {
      setBusyAction(null);
    }
  };

  const changeSlowMode = async (g: AdminGroup, nextSec: number) => {
    if (busyGroupId || g.kind === 'channel') return;
    const curSec = Number(g.slow_mode_sec || 0);
    if (!Number.isFinite(nextSec) || nextSec < 0 || nextSec === curSec) return;
    setBusyAction({ groupId: g.group_id, field: 'slow' });
    setErrMsg('');
    try {
      const res = await client.updateGroup(g.group_id, { slow_mode_sec: nextSec });
      if (res?.group) {
        setGroups((prev) => prev.map((item) => (item.group_id === g.group_id ? { ...item, ...res.group } : item)));
      }
      const label = SLOW_MODE_OPTIONS.find((opt) => opt.value === nextSec)?.label || `${nextSec}秒`;
      showMsg(
        nextSec === 0
          ? `群组「${g.name}」已关闭慢速发言限制`
          : `群组「${g.name}」慢速发言间隔已设为 ${label}`,
        3500,
      );
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '更新慢速发言间隔失败');
    } finally {
      setBusyAction(null);
    }
  };

  const confirmDissolveGroup = async () => {
    if (!dissolveTarget || busyGroupId) return;
    const g = dissolveTarget;
    setBusyAction({ groupId: g.group_id, field: 'dissolve' });
    setErrMsg('');
    try {
      await client.deleteGroup(g.group_id);
      setDissolveTarget(null);
      showMsg(`已解散「${g.name}」`, 3500);
      await load();
    } catch (err) {
      setDissolveTarget(null);
      setErrMsg(err instanceof Error ? err.message : '解散群组失败');
    } finally {
      setBusyAction(null);
    }
  };

  const openAnnounceConfirm = () => {
    const text = announceText.trim();
    if (!text || sendingAnnounce) return;
    setErrMsg('');
    setAnnounceConfirmOpen(true);
  };

  const executeSendAnnouncement = async () => {
    const text = announceText.trim();
    if (!text || sendingAnnounce) return;
    setSendingAnnounce(true);
    setErrMsg('');
    setMsg('');
    try {
      const res = await client.sendAnnouncement({
        group_id: deliveryChannel === 'service_777000' ? undefined : (targetGroup || undefined),
        text,
        channel: deliveryChannel,
        delivery_mode: deliveryChannel,
        send_to_service_777000: deliveryChannel === 'service_777000' || deliveryChannel === 'both',
        send_to_groups: deliveryChannel === 'groups' || deliveryChannel === 'both',
        show_banner: showBanner,
      });
      setAnnounceConfirmOpen(false);
      setAnnounceText('');
      const parts: string[] = [];
      const userCount = res.sent_users ?? res.sent_service_users;
      if (typeof userCount === 'number' && userCount > 0) {
        parts.push(`${userCount} 位用户的「777000 官方服务通知」`);
      }
      if (typeof res.sent_groups === 'number' && res.sent_groups > 0) {
        parts.push(`${res.sent_groups} 个群组/频道`);
      }
      showMsg(parts.length > 0 ? `已成功下发系统公告至 ${parts.join(' 及 ')}` : '系统公告已下发', 4000);
    } catch (err) {
      setAnnounceConfirmOpen(false);
      setErrMsg(err instanceof Error ? err.message : '公告下发失败');
    } finally {
      setSendingAnnounce(false);
    }
  };

  const selectedGroupObj = useMemo(
    () => groups.find((g) => g.group_id === targetGroup) || null,
    [groups, targetGroup],
  );

  const announceImpactSummary = useMemo(() => {
    const parts: string[] = [];
    if (deliveryChannel === 'service_777000' || deliveryChannel === 'both') {
      parts.push(
        activeUserCount !== null
          ? `全站约 ${activeUserCount} 名活跃用户的「777000 官方服务通知」`
          : '全站所有活跃用户的「777000 官方服务通知」',
      );
    }
    if (deliveryChannel === 'groups' || deliveryChannel === 'both') {
      if (selectedGroupObj) {
        const mc = selectedGroupObj.member_count ?? selectedGroupObj.member_uids?.length ?? 0;
        parts.push(`指定群组「${selectedGroupObj.name}」（约 ${mc} 名成员）`);
      } else {
        const totalMembers = groups.reduce((acc, g) => acc + (g.member_count ?? g.member_uids?.length ?? 0), 0);
        parts.push(`全站 ${groups.length} 个群组与频道（累计 ${totalMembers} 成员人次）`);
      }
    }
    if (showBanner) {
      parts.push('并同步弹出全端顶部公告横幅');
    }
    return `影响范围：${parts.join(' + ')}`;
  }, [deliveryChannel, activeUserCount, selectedGroupObj, groups, showBanner]);

  const kindTabs: { key: GroupKindFilter; label: string }[] = [
    { key: 'all', label: `全部 (${groups.length})` },
    { key: 'group', label: `普通群组 (${groups.filter((g) => g.kind !== 'forum' && g.kind !== 'channel').length})` },
    { key: 'forum', label: `话题论坛 (${groups.filter((g) => g.kind === 'forum').length})` },
    { key: 'channel', label: `广播频道 (${groups.filter((g) => g.kind === 'channel').length})` },
  ];

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white">群组、频道与话题论坛治理</h2>
          <p className="text-sm text-slate-400">全站群聊/广播频道管控、单群话题论坛开关、群内防转发防保存、慢速发言间隔、一键全员禁言、解散与多通道官方系统公告推送</p>
        </div>
        <button
          onClick={() => void load()}
          disabled={loading}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
        >
          <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          刷新
        </button>
      </div>

      {errMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errMsg}</span>
        </div>
      )}
      {msg && (
        <div className="px-4 py-2.5 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-xs">
          {msg}
        </div>
      )}

      {/* System announcement broadcaster (Enter key blocked from auto-sending per D10) */}
      <div
        data-testid="system-announcement-card"
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <Megaphone className="w-4 h-4 text-sky-400" />
            下发官方系统公告
            <span className="text-[11px] font-normal text-slate-500">（需点击按钮并二次确认后下发，回车不会直发）</span>
          </div>
          <label className="inline-flex items-center gap-2 text-xs text-slate-300 cursor-pointer select-none">
            <input
              type="checkbox"
              checked={showBanner}
              onChange={(e) => setShowBanner(e.target.checked)}
              className="rounded border-slate-700 bg-slate-950 accent-sky-500"
            />
            同时展示客户端顶部公告横幅
          </label>
        </div>

        {/* Delivery channel selector */}
        <div className="grid grid-cols-1 md:grid-cols-3 gap-2.5">
          {[
            {
              key: 'service_777000' as AnnouncementChannel,
              title: '通过官方服务通知（777000）推送至个人',
              desc: '直达每位用户的只读蓝标「发电报 服务通知」对话',
              icon: <Bell className="w-4 h-4 text-sky-400 shrink-0" />,
            },
            {
              key: 'groups' as AnnouncementChannel,
              title: '推送至群聊',
              desc: '向指定群组或全站所有群组/频道广播公告',
              icon: <MessagesSquare className="w-4 h-4 text-emerald-400 shrink-0" />,
            },
            {
              key: 'both' as AnnouncementChannel,
              title: '双通道同时发送',
              desc: '同时通过 777000 服务通知与群聊双渠道触达',
              icon: <Layers className="w-4 h-4 text-amber-400 shrink-0" />,
            },
          ].map((opt) => {
            const active = deliveryChannel === opt.key;
            return (
              <button
                key={opt.key}
                type="button"
                onClick={() => setDeliveryChannel(opt.key)}
                className={`text-left p-3 rounded-xl border transition cursor-pointer flex items-start gap-2.5 ${
                  active
                    ? 'bg-sky-500/15 border-sky-500/40 text-white'
                    : 'bg-slate-950/70 border-slate-800 text-slate-300 hover:border-slate-700'
                }`}
              >
                {opt.icon}
                <div className="min-w-0">
                  <div className="text-xs font-semibold leading-snug">{opt.title}</div>
                  <div className="text-[11px] text-slate-400 mt-0.5 leading-snug">{opt.desc}</div>
                </div>
              </button>
            );
          })}
        </div>

        <div className="flex flex-wrap gap-3">
          {deliveryChannel !== 'service_777000' && (
            <select
              value={targetGroup}
              onChange={(e) => setTargetGroup(e.target.value)}
              className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-slate-200"
            >
              <option value="">全站所有群组与频道</option>
              {groups.map((g) => (
                <option key={g.group_id} value={g.group_id}>
                  {g.name} ({g.kind || 'group'})
                </option>
              ))}
            </select>
          )}
          <input
            data-testid="announcement-text-input"
            value={announceText}
            onChange={(e) => setAnnounceText(e.target.value)}
            onKeyDown={(e) => {
              if (!isImeEvent(e) && e.key === 'Enter') {
                e.preventDefault();
              }
            }}
            placeholder={
              deliveryChannel === 'service_777000'
                ? '输入官方服务通知内容，将推送至所有用户的「发电报 服务通知 (777000)」...'
                : '输入系统公告内容，在线成员将实时收到...'
            }
            className="flex-1 min-w-[240px] px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
          />
          <button
            type="button"
            data-testid="announcement-send-btn"
            disabled={sendingAnnounce || !announceText.trim()}
            onClick={openAnnounceConfirm}
            className="px-4 py-2 rounded-xl bg-[#3390ec] hover:bg-[#2a80d8] text-white text-sm font-semibold cursor-pointer disabled:opacity-50"
          >
            {sendingAnnounce ? '发送中...' : '下发公告'}
          </button>
        </div>
      </div>

      {/* Search & Type Filter Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {kindTabs.map((t) => (
            <button
              key={t.key}
              type="button"
              onClick={() => setKindFilter(t.key)}
              className={`px-3 py-1.5 rounded-xl text-xs font-medium border transition cursor-pointer ${
                kindFilter === t.key
                  ? 'bg-sky-500/20 text-sky-300 border-sky-500/40'
                  : 'bg-slate-900 text-slate-400 border-slate-800 hover:text-slate-200'
              }`}
            >
              {t.label}
            </button>
          ))}
        </div>
        <div className="relative w-full sm:w-72">
          <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
          <input
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            placeholder="搜索群名称 / group_id / 邀请短码..."
            className="w-full pl-9 pr-8 py-2 bg-slate-900 border border-slate-800 rounded-xl text-xs text-white focus:outline-none focus:border-sky-500"
          />
          {searchQuery && (
            <button
              type="button"
              aria-label="清空搜索"
              onClick={() => setSearchQuery('')}
              className="absolute right-2 top-1/2 -translate-y-1/2 p-1 rounded text-slate-500 hover:text-white cursor-pointer"
            >
              <X className="w-3.5 h-3.5" />
            </button>
          )}
        </div>
      </div>

      {/* Group Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm min-w-[1040px]">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">名称 / ID</th>
                <th className="px-4 py-3">类型</th>
                <th className="px-4 py-3">话题论坛</th>
                <th className="px-4 py-3" title="群内防转发 / 防保存 / 防截屏 (protect_content)">
                  <span className="inline-flex items-center gap-1">
                    <ShieldCheck className="w-3.5 h-3.5 text-amber-400" />
                    防转发/防保存
                  </span>
                </th>
                <th className="px-4 py-3" title="慢速发言间隔 (slow_mode_sec)">
                  <span className="inline-flex items-center gap-1">
                    <Timer className="w-3.5 h-3.5 text-sky-400" />
                    慢速发言
                  </span>
                </th>
                <th className="px-4 py-3">成员数</th>
                <th className="px-4 py-3">邀请短码</th>
                <th className="px-4 py-3">全员禁言</th>
                <th className="px-4 py-3 text-right">治理操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {filteredGroups.map((g) => {
                const isForumBusy = busyAction?.groupId === g.group_id && busyAction.field === 'forum';
                const isProtectBusy = busyAction?.groupId === g.group_id && busyAction.field === 'protect';
                const isSlowBusy = busyAction?.groupId === g.group_id && busyAction.field === 'slow';
                const isForum = g.kind === 'forum';
                const isChannel = g.kind === 'channel';
                const isProtected = Boolean(g.protect_content);
                const curSlowSec = Number(g.slow_mode_sec || 0);
                const hasCustomSlowSec = !SLOW_MODE_OPTIONS.some((opt) => opt.value === curSlowSec);
                return (
                  <tr key={g.group_id} className="hover:bg-slate-800/30">
                    <td className="px-4 py-3">
                      <div className="font-semibold text-white">{g.name}</div>
                      <div className="text-xs font-mono text-slate-500">{g.group_id}</div>
                    </td>
                    <td className="px-4 py-3 whitespace-nowrap">
                      <span className="px-2 py-0.5 rounded bg-slate-800 text-xs text-sky-300">
                        {isChannel ? '广播频道' : isForum ? '话题论坛群' : '普通群组'}
                      </span>
                    </td>
                    <td className="px-4 py-3 whitespace-nowrap">
                      {isChannel ? (
                        <span className="text-xs text-slate-600">—</span>
                      ) : (
                        <button
                          type="button"
                          role="switch"
                          aria-label={`${g.name} 话题论坛模式`}
                          aria-checked={isForum}
                          disabled={Boolean(busyGroupId)}
                          onClick={() => void toggleForumMode(g)}
                          className={`inline-flex items-center gap-2 px-2.5 py-1 rounded-lg border text-xs font-medium transition ${
                            isForum
                              ? 'bg-indigo-500/20 border-indigo-400/50 text-indigo-200'
                              : 'bg-slate-950 border-slate-800 text-slate-400 hover:text-slate-200'
                          } ${busyGroupId ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                        >
                          <span
                            className={`w-2 h-2 rounded-full ${isForum ? 'bg-indigo-400' : 'bg-slate-600'}`}
                          />
                          {isForumBusy ? '切换中…' : isForum ? '已开启' : '关闭'}
                        </button>
                      )}
                    </td>
                    <td className="px-4 py-3 whitespace-nowrap">
                      <button
                        type="button"
                        role="switch"
                        data-testid={`group-protect-content-${g.group_id}`}
                        aria-label={`${g.name} 群内防转发/防保存/防截屏`}
                        aria-checked={isProtected}
                        disabled={Boolean(busyGroupId)}
                        title={
                          isProtected
                            ? '已开启群内防转发/防保存/防截屏（点击关闭）'
                            : '点击开启群内防转发/防保存/防截屏'
                        }
                        onClick={() => void toggleProtectContent(g)}
                        className={`inline-flex items-center gap-2 px-2.5 py-1 rounded-lg border text-xs font-medium transition ${
                          isProtected
                            ? 'bg-amber-500/20 border-amber-400/50 text-amber-200'
                            : 'bg-slate-950 border-slate-800 text-slate-400 hover:text-slate-200'
                        } ${busyGroupId ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                      >
                        <span
                          className={`w-2 h-2 rounded-full ${isProtected ? 'bg-amber-400' : 'bg-slate-600'}`}
                        />
                        {isProtectBusy ? '保存中…' : isProtected ? '已防泄密' : '关闭'}
                      </button>
                    </td>
                    <td className="px-4 py-3 whitespace-nowrap">
                      {isChannel ? (
                        <span className="text-xs text-slate-600">—</span>
                      ) : (
                        <select
                          data-testid={`group-slow-mode-${g.group_id}`}
                          aria-label={`${g.name} 慢速发言间隔`}
                          value={curSlowSec}
                          disabled={Boolean(busyGroupId)}
                          onChange={(e) => void changeSlowMode(g, Number(e.target.value))}
                          className={`px-2.5 py-1 rounded-lg border text-xs font-medium transition focus:outline-none focus:border-sky-500 ${
                            curSlowSec > 0
                              ? 'bg-sky-500/15 border-sky-500/40 text-sky-200'
                              : 'bg-slate-950 border-slate-800 text-slate-300 hover:border-slate-700'
                          } ${busyGroupId ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                        >
                          {SLOW_MODE_OPTIONS.map((opt) => (
                            <option key={opt.value} value={opt.value} className="bg-slate-950 text-slate-200">
                              {isSlowBusy && opt.value === curSlowSec ? '保存中…' : opt.label}
                            </option>
                          ))}
                          {hasCustomSlowSec && (
                            <option value={curSlowSec} className="bg-slate-950 text-slate-200">
                              {curSlowSec}秒（自定义）
                            </option>
                          )}
                        </select>
                      )}
                    </td>
                    <td className="px-4 py-3 text-slate-300 whitespace-nowrap">
                      <span className="inline-flex items-center gap-1">
                        <Users className="w-3.5 h-3.5 text-slate-500" />
                        {g.member_count ?? g.member_uids?.length ?? 0}
                      </span>
                    </td>
                    <td className="px-4 py-3 font-mono text-xs text-emerald-400 whitespace-nowrap">{g.invite_slug || '-'}</td>
                    <td className="px-4 py-3 whitespace-nowrap">
                      <span className={`text-xs ${g.is_muted_all ? 'text-amber-400 font-semibold' : 'text-slate-500'}`}>
                        {g.is_muted_all ? '已禁言' : '正常发言'}
                      </span>
                    </td>
                    <td className="px-4 py-3 text-right space-x-2 whitespace-nowrap">
                      <button
                        disabled={Boolean(busyGroupId)}
                        onClick={() => void toggleMuteAll(g)}
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-amber-300 cursor-pointer disabled:opacity-50"
                        title={g.is_muted_all ? '解除全员禁言' : '开启全员禁言'}
                      >
                        {g.is_muted_all ? <Volume2 className="w-3.5 h-3.5" /> : <VolumeX className="w-3.5 h-3.5" />}
                      </button>
                      <button
                        disabled={Boolean(busyGroupId)}
                        onClick={() => setDissolveTarget(g)}
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-rose-400 cursor-pointer disabled:opacity-50"
                        title="解散群组"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    </td>
                  </tr>
                );
              })}
              {filteredGroups.length === 0 && (
                <tr>
                  <td colSpan={9} className="px-4 py-8 text-center text-slate-500 text-sm">
                    {groups.length === 0 ? '暂无群组或频道' : '没有符合当前筛选条件的群组或频道'}
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* System Announcement Confirmation Modal (D10) */}
      <ConfirmActionModal
        open={announceConfirmOpen}
        testId="announcement-confirm-modal"
        title="确认下发官方系统公告"
        description="公告下发后将立即推送至目标受众，无法撤回，请核对下方推送范围与正文预览。"
        impactSummary={announceImpactSummary}
        danger={deliveryChannel === 'both' || !targetGroup}
        loading={sendingAnnounce}
        confirmText="确认下发公告"
        details={
          <div className="rounded-xl bg-slate-950 border border-slate-800 p-3.5 space-y-2 text-xs">
            <div className="flex items-center justify-between text-slate-400">
              <span>公告正文预览</span>
              <span className="text-sky-300">
                {deliveryChannel === 'service_777000'
                  ? '777000 官方服务通知'
                  : deliveryChannel === 'groups'
                    ? '群聊广播'
                    : '777000 + 群聊双通道'}
              </span>
            </div>
            <div className="text-sm text-white whitespace-pre-wrap break-words leading-relaxed bg-slate-900/80 border border-slate-800/80 rounded-lg p-3">
              {announceText.trim()}
            </div>
          </div>
        }
        onConfirm={executeSendAnnouncement}
        onCancel={() => {
          if (!sendingAnnounce) setAnnounceConfirmOpen(false);
        }}
      />

      {/* Dissolve Confirmation Modal (D10) */}
      <ConfirmActionModal
        open={Boolean(dissolveTarget)}
        testId="group-dissolve-confirm-modal"
        title={`确认解散${dissolveTarget?.kind === 'channel' ? '广播频道' : '群组'}`}
        danger={true}
        loading={Boolean(dissolveTarget && busyGroupId === dissolveTarget.group_id)}
        confirmText="确认永久解散"
        description={
          dissolveTarget ? (
            <div>
              确定要永久解散「<span className="text-white font-semibold">{dissolveTarget.name}</span>」（
              <code className="text-xs text-slate-400">{dissolveTarget.group_id}</code>）吗？
            </div>
          ) : null
        }
        impactSummary={
          dissolveTarget
            ? `影响范围：将立即移出该${dissolveTarget.kind === 'channel' ? '频道' : '群组'}全部 ${
                dissolveTarget.member_count ?? dissolveTarget.member_uids?.length ?? 0
              } 名成员并清除会话入口，操作不可恢复`
            : undefined
        }
        onConfirm={confirmDissolveGroup}
        onCancel={() => {
          if (!busyGroupId) setDissolveTarget(null);
        }}
      />
    </div>
  );
}

