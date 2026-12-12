import React, { useEffect, useState } from 'react';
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
} from 'lucide-react';
import { AdminApiClient, AdminGroup, AnnouncementChannel } from '../api';

export default function GroupsPage({ client }: { client: AdminApiClient }) {
  const [groups, setGroups] = useState<AdminGroup[]>([]);
  const [loading, setLoading] = useState(true);
  const [busyGroupId, setBusyGroupId] = useState<string | null>(null);
  const [announceText, setAnnounceText] = useState('');
  const [targetGroup, setTargetGroup] = useState('');
  const [deliveryChannel, setDeliveryChannel] = useState<AnnouncementChannel>('service_777000');
  const [showBanner, setShowBanner] = useState(false);
  const [sendingAnnounce, setSendingAnnounce] = useState(false);
  const [msg, setMsg] = useState('');
  const [errMsg, setErrMsg] = useState('');

  const load = async () => {
    setLoading(true);
    setErrMsg('');
    try {
      const res = await client.listGroups();
      setGroups(res.groups || []);
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '加载群组列表失败，请稍后重试');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const toggleMuteAll = async (g: AdminGroup) => {
    if (busyGroupId) return;
    setBusyGroupId(g.group_id);
    setErrMsg('');
    try {
      await client.updateGroup(g.group_id, { is_muted_all: !g.is_muted_all });
      setMsg(`群组「${g.name}」已${g.is_muted_all ? '解除全员禁言' : '开启全员禁言'}`);
      setTimeout(() => setMsg(''), 3500);
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '更新全员禁言状态失败');
    } finally {
      setBusyGroupId(null);
    }
  };

  const toggleForumMode = async (g: AdminGroup) => {
    if (busyGroupId || g.kind === 'channel') return;
    const nextKind = g.kind === 'forum' ? 'group' : 'forum';
    setBusyGroupId(g.group_id);
    setErrMsg('');
    try {
      await client.updateGroup(g.group_id, { kind: nextKind });
      setMsg(`群组「${g.name}」已切换为${nextKind === 'forum' ? '话题论坛模式' : '普通群组模式'}`);
      setTimeout(() => setMsg(''), 3500);
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '切换话题论坛模式失败');
    } finally {
      setBusyGroupId(null);
    }
  };

  const dissolveGroup = async (g: AdminGroup) => {
    if (busyGroupId) return;
    if (!window.confirm(`确认解散「${g.name}」？此操作不可恢复！`)) return;
    setBusyGroupId(g.group_id);
    setErrMsg('');
    try {
      await client.deleteGroup(g.group_id);
      setMsg(`已解散「${g.name}」`);
      setTimeout(() => setMsg(''), 3500);
      await load();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '解散群组失败');
    } finally {
      setBusyGroupId(null);
    }
  };

  const sendAnnouncement = async (e: React.FormEvent) => {
    e.preventDefault();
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
      setAnnounceText('');
      const parts: string[] = [];
      const userCount = res.sent_users ?? res.sent_service_users;
      if (typeof userCount === 'number' && userCount > 0) {
        parts.push(`${userCount} 位用户的「777000 官方服务通知」`);
      }
      if (typeof res.sent_groups === 'number' && res.sent_groups > 0) {
        parts.push(`${res.sent_groups} 个群组/频道`);
      }
      setMsg(parts.length > 0 ? `已成功下发系统公告至 ${parts.join(' 及 ')}` : '系统公告已下发');
      setTimeout(() => setMsg(''), 4000);
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : '公告下发失败');
    } finally {
      setSendingAnnounce(false);
    }
  };

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white">群组、频道与话题论坛治理</h2>
          <p className="text-sm text-slate-400">全站群聊/广播频道管控、单群话题论坛开关、一键全员禁言、解散与多通道官方系统公告推送</p>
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

      {/* System announcement broadcaster */}
      <form
        onSubmit={sendAnnouncement}
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <Megaphone className="w-4 h-4 text-sky-400" />
            下发官方系统公告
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
            value={announceText}
            onChange={(e) => setAnnounceText(e.target.value)}
            placeholder={
              deliveryChannel === 'service_777000'
                ? '输入官方服务通知内容，将推送至所有用户的「发电报 服务通知 (777000)」...'
                : '输入系统公告内容，在线成员将实时收到...'
            }
            className="flex-1 min-w-[240px] px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
          />
          <button
            type="submit"
            disabled={sendingAnnounce || !announceText.trim()}
            className="px-4 py-2 rounded-xl bg-[#3390ec] hover:bg-[#2a80d8] text-white text-sm font-semibold cursor-pointer disabled:opacity-50"
          >
            {sendingAnnounce ? '发送中...' : '立即发送公告'}
          </button>
        </div>
      </form>

      {/* Group Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm min-w-[780px]">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">名称 / ID</th>
                <th className="px-4 py-3">类型</th>
                <th className="px-4 py-3">话题论坛</th>
                <th className="px-4 py-3">成员数</th>
                <th className="px-4 py-3">邀请短码</th>
                <th className="px-4 py-3">全员禁言</th>
                <th className="px-4 py-3 text-right">治理操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {groups.map((g) => {
                const isRowBusy = busyGroupId === g.group_id;
                const isForum = g.kind === 'forum';
                const isChannel = g.kind === 'channel';
                return (
                  <tr key={g.group_id} className="hover:bg-slate-800/30">
                    <td className="px-4 py-3">
                      <div className="font-semibold text-white">{g.name}</div>
                      <div className="text-xs font-mono text-slate-500">{g.group_id}</div>
                    </td>
                    <td className="px-4 py-3">
                      <span className="px-2 py-0.5 rounded bg-slate-800 text-xs text-sky-300">
                        {isChannel ? '广播频道' : isForum ? '话题论坛群' : '普通群组'}
                      </span>
                    </td>
                    <td className="px-4 py-3">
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
                          {isRowBusy ? '切换中…' : isForum ? '已开启' : '关闭'}
                        </button>
                      )}
                    </td>
                    <td className="px-4 py-3 text-slate-300">
                      <span className="inline-flex items-center gap-1">
                        <Users className="w-3.5 h-3.5 text-slate-500" />
                        {g.member_count ?? g.member_uids?.length ?? 0}
                      </span>
                    </td>
                    <td className="px-4 py-3 font-mono text-xs text-emerald-400">{g.invite_slug || '-'}</td>
                    <td className="px-4 py-3">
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
                        onClick={() => void dissolveGroup(g)}
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-rose-400 cursor-pointer disabled:opacity-50"
                        title="解散群组"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    </td>
                  </tr>
                );
              })}
              {groups.length === 0 && (
                <tr>
                  <td colSpan={7} className="px-4 py-8 text-center text-slate-500 text-sm">
                    暂无群组或频道
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
}
