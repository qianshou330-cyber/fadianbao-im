import React, { useEffect, useState } from 'react';
import {
  UserPlus,
  Sparkles,
  Search,
  Copy,
  Check,
  Ban,
  CheckCircle2,
  LogOut,
  KeyRound,
  Shield,
  RefreshCw,
} from 'lucide-react';
import { AdminApiClient, AdminGroup, AdminUser, BatchCreatedAccount } from '../api';

interface Props {
  client: AdminApiClient;
  autoOpenBatch?: boolean;
  onConsumedAutoOpen?: () => void;
}

export default function UsersPage({ client, autoOpenBatch, onConsumedAutoOpen }: Props) {
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [query, setQuery] = useState('');
  const [loading, setLoading] = useState(true);
  const [toast, setToast] = useState('');

  // Batch test user modal state
  const [showBatch, setShowBatch] = useState(false);
  const [batchCount, setBatchCount] = useState(2);
  const [batchPrefix, setBatchPrefix] = useState('friend');
  const [batchPassword, setBatchPassword] = useState('');
  const [mutualFriends, setMutualFriends] = useState(true);
  const [createGroup, setCreateGroup] = useState(true);
  const [batchBusy, setBatchBusy] = useState(false);
  const [batchResult, setBatchResult] = useState<{
    accounts: BatchCreatedAccount[];
    shared_group?: AdminGroup;
    ws_url: string;
  } | null>(null);
  const [copiedCard, setCopiedCard] = useState(false);

  // Single create form
  const [showSingle, setShowSingle] = useState(false);
  const [newUser, setNewUser] = useState({ username: '', nickname: '', password: '', role: 'member' });

  const showToast = (msg: string) => {
    setToast(msg);
    setTimeout(() => setToast(''), 3200);
  };

  const load = async (q = query) => {
    setLoading(true);
    try {
      const res = await client.listUsers(q);
      setUsers(res.users || []);
    } catch (e) {
      showToast(`加载失败: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  useEffect(() => {
    if (autoOpenBatch) {
      setShowBatch(true);
      onConsumedAutoOpen?.();
    }
  }, [autoOpenBatch, onConsumedAutoOpen]);

  const runBatchCreate = async () => {
    setBatchBusy(true);
    try {
      const res = await client.batchTestUsers({
        count: batchCount,
        prefix: batchPrefix.trim() || 'friend',
        password: batchPassword.trim() || undefined,
        make_mutual_friends: mutualFriends,
        create_shared_group: createGroup,
      });
      setBatchResult(res);
      await load();
      showToast(`已成功生成 ${res.accounts.length} 个普通测试账号！`);
    } catch (e) {
      showToast(`生成失败: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      setBatchBusy(false);
    }
  };

  const copyShareCard = async () => {
    if (!batchResult) return;
    const webChatUrl = 'https://qianshou330-cyber.github.io/fadianbao-im/';
    const lines = [
      '【发电报 (FaDianBao) 在线联调测试账号】',
      `网页端直达：${webChatUrl}?server=${encodeURIComponent(client.apiBase)}`,
      `服务器 API：${client.apiBase}`,
      `实时 WS：${batchResult.ws_url}`,
      '',
      ...batchResult.accounts.map(
        (a, idx) => `账号 ${idx + 1} (${a.nickname})：用户名 ${a.username}  |  密码 ${a.password}`,
      ),
      batchResult.shared_group ? `\n已自动互加好友并拉入测试群：「${batchResult.shared_group.name}」` : '',
    ];
    await navigator.clipboard.writeText(lines.filter(Boolean).join('\n'));
    setCopiedCard(true);
    setTimeout(() => setCopiedCard(false), 2000);
  };

  const handleSingleCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await client.createUser(newUser);
      setNewUser({ username: '', nickname: '', password: '', role: 'member' });
      setShowSingle(false);
      await load();
      showToast('已创建新账号');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '创建失败');
    }
  };

  const toggleBan = async (u: AdminUser) => {
    const nextStatus = u.status === 'active' ? 'disabled' : 'active';
    const reason = nextStatus === 'disabled' ? window.prompt('请输入禁用原因（可留空）', '管理员停用') ?? '' : '';
    try {
      await client.updateUser(u.uid, { status: nextStatus, disabled_reason: reason });
      await load();
      showToast(nextStatus === 'disabled' ? `已封禁 ${u.username} 并强制下线` : `已解封 ${u.username}`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '操作失败');
    }
  };

  const resetPassword = async (u: AdminUser) => {
    const np = window.prompt(`为 ${u.username} 重置新密码（至少 6 位）：`, 'Fdb123456!');
    if (!np || np.length < 6) return;
    try {
      await client.updateUser(u.uid, { new_password: np });
      showToast(`已重置 ${u.username} 密码`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '重置失败');
    }
  };

  const toggleAdmin = async (u: AdminUser) => {
    if (u.role === 'super_admin') return;
    const nextRole = u.role === 'admin' ? 'member' : 'admin';
    try {
      await client.updateUser(u.uid, { role: nextRole });
      await load();
      showToast(`已将 ${u.username} 角色更新为 ${nextRole}`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '修改角色失败');
    }
  };

  const kickUser = async (u: AdminUser) => {
    try {
      const res = await client.kickUser(u.uid);
      showToast(`已吊销 ${u.username} 全部设备登录（断开 ${res.kicked_sessions} 条在线连接）`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '踢下线失败');
    }
  };

  return (
    <div className="space-y-5">
      {toast && (
        <div className="fixed bottom-5 right-5 z-50 px-4 py-2.5 rounded-xl bg-emerald-600 text-white text-sm font-medium shadow-xl">
          {toast}
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white">用户与测试账号中心</h2>
          <p className="text-sm text-slate-400">支持一键批量生成互为好友的测试号，以及全生命周期封禁、重置密码与踢下线</p>
        </div>
        <div className="flex items-center gap-2">
          <button
            onClick={() => {
              setBatchResult(null);
              setShowBatch(true);
            }}
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-2 cursor-pointer shadow-lg shadow-emerald-600/20"
          >
            <Sparkles className="w-4 h-4" />
            一键生成普通测试账号
          </button>
          <button
            onClick={() => setShowSingle(true)}
            className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
          >
            <UserPlus className="w-4 h-4" />
            新建账号
          </button>
        </div>
      </div>

      {/* Search Bar */}
      <div className="flex items-center gap-2">
        <div className="relative flex-1 max-w-md">
          <Search className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
          <input
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => e.key === 'Enter' && void load(query)}
            placeholder="按用户名、昵称或 UID 检索..."
            className="w-full pl-10 pr-4 py-2 bg-slate-900 border border-slate-800 rounded-xl text-sm text-slate-100 focus:outline-none focus:border-emerald-500"
          />
        </div>
        <button
          onClick={() => void load(query)}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
        >
          <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          搜索
        </button>
      </div>

      {/* Users Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3 font-medium">用户</th>
                <th className="px-4 py-3 font-medium">UID</th>
                <th className="px-4 py-3 font-medium">角色</th>
                <th className="px-4 py-3 font-medium">邀请来源</th>
                <th className="px-4 py-3 font-medium">状态</th>
                <th className="px-4 py-3 font-medium">创建时间</th>
                <th className="px-4 py-3 font-medium text-right">管理操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {users.map((u) => (
                <tr key={u.uid} className="hover:bg-slate-800/30 transition">
                  <td className="px-4 py-3">
                    <div className="font-semibold text-white">{u.nickname || u.username}</div>
                    <div className="text-xs text-slate-400">@{u.username}</div>
                  </td>
                  <td className="px-4 py-3 font-mono text-xs text-slate-400">{u.uid}</td>
                  <td className="px-4 py-3">
                    <span
                      className={`px-2 py-0.5 rounded-md text-xs font-medium ${
                        u.role === 'super_admin'
                          ? 'bg-purple-500/15 text-purple-300 border border-purple-500/25'
                          : u.role === 'admin'
                            ? 'bg-sky-500/15 text-sky-300 border border-sky-500/25'
                            : 'bg-slate-800 text-slate-300'
                      }`}
                    >
                      {u.role === 'super_admin' ? '超级管理员' : u.role === 'admin' ? '管理员' : '普通成员'}
                    </span>
                  </td>
                  <td className="px-4 py-3 text-xs">
                    {u.invited_by_code ? (
                      <span className="px-2 py-0.5 rounded bg-emerald-500/15 text-emerald-300 font-mono">
                        码 {u.invited_by_code}
                      </span>
                    ) : u.role === 'admin' || u.role === 'super_admin' ? (
                      <span className="text-sky-400">管理员（拥有专属码）</span>
                    ) : (
                      <span className="text-slate-500">-</span>
                    )}
                  </td>
                  <td className="px-4 py-3">
                    <span
                      className={`inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-xs font-medium ${
                        u.status === 'active'
                          ? 'bg-emerald-500/15 text-emerald-300'
                          : 'bg-rose-500/15 text-rose-300'
                      }`}
                    >
                      {u.status === 'active' ? '正常' : '已封禁'}
                    </span>
                  </td>
                  <td className="px-4 py-3 text-xs text-slate-400">
                    {new Date(u.created_at).toLocaleString()}
                  </td>
                  <td className="px-4 py-3">
                    <div className="flex items-center justify-end gap-1.5">
                      <button
                        title="重置密码"
                        onClick={() => void resetPassword(u)}
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                      >
                        <KeyRound className="w-3.5 h-3.5" />
                      </button>
                      {u.role !== 'super_admin' && (
                        <>
                          <button
                            title="切换管理员角色"
                            onClick={() => void toggleAdmin(u)}
                            className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-sky-300 cursor-pointer"
                          >
                            <Shield className="w-3.5 h-3.5" />
                          </button>
                          <button
                            title="强制踢下线"
                            onClick={() => void kickUser(u)}
                            className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-amber-300 cursor-pointer"
                          >
                            <LogOut className="w-3.5 h-3.5" />
                          </button>
                          <button
                            title={u.status === 'active' ? '封禁账号' : '解封账号'}
                            onClick={() => void toggleBan(u)}
                            className={`p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 cursor-pointer ${
                              u.status === 'active' ? 'text-rose-400' : 'text-emerald-400'
                            }`}
                          >
                            {u.status === 'active' ? (
                              <Ban className="w-3.5 h-3.5" />
                            ) : (
                              <CheckCircle2 className="w-3.5 h-3.5" />
                            )}
                          </button>
                        </>
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </div>

      {/* Batch Test Account Modal */}
      {showBatch && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-lg bg-slate-900 border border-slate-800 rounded-2xl p-6 shadow-2xl space-y-4">
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-2">
                <Sparkles className="w-5 h-5 text-emerald-400" />
                <h3 className="text-lg font-bold text-white">一键生成普通测试账号（发朋友即刻联调）</h3>
              </div>
              <button onClick={() => setShowBatch(false)} className="text-slate-400 hover:text-white cursor-pointer">
                ✕
              </button>
            </div>

            {!batchResult ? (
              <div className="space-y-3.5">
                <div className="grid grid-cols-2 gap-3">
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">生成数量（推荐 2 个）</label>
                    <input
                      type="number"
                      min={1}
                      max={20}
                      value={batchCount}
                      onChange={(e) => setBatchCount(Number(e.target.value))}
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
                    />
                  </div>
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">用户名前缀</label>
                    <input
                      value={batchPrefix}
                      onChange={(e) => setBatchPrefix(e.target.value)}
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
                    />
                  </div>
                </div>
                <div>
                  <label className="block text-xs text-slate-400 mb-1">统一初始密码（留空则每个账号自动随机高强度密码）</label>
                  <input
                    value={batchPassword}
                    onChange={(e) => setBatchPassword(e.target.value)}
                    placeholder="留空自动生成随机强密码"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
                  />
                </div>
                <label className="flex items-center gap-2 text-sm text-slate-200 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={mutualFriends}
                    onChange={(e) => setMutualFriends(e.target.checked)}
                    className="accent-emerald-500"
                  />
                  自动帮生成的账号互加好友（登录即可见对方）
                </label>
                <label className="flex items-center gap-2 text-sm text-slate-200 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={createGroup}
                    onChange={(e) => setCreateGroup(e.target.checked)}
                    className="accent-emerald-500"
                  />
                  同时拉入 1 个专属在线测试群
                </label>
                <div className="flex justify-end gap-2 pt-2">
                  <button
                    onClick={() => setShowBatch(false)}
                    className="px-4 py-2 rounded-xl bg-slate-800 text-slate-300 text-sm cursor-pointer"
                  >
                    取消
                  </button>
                  <button
                    onClick={() => void runBatchCreate()}
                    disabled={batchBusy}
                    className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold cursor-pointer"
                  >
                    {batchBusy ? '正在生成...' : '立即生成'}
                  </button>
                </div>
              </div>
            ) : (
              <div className="space-y-4">
                <div className="p-4 rounded-xl bg-slate-950 border border-emerald-500/30 space-y-2">
                  <div className="text-xs font-semibold text-emerald-400">
                    已生成 {batchResult.accounts.length} 个普通账号（密码仅显示这一次，请立即复制！）
                  </div>
                  {batchResult.accounts.map((a, i) => (
                    <div
                      key={a.uid}
                      className="flex items-center justify-between text-xs py-1.5 border-b border-slate-800/80 last:border-0"
                    >
                      <span className="text-slate-300">
                        #{i + 1} <strong>{a.username}</strong> ({a.nickname})
                      </span>
                      <code className="px-2 py-0.5 rounded bg-slate-900 text-emerald-300 font-mono">
                        {a.password}
                      </code>
                    </div>
                  ))}
                  {batchResult.shared_group && (
                    <div className="text-xs text-sky-400 pt-1">
                      已自动拉入测试群：{batchResult.shared_group.name}
                    </div>
                  )}
                </div>
                <div className="flex justify-end gap-2">
                  <button
                    onClick={() => void copyShareCard()}
                    className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer"
                  >
                    {copiedCard ? <Check className="w-4 h-4" /> : <Copy className="w-4 h-4" />}
                    {copiedCard ? '已复制完整联调卡片' : '一键复制发给朋友'}
                  </button>
                  <button
                    onClick={() => setShowBatch(false)}
                    className="px-4 py-2 rounded-xl bg-slate-800 text-slate-200 text-sm cursor-pointer"
                  >
                    完成
                  </button>
                </div>
              </div>
            )}
          </div>
        </div>
      )}

      {/* Single User Modal */}
      {showSingle && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <form
            onSubmit={handleSingleCreate}
            className="w-full max-w-md bg-slate-900 border border-slate-800 rounded-2xl p-6 space-y-4 shadow-2xl"
          >
            <h3 className="text-lg font-bold text-white">新建用户账号</h3>
            <input
              required
              placeholder="用户名 (如 alice)"
              value={newUser.username}
              onChange={(e) => setNewUser({ ...newUser, username: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
            <input
              placeholder="显示昵称"
              value={newUser.nickname}
              onChange={(e) => setNewUser({ ...newUser, nickname: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
            <input
              required
              minLength={6}
              type="password"
              placeholder="初始密码（至少 6 位）"
              value={newUser.password}
              onChange={(e) => setNewUser({ ...newUser, password: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
            <select
              value={newUser.role}
              onChange={(e) => setNewUser({ ...newUser, role: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="member">普通成员 (member)</option>
              <option value="admin">管理员 (admin)</option>
            </select>
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setShowSingle(false)}
                className="px-4 py-2 rounded-xl bg-slate-800 text-slate-300 text-sm cursor-pointer"
              >
                取消
              </button>
              <button
                type="submit"
                className="px-4 py-2 rounded-xl bg-emerald-600 text-white text-sm font-semibold cursor-pointer"
              >
                创建
              </button>
            </div>
          </form>
        </div>
      )}
    </div>
  );
}
