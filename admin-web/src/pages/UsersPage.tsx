import React, { useEffect, useMemo, useState } from 'react';
import {
  UserPlus,
  ShieldPlus,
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
  Trash2,
  Pencil,
  Eye,
  EyeOff,
  Dices,
} from 'lucide-react';
import { AdminApiClient, AdminGroup, AdminUser, BatchCreatedAccount } from '../api';

interface Props {
  client: AdminApiClient;
  currentUserRole?: string;
  autoOpenBatch?: boolean;
  onConsumedAutoOpen?: () => void;
}

type RoleFilter = 'all' | 'admins' | 'members' | 'disabled';

interface CreatedCredentialCard {
  user: AdminUser;
  password: string;
  personalInviteCode?: string;
  boundAdminLabel?: string;
  joinedGroupName?: string;
}

function generateStrongPassword(length = 12): string {
  const upper = 'ABCDEFGHJKLMNPQRSTUVWXYZ';
  const lower = 'abcdefghijkmnopqrstuvwxyz';
  const digits = '23456789';
  const symbols = '!@#$%';
  const all = upper + lower + digits + symbols;
  const pick = (pool: string) => pool[Math.floor(Math.random() * pool.length)];
  const chars = [pick(upper), pick(lower), pick(digits), pick(symbols)];
  while (chars.length < length) {
    chars.push(pick(all));
  }
  for (let i = chars.length - 1; i > 0; i -= 1) {
    const j = Math.floor(Math.random() * (i + 1));
    [chars[i], chars[j]] = [chars[j], chars[i]];
  }
  return chars.join('');
}

export default function UsersPage({ client, currentUserRole, autoOpenBatch, onConsumedAutoOpen }: Props) {
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [groups, setGroups] = useState<AdminGroup[]>([]);
  const [query, setQuery] = useState('');
  const [roleFilter, setRoleFilter] = useState<RoleFilter>('all');
  const [loading, setLoading] = useState(true);
  const [toast, setToast] = useState('');
  const [copiedCodeUid, setCopiedCodeUid] = useState('');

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

  // Single create modal state (explicitly supports normal member & admin/super_admin)
  const [showSingle, setShowSingle] = useState(false);
  const [singleBusy, setSingleBusy] = useState(false);
  const [showPassword, setShowPassword] = useState(true);
  const [newUser, setNewUser] = useState({
    username: '',
    nickname: '',
    password: '',
    role: 'member',
    phone: '',
    bio: '',
    bind_admin_uid: '',
    join_group_id: '',
  });
  const [createdCard, setCreatedCard] = useState<CreatedCredentialCard | null>(null);
  const [copiedSingleCard, setCopiedSingleCard] = useState(false);

  const showToast = (msg: string) => {
    setToast(msg);
    window.setTimeout(() => setToast(''), 3400);
  };

  const load = async (q = query) => {
    setLoading(true);
    try {
      const [userRes, groupRes] = await Promise.all([
        client.listUsers(q),
        client.listGroups('').catch(() => ({ groups: [] as AdminGroup[] })),
      ]);
      setUsers(userRes.users || []);
      setGroups(groupRes.groups || []);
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

  const adminUsers = useMemo(
    () => users.filter((u) => u.role === 'admin' || u.role === 'super_admin'),
    [users],
  );

  const counts = useMemo(() => {
    let admins = 0;
    let members = 0;
    let disabled = 0;
    for (const u of users) {
      if (u.role === 'admin' || u.role === 'super_admin') admins += 1;
      else members += 1;
      if (u.status !== 'active') disabled += 1;
    }
    return { all: users.length, admins, members, disabled };
  }, [users]);

  const filteredUsers = useMemo(() => {
    return users.filter((u) => {
      if (roleFilter === 'admins') return u.role === 'admin' || u.role === 'super_admin';
      if (roleFilter === 'members') return u.role !== 'admin' && u.role !== 'super_admin';
      if (roleFilter === 'disabled') return u.status !== 'active';
      return true;
    });
  }, [users, roleFilter]);

  const openSingleModal = (presetRole: 'member' | 'admin') => {
    setCreatedCard(null);
    setCopiedSingleCard(false);
    setShowPassword(true);
    setNewUser({
      username: '',
      nickname: '',
      password: generateStrongPassword(12),
      role: presetRole,
      phone: '',
      bio: '',
      bind_admin_uid: '',
      join_group_id: '',
    });
    setShowSingle(true);
  };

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
    const lines = [
      '【发电报 (FaDianBao) 在线联调测试账号】',
      `服务器地址：${client.apiBase}`,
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

  const copySingleCredentialCard = async () => {
    if (!createdCard) return;
    const roleLabel =
      createdCard.user.role === 'super_admin'
        ? '超级管理员'
        : createdCard.user.role === 'admin'
          ? '管理员'
          : '普通成员';
    const lines = [
      `【发电报 (FaDianBao) ${roleLabel}账号凭据】`,
      `服务器地址：${client.apiBase}`,
      `用户名：${createdCard.user.username}`,
      `昵称：${createdCard.user.nickname || createdCard.user.username}`,
      `初始密码：${createdCard.password}`,
      createdCard.personalInviteCode ? `专属 6 位管理员邀请码：${createdCard.personalInviteCode}` : '',
      createdCard.boundAdminLabel ? `已自动绑定归属管理员：${createdCard.boundAdminLabel}` : '',
      createdCard.joinedGroupName ? `已自动拉入群组：${createdCard.joinedGroupName}` : '',
    ];
    await navigator.clipboard.writeText(lines.filter(Boolean).join('\n'));
    setCopiedSingleCard(true);
    setTimeout(() => setCopiedSingleCard(false), 2000);
  };

  const copyInviteCode = async (uid: string, code: string) => {
    await navigator.clipboard.writeText(code);
    setCopiedCodeUid(uid);
    showToast(`已复制 6 位邀请码：${code}`);
    setTimeout(() => setCopiedCodeUid(''), 1800);
  };

  const handleSingleCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    setSingleBusy(true);
    try {
      const payload: {
        username: string;
        nickname: string;
        password: string;
        role: string;
        phone?: string;
        bio?: string;
        bind_admin_uid?: string;
        join_group_id?: string;
      } = {
        username: newUser.username.trim(),
        nickname: newUser.nickname.trim() || newUser.username.trim(),
        password: newUser.password,
        role: newUser.role,
      };
      if (newUser.phone.trim()) payload.phone = newUser.phone.trim();
      if (newUser.bio.trim()) payload.bio = newUser.bio.trim();
      if (newUser.role === 'member' && newUser.bind_admin_uid) {
        payload.bind_admin_uid = newUser.bind_admin_uid;
      }
      if (newUser.join_group_id) {
        payload.join_group_id = newUser.join_group_id;
      }

      const res = await client.createUser(payload);
      const boundAdmin = adminUsers.find((a) => a.uid === newUser.bind_admin_uid);
      const joinedGroup = groups.find((g) => g.group_id === newUser.join_group_id);
      setCreatedCard({
        user: res.user,
        password: res.initial_password || newUser.password,
        personalInviteCode: res.personal_invite_code || res.user.personal_invite_code,
        boundAdminLabel: boundAdmin ? `${boundAdmin.nickname || boundAdmin.username} (@${boundAdmin.username})` : undefined,
        joinedGroupName: joinedGroup?.name,
      });
      await load();
      showToast(
        res.user.role === 'admin' || res.user.role === 'super_admin'
          ? `已创建管理员 @${res.user.username}（已自动签发 6 位专属邀请码）`
          : `已创建普通账号 @${res.user.username}`,
      );
    } catch (err) {
      showToast(err instanceof Error ? err.message : '创建失败');
    } finally {
      setSingleBusy(false);
    }
  };

  const editNickname = async (u: AdminUser) => {
    const nextNick = window.prompt(`修改 @${u.username} 的显示昵称：`, u.nickname || u.username);
    if (nextNick === null) return;
    const trimmed = nextNick.trim();
    if (!trimmed || trimmed === u.nickname) return;
    try {
      await client.updateUser(u.uid, { nickname: trimmed });
      await load();
      showToast(`已将 @${u.username} 昵称更新为「${trimmed}」`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '修改昵称失败');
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
    const np = window.prompt(`为 ${u.username} 重置新密码（至少 6 位）：`, generateStrongPassword(10));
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
      showToast(
        nextRole === 'admin'
          ? `已将 @${u.username} 升级为管理员并签发专属邀请码`
          : `已将 @${u.username} 降级为普通成员`,
      );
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

  const deleteUser = async (u: AdminUser) => {
    if (u.role === 'super_admin') return;
    const confirmed = window.confirm(
      `确认永久删除账号「${u.nickname || u.username} (@${u.username})」？\n将立即踢出其所有在线会话，该操作不可撤销。`,
    );
    if (!confirmed) return;
    try {
      await client.deleteUser(u.uid);
      await load();
      showToast(`已永久删除账号 @${u.username}`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除账号失败');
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
          <h2 className="text-xl font-bold text-white">用户与管理员账号中心</h2>
          <p className="text-sm text-slate-400">
            独立新增普通成员或管理员（自动签发 6 位专属邀请码），支持绑定归属客服、自动拉群及全生命周期风控
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            data-action="create-member"
            onClick={() => openSingleModal('member')}
            className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer shadow-lg shadow-sky-600/20"
          >
            <UserPlus className="w-4 h-4" />
            + 新增普通账号
          </button>
          <button
            data-action="create-admin"
            onClick={() => openSingleModal('admin')}
            className="px-3.5 py-2 rounded-xl bg-indigo-600 hover:bg-indigo-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer shadow-lg shadow-indigo-600/20"
          >
            <ShieldPlus className="w-4 h-4" />
            + 新增管理员账号
          </button>
          <button
            data-action="batch-test"
            onClick={() => {
              setBatchResult(null);
              setShowBatch(true);
            }}
            className="px-3.5 py-2 rounded-xl bg-emerald-600/90 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer shadow-lg shadow-emerald-600/20"
          >
            <Sparkles className="w-4 h-4" />
            一键批量生成测试号
          </button>
        </div>
      </div>

      {/* Role Filter Tabs + Search Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-1.5 bg-slate-900/90 border border-slate-800 p-1 rounded-xl">
          {(
            [
              { key: 'all', label: '全部', count: counts.all },
              { key: 'admins', label: '管理员', count: counts.admins },
              { key: 'members', label: '普通成员', count: counts.members },
              { key: 'disabled', label: '已封禁', count: counts.disabled },
            ] as const
          ).map((tab) => {
            const active = roleFilter === tab.key;
            return (
              <button
                key={tab.key}
                type="button"
                onClick={() => setRoleFilter(tab.key)}
                className={`px-3 py-1.5 rounded-lg text-xs font-medium transition cursor-pointer inline-flex items-center gap-1.5 ${
                  active
                    ? 'bg-sky-500/20 text-sky-300 border border-sky-500/30'
                    : 'text-slate-400 hover:text-slate-200 border border-transparent'
                }`}
              >
                <span>{tab.label}</span>
                <span className="px-1.5 py-0.5 rounded bg-slate-950/70 text-[10px] text-slate-300">
                  {tab.count}
                </span>
              </button>
            );
          })}
        </div>

        <div className="flex items-center gap-2 flex-1 max-w-md">
          <div className="relative flex-1">
            <Search className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              onKeyDown={(e) => e.key === 'Enter' && void load(query)}
              placeholder="按用户名、昵称或 UID 检索..."
              className="w-full pl-10 pr-4 py-2 bg-slate-900 border border-slate-800 rounded-xl text-sm text-slate-100 focus:outline-none focus:border-sky-500"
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
                <th className="px-4 py-3 font-medium">专属邀请码 / 邀请来源</th>
                <th className="px-4 py-3 font-medium">状态</th>
                <th className="px-4 py-3 font-medium">创建时间</th>
                <th className="px-4 py-3 font-medium text-right">管理操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {filteredUsers.map((u) => {
                const isAdminRole = u.role === 'admin' || u.role === 'super_admin';
                return (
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
                      {isAdminRole && u.personal_invite_code ? (
                        <button
                          type="button"
                          onClick={() => void copyInviteCode(u.uid, u.personal_invite_code!)}
                          title="点击复制 6 位管理员专属邀请码"
                          className="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-lg bg-sky-500/15 hover:bg-sky-500/25 border border-sky-500/30 text-sky-300 font-mono font-semibold cursor-pointer"
                        >
                          <span>专属码 {u.personal_invite_code}</span>
                          {copiedCodeUid === u.uid ? (
                            <Check className="w-3 h-3 text-emerald-300" />
                          ) : (
                            <Copy className="w-3 h-3 opacity-80" />
                          )}
                        </button>
                      ) : u.invited_by_code ? (
                        <span className="px-2 py-0.5 rounded bg-emerald-500/15 text-emerald-300 font-mono">
                          来源码 {u.invited_by_code}
                        </span>
                      ) : isAdminRole ? (
                        <span className="text-sky-400">管理员</span>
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
                          title="编辑昵称"
                          onClick={() => void editNickname(u)}
                          className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                        >
                          <Pencil className="w-3.5 h-3.5" />
                        </button>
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
                              title={u.role === 'admin' ? '降级为普通成员' : '升级为管理员'}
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
                            <button
                              title="永久删除账号"
                              onClick={() => void deleteUser(u)}
                              className="p-1.5 rounded-lg bg-slate-800 hover:bg-rose-500/20 text-slate-400 hover:text-rose-300 cursor-pointer"
                            >
                              <Trash2 className="w-3.5 h-3.5" />
                            </button>
                          </>
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })}
              {filteredUsers.length === 0 && !loading && (
                <tr>
                  <td colSpan={7} className="px-4 py-10 text-center text-xs text-slate-500">
                    当前筛选条件下暂无匹配账号
                  </td>
                </tr>
              )}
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
                <h3 className="text-lg font-bold text-white">一键批量生成普通测试账号</h3>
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

      {/* Single Create User / Admin Modal + Credential Share Card */}
      {showSingle && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-lg bg-slate-900 border border-slate-800 rounded-2xl p-6 shadow-2xl space-y-4">
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-2">
                {newUser.role === 'admin' || newUser.role === 'super_admin' ? (
                  <ShieldPlus className="w-5 h-5 text-indigo-400" />
                ) : (
                  <UserPlus className="w-5 h-5 text-sky-400" />
                )}
                <h3 className="text-lg font-bold text-white">
                  {createdCard
                    ? '账号已创建 · 凭据卡片'
                    : newUser.role === 'admin' || newUser.role === 'super_admin'
                      ? '新增管理员账号'
                      : '新增普通成员账号'}
                </h3>
              </div>
              <button
                type="button"
                onClick={() => setShowSingle(false)}
                className="text-slate-400 hover:text-white cursor-pointer"
              >
                ✕
              </button>
            </div>

            {!createdCard ? (
              <form onSubmit={handleSingleCreate} className="space-y-3.5">
                {/* Role selector cards */}
                <div className="grid grid-cols-2 gap-2.5">
                  <button
                    type="button"
                    onClick={() => setNewUser({ ...newUser, role: 'member' })}
                    className={`p-3 rounded-xl border text-left transition cursor-pointer ${
                      newUser.role === 'member'
                        ? 'bg-sky-500/15 border-sky-500/40 text-sky-200'
                        : 'bg-slate-950/60 border-slate-800 text-slate-400 hover:border-slate-700'
                    }`}
                  >
                    <div className="text-xs font-semibold flex items-center gap-1.5">
                      <UserPlus className="w-3.5 h-3.5" />
                      普通成员账号
                    </div>
                    <div className="text-[11px] opacity-80 mt-0.5">受后台 48 项功能开关管控</div>
                  </button>
                  <button
                    type="button"
                    onClick={() => setNewUser({ ...newUser, role: 'admin', bind_admin_uid: '' })}
                    className={`p-3 rounded-xl border text-left transition cursor-pointer ${
                      newUser.role === 'admin' || newUser.role === 'super_admin'
                        ? 'bg-indigo-500/15 border-indigo-500/40 text-indigo-200'
                        : 'bg-slate-950/60 border-slate-800 text-slate-400 hover:border-slate-700'
                    }`}
                  >
                    <div className="text-xs font-semibold flex items-center gap-1.5">
                      <ShieldPlus className="w-3.5 h-3.5" />
                      管理员账号
                    </div>
                    <div className="text-[11px] opacity-80 mt-0.5">自动生成 6 位专属邀请码 + 可登后台</div>
                  </button>
                </div>

                {currentUserRole === 'super_admin' && (newUser.role === 'admin' || newUser.role === 'super_admin') && (
                  <label className="flex items-center gap-2 text-xs text-purple-300 bg-purple-500/10 border border-purple-500/25 rounded-xl px-3 py-2 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={newUser.role === 'super_admin'}
                      onChange={(e) =>
                        setNewUser({ ...newUser, role: e.target.checked ? 'super_admin' : 'admin' })
                      }
                      className="accent-purple-500"
                    />
                    授予最高「超级管理员 (super_admin)」权限（允许创建/管理其他超管）
                  </label>
                )}

                <div className="grid grid-cols-2 gap-3">
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">登录用户名 *</label>
                    <input
                      required
                      placeholder="如 kefu01 或 alice"
                      value={newUser.username}
                      onChange={(e) => setNewUser({ ...newUser, username: e.target.value })}
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                    />
                  </div>
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">显示昵称</label>
                    <input
                      placeholder="留空默认与用户名一致"
                      value={newUser.nickname}
                      onChange={(e) => setNewUser({ ...newUser, nickname: e.target.value })}
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                    />
                  </div>
                </div>

                <div>
                  <label className="block text-xs text-slate-400 mb-1">初始密码（至少 6 位）*</label>
                  <div className="flex items-center gap-2">
                    <div className="relative flex-1">
                      <input
                        required
                        minLength={6}
                        type={showPassword ? 'text' : 'password'}
                        placeholder="初始密码（至少 6 位）"
                        value={newUser.password}
                        onChange={(e) => setNewUser({ ...newUser, password: e.target.value })}
                        className="w-full pl-3 pr-9 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm font-mono text-white focus:outline-none focus:border-sky-500"
                      />
                      <button
                        type="button"
                        onClick={() => setShowPassword((v) => !v)}
                        title={showPassword ? '隐藏密码' : '显示密码'}
                        className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-white cursor-pointer"
                      >
                        {showPassword ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
                      </button>
                    </div>
                    <button
                      type="button"
                      onClick={() => setNewUser({ ...newUser, password: generateStrongPassword(12) })}
                      className="px-3 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer shrink-0"
                    >
                      <Dices className="w-3.5 h-3.5" />
                      随机强密码
                    </button>
                  </div>
                </div>

                {newUser.role === 'member' && (
                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 pt-1">
                    <div>
                      <label className="block text-xs text-slate-400 mb-1">自动绑定归属管理员（互加好友）</label>
                      <select
                        value={newUser.bind_admin_uid}
                        onChange={(e) => setNewUser({ ...newUser, bind_admin_uid: e.target.value })}
                        className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white"
                      >
                        <option value="">不自动绑定</option>
                        {adminUsers.map((a) => (
                          <option key={a.uid} value={a.uid}>
                            {a.nickname || a.username} (@{a.username})
                          </option>
                        ))}
                      </select>
                    </div>
                    <div>
                      <label className="block text-xs text-slate-400 mb-1">创建后自动拉入群组（可选）</label>
                      <select
                        value={newUser.join_group_id}
                        onChange={(e) => setNewUser({ ...newUser, join_group_id: e.target.value })}
                        className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white"
                      >
                        <option value="">不自动进群</option>
                        {groups.map((g) => (
                          <option key={g.group_id} value={g.group_id}>
                            {g.name} ({g.member_count || 0}人)
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>
                )}

                {newUser.role !== 'member' && groups.length > 0 && (
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">创建后自动拉入群组（可选）</label>
                    <select
                      value={newUser.join_group_id}
                      onChange={(e) => setNewUser({ ...newUser, join_group_id: e.target.value })}
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white"
                    >
                      <option value="">不自动进群</option>
                      {groups.map((g) => (
                        <option key={g.group_id} value={g.group_id}>
                          {g.name} ({g.member_count || 0}人)
                        </option>
                      ))}
                    </select>
                  </div>
                )}

                <div className="flex justify-end gap-2 pt-2">
                  <button
                    type="button"
                    onClick={() => setShowSingle(false)}
                    className="px-4 py-2 rounded-xl bg-slate-800 text-slate-300 text-sm cursor-pointer"
                  >
                    取消
                  </button>
                  <button
                    type="submit"
                    disabled={singleBusy}
                    className={`px-4 py-2 rounded-xl text-white text-sm font-semibold cursor-pointer ${
                      newUser.role === 'member'
                        ? 'bg-sky-600 hover:bg-sky-500'
                        : 'bg-indigo-600 hover:bg-indigo-500'
                    }`}
                  >
                    {singleBusy
                      ? '正在创建...'
                      : newUser.role === 'member'
                        ? '立即创建普通账号'
                        : '立即创建管理员账号'}
                  </button>
                </div>
              </form>
            ) : (
              <div className="space-y-4">
                <div className="p-4 rounded-xl bg-slate-950 border border-emerald-500/30 space-y-2.5 text-xs">
                  <div className="text-emerald-400 font-semibold">
                    账号创建成功！初始密码仅展示这一次，请立即复制发送给对应人员：
                  </div>
                  <div className="grid grid-cols-2 gap-2 pt-1">
                    <div className="text-slate-400">角色身份</div>
                    <div className="text-white font-semibold">
                      {createdCard.user.role === 'super_admin'
                        ? '超级管理员'
                        : createdCard.user.role === 'admin'
                          ? '管理员'
                          : '普通成员'}
                    </div>
                    <div className="text-slate-400">登录用户名</div>
                    <div className="font-mono text-white font-semibold">{createdCard.user.username}</div>
                    <div className="text-slate-400">显示昵称</div>
                    <div className="text-white">{createdCard.user.nickname || createdCard.user.username}</div>
                    <div className="text-slate-400">初始密码</div>
                    <div>
                      <code className="px-2 py-0.5 rounded bg-slate-900 text-emerald-300 font-mono">
                        {createdCard.password}
                      </code>
                    </div>
                    {createdCard.personalInviteCode && (
                      <>
                        <div className="text-slate-400">专属 6 位邀请码</div>
                        <div>
                          <code className="px-2 py-0.5 rounded bg-sky-500/15 border border-sky-500/30 text-sky-300 font-mono font-bold tracking-wider">
                            {createdCard.personalInviteCode}
                          </code>
                        </div>
                      </>
                    )}
                    {createdCard.boundAdminLabel && (
                      <>
                        <div className="text-slate-400">绑定归属管理员</div>
                        <div className="text-sky-300">{createdCard.boundAdminLabel}</div>
                      </>
                    )}
                    {createdCard.joinedGroupName && (
                      <>
                        <div className="text-slate-400">已自动拉入群组</div>
                        <div className="text-sky-300">{createdCard.joinedGroupName}</div>
                      </>
                    )}
                  </div>
                </div>
                <div className="flex justify-end gap-2">
                  <button
                    type="button"
                    onClick={() => void copySingleCredentialCard()}
                    className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer"
                  >
                    {copiedSingleCard ? <Check className="w-4 h-4" /> : <Copy className="w-4 h-4" />}
                    {copiedSingleCard ? '已复制完整凭据卡' : '一键复制凭据卡片'}
                  </button>
                  <button
                    type="button"
                    onClick={() => setShowSingle(false)}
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
    </div>
  );
}
