import React, { useEffect, useState } from 'react';
import { Megaphone, Trash2, VolumeX, Volume2, RefreshCw, Users } from 'lucide-react';
import { AdminApiClient, AdminGroup } from '../api';

export default function GroupsPage({ client }: { client: AdminApiClient }) {
  const [groups, setGroups] = useState<AdminGroup[]>([]);
  const [loading, setLoading] = useState(true);
  const [announceText, setAnnounceText] = useState('');
  const [targetGroup, setTargetGroup] = useState('');
  const [msg, setMsg] = useState('');

  const load = async () => {
    setLoading(true);
    try {
      const res = await client.listGroups();
      setGroups(res.groups || []);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const toggleMuteAll = async (g: AdminGroup) => {
    await client.updateGroup(g.group_id, { is_muted_all: !g.is_muted_all });
    await load();
  };

  const dissolveGroup = async (g: AdminGroup) => {
    if (!window.confirm(`确认解散「${g.name}」？此操作不可恢复！`)) return;
    await client.deleteGroup(g.group_id);
    await load();
  };

  const sendAnnouncement = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!announceText.trim()) return;
    const res = await client.sendAnnouncement({ group_id: targetGroup || undefined, text: announceText.trim() });
    setAnnounceText('');
    setMsg(`已向 ${res.sent_groups} 个群组/频道下发系统公告`);
    setTimeout(() => setMsg(''), 3000);
  };

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-xl font-bold text-white">群组、频道与话题论坛治理</h2>
          <p className="text-sm text-slate-400">全站群聊/广播频道管控、一键全员禁言、解散与系统公告广播</p>
        </div>
        <button
          onClick={load}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
        >
          <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          刷新
        </button>
      </div>

      {/* System announcement broadcaster */}
      <form
        onSubmit={sendAnnouncement}
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-3"
      >
        <div className="flex items-center gap-2 text-sm font-semibold text-white">
          <Megaphone className="w-4 h-4 text-sky-400" />
          下发系统公告
        </div>
        <div className="flex flex-wrap gap-3">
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
          <input
            value={announceText}
            onChange={(e) => setAnnounceText(e.target.value)}
            placeholder="输入系统公告内容，在线成员将实时收到..."
            className="flex-1 min-w-[240px] px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
          />
          <button
            type="submit"
            className="px-4 py-2 rounded-xl bg-[#3390ec] hover:bg-[#2a80d8] text-white text-sm font-semibold cursor-pointer"
          >
            立即群发公告
          </button>
        </div>
        {msg && <div className="text-xs text-sky-400">{msg}</div>}
      </form>

      {/* Group Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <table className="w-full text-left text-sm">
          <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
            <tr>
              <th className="px-4 py-3">名称 / ID</th>
              <th className="px-4 py-3">类型</th>
              <th className="px-4 py-3">成员数</th>
              <th className="px-4 py-3">邀请短码</th>
              <th className="px-4 py-3">全员禁言</th>
              <th className="px-4 py-3 text-right">治理操作</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-800/70">
            {groups.map((g) => (
              <tr key={g.group_id} className="hover:bg-slate-800/30">
                <td className="px-4 py-3">
                  <div className="font-semibold text-white">{g.name}</div>
                  <div className="text-xs font-mono text-slate-500">{g.group_id}</div>
                </td>
                <td className="px-4 py-3">
                  <span className="px-2 py-0.5 rounded bg-slate-800 text-xs text-sky-300">
                    {g.kind === 'channel' ? '广播频道' : g.kind === 'forum' ? '话题论坛群' : '普通群组'}
                  </span>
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
                <td className="px-4 py-3 text-right space-x-2">
                  <button
                    onClick={() => void toggleMuteAll(g)}
                    className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-amber-300 cursor-pointer"
                    title={g.is_muted_all ? '解除全员禁言' : '开启全员禁言'}
                  >
                    {g.is_muted_all ? <Volume2 className="w-3.5 h-3.5" /> : <VolumeX className="w-3.5 h-3.5" />}
                  </button>
                  <button
                    onClick={() => void dissolveGroup(g)}
                    className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-rose-400 cursor-pointer"
                    title="解散群组"
                  >
                    <Trash2 className="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
            ))}
            {groups.length === 0 && (
              <tr>
                <td colSpan={6} className="px-4 py-8 text-center text-slate-500 text-sm">
                  暂无群组或频道
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}
