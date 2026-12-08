import React, { useEffect, useState } from 'react';
import {
  Shield,
  Ticket,
  Smile,
  Rocket,
  Network,
  ScrollText,
  Plus,
  Trash2,
  Save,
  Copy,
  Check,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminAuditLog,
  AdminUser,
  AppRelease,
  InviteCode,
  StickerPack,
  SystemSettings,
} from '../api';

export function PoliciesPage({ client }: { client: AdminApiClient }) {
  const [settings, setSettings] = useState<SystemSettings>({
    registration_mode: 'invite_only',
    anti_recall_policy: 'all_users',
    broadcast_policy: 'all_users',
    invite_greeting_template: '用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了',
  });
  const [invites, setInvites] = useState<InviteCode[]>([]);
  const [admins, setAdmins] = useState<AdminUser[]>([]);
  const [ownerUid, setOwnerUid] = useState('');
  const [customCode, setCustomCode] = useState('');
  const [maxUses, setMaxUses] = useState(999999);
  const [savedMsg, setSavedMsg] = useState('');
  const [copiedCode, setCopiedCode] = useState('');

  const load = async () => {
    const [s, inv, uRes] = await Promise.all([
      client.getSettings(),
      client.listInvites(),
      client.listUsers('', 200),
    ]);
    setSettings({
      ...s.settings,
      invite_greeting_template:
        s.settings.invite_greeting_template ||
        '用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了',
    });
    setInvites(inv.invites || []);
    const adminList = (uRes.users || []).filter(
      (u) => (u.role === 'admin' || u.role === 'super_admin') && u.status === 'active',
    );
    setAdmins(adminList);
    if (!ownerUid && adminList.length > 0) {
      setOwnerUid(adminList[0].uid);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const saveSettings = async () => {
    await client.updateSettings(settings);
    setSavedMsg('全局安全策略与自动打招呼文案已保存并实时生效！');
    setTimeout(() => setSavedMsg(''), 2500);
  };

  const genInvite = async () => {
    await client.createInvite(maxUses, ownerUid || undefined, customCode.trim() || undefined);
    setCustomCode('');
    await load();
  };

  const copyCode = async (code: string) => {
    try {
      await navigator.clipboard.writeText(code);
      setCopiedCode(code);
      setTimeout(() => setCopiedCode(''), 1800);
    } catch {
      // ignore clipboard errors
    }
  };

  const greetingPreview = (
    settings.invite_greeting_template ||
    '用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了'
  )
    .replaceAll('{nickname}', '华姐')
    .replaceAll('{username}', 'huajie')
    .replaceAll('{code}', invites[0]?.code || '457219');

  return (
    <div className="space-y-6">
      <h2 className="text-xl font-bold text-white">全局安全策略与管理员专属邀请码中心</h2>
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-white">
          <Shield className="w-4 h-4 text-emerald-400" />
          权限与合规策略
        </div>
        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">用户注册模式</label>
            <select
              value={settings.registration_mode}
              onChange={(e) => setSettings({ ...settings, registration_mode: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="invite_only">仅管理员邀请码注册（推荐）</option>
              <option value="open">开放注册（填邀请码仍自动加管理员）</option>
              <option value="admin_only">关闭自助注册（仅管理员开号）</option>
            </select>
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">防撤回原文可见策略</label>
            <select
              value={settings.anti_recall_policy}
              onChange={(e) => setSettings({ ...settings, anti_recall_policy: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="all_users">全员可见撤回原文（强留存）</option>
              <option value="admins_only">仅管理员与后台可见原文</option>
            </select>
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">快捷群发台权限</label>
            <select
              value={settings.broadcast_policy}
              onChange={(e) => setSettings({ ...settings, broadcast_policy: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="all_users">全员可用</option>
              <option value="admins_only">仅管理员可用</option>
            </select>
          </div>
        </div>
        <div>
          <label className="block text-xs text-slate-400 mb-1.5">
            邀请码注册成功自动打招呼文案（支持 {'{nickname}'}、{'{username}'}、{'{code}'}）
          </label>
          <input
            type="text"
            value={settings.invite_greeting_template || ''}
            onChange={(e) =>
              setSettings({ ...settings, invite_greeting_template: e.target.value })
            }
            placeholder="用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了"
            className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
          />
          <div className="mt-1.5 text-xs text-slate-400">
            实时预览：<span className="text-emerald-300">{greetingPreview}</span>
          </div>
        </div>
        <div className="flex items-center gap-3">
          <button
            onClick={() => void saveSettings()}
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer"
          >
            <Save className="w-4 h-4" />
            保存策略
          </button>
          {savedMsg && <span className="text-xs text-emerald-400">{savedMsg}</span>}
        </div>
      </div>

      {/* Admin-only Invite Codes */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white">
              <Ticket className="w-4 h-4 text-sky-400" />
              管理员专属邀请码管理（仅管理员拥有，普通用户无邀请码）
            </div>
            <div className="text-xs text-slate-400 mt-0.5">
              普通用户凭指定管理员的邀请码注册后，系统会自动双向添加该管理员为好友并立即发送打招呼消息。
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <select
              value={ownerUid}
              onChange={(e) => setOwnerUid(e.target.value)}
              className="px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            >
              {admins.map((a) => (
                <option key={a.uid} value={a.uid}>
                  归属管理员：{a.nickname || a.username} (@{a.username})
                </option>
              ))}
            </select>
            <input
              type="text"
              value={customCode}
              onChange={(e) => setCustomCode(e.target.value)}
              placeholder="留空随机6位数字"
              className="w-36 px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            />
            <input
              type="number"
              min={1}
              max={999999}
              value={maxUses}
              onChange={(e) => setMaxUses(Number(e.target.value))}
              title="最大使用次数"
              className="w-24 px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            />
            <button
              onClick={() => void genInvite()}
              className="px-3.5 py-1.5 rounded-lg bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1 cursor-pointer"
            >
              <Plus className="w-3.5 h-3.5" />
              生成管理员邀请码
            </button>
          </div>
        </div>
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-3">
          {invites.map((inv) => (
            <div
              key={inv.code}
              className="p-3.5 rounded-xl bg-slate-950 border border-slate-800 flex items-center justify-between gap-2"
            >
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="font-mono text-base font-bold text-emerald-400 tracking-wider">
                    {inv.code}
                  </span>
                  <button
                    onClick={() => void copyCode(inv.code)}
                    title="复制邀请码"
                    className="p-1 rounded bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                  >
                    {copiedCode === inv.code ? (
                      <Check className="w-3 h-3 text-emerald-400" />
                    ) : (
                      <Copy className="w-3 h-3" />
                    )}
                  </button>
                </div>
                <div className="text-xs text-sky-300 mt-0.5 truncate">
                  归属管理员：{inv.owner_nickname || inv.owner_username || inv.created_by}
                </div>
                <div className="text-xs text-slate-500">
                  已邀请 {inv.used_count} / {inv.max_uses >= 999999 ? '不限' : inv.max_uses}
                </div>
              </div>
              <button
                onClick={async () => {
                  await client.toggleInvite(inv.code, !inv.enabled);
                  await load();
                }}
                className={`px-2.5 py-1 rounded-lg text-xs font-medium cursor-pointer shrink-0 ${
                  inv.enabled
                    ? 'bg-emerald-500/15 text-emerald-300'
                    : 'bg-rose-500/15 text-rose-300'
                }`}
              >
                {inv.enabled ? '生效中' : '已停用'}
              </button>
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}

export function StickersPage({ client }: { client: AdminApiClient }) {
  const [packs, setPacks] = useState<StickerPack[]>([]);
  const [title, setTitle] = useState('');
  const [emoji, setEmoji] = useState('🎉');
  const [mediaUrl, setMediaUrl] = useState('');

  const load = async () => {
    const res = await client.listStickers();
    setPacks(res.packs || []);
  };
  useEffect(() => {
    void load();
  }, [client]);

  const addPack = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!title.trim()) return;
    await client.upsertStickerPack({
      title: title.trim(),
      is_public: true,
      items: mediaUrl.trim()
        ? [{ id: `st_${Date.now()}`, emoji, format: mediaUrl.endsWith('.tgs') ? 'tgs' : 'webp', media_url: mediaUrl.trim() }]
        : [],
    });
    setTitle('');
    setMediaUrl('');
    await load();
  };

  return (
    <div className="space-y-5">
      <h2 className="text-xl font-bold text-white flex items-center gap-2">
        <Smile className="w-5 h-5 text-amber-400" />
        全站公共贴纸包管理
      </h2>
      <form onSubmit={addPack} className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 flex flex-wrap gap-3">
        <input
          value={title}
          onChange={(e) => setTitle(e.target.value)}
          placeholder="贴纸包名称（如：团队专属动效包）"
          className="px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white flex-1 min-w-[200px]"
        />
        <input
          value={emoji}
          onChange={(e) => setEmoji(e.target.value)}
          className="w-16 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-center text-white"
        />
        <input
          value={mediaUrl}
          onChange={(e) => setMediaUrl(e.target.value)}
          placeholder="首枚 .tgs / .webp 贴纸 URL（可选）"
          className="px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white flex-1 min-w-[220px]"
        />
        <button className="px-4 py-2 rounded-xl bg-emerald-600 text-white text-sm font-semibold cursor-pointer">
          发布全员同步贴纸包
        </button>
      </form>

      <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
        {packs.map((p) => (
          <div key={p.pack_id} className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex items-center justify-between">
            <div>
              <div className="font-semibold text-white">{p.title}</div>
              <div className="text-xs text-slate-400">
                ID: {p.pack_id} · 共 {p.items?.length ?? 0} 枚贴纸 · {p.is_public ? '全站可见' : '私有'}
              </div>
            </div>
            <button
              onClick={async () => {
                await client.deleteStickerPack(p.pack_id);
                await load();
              }}
              className="p-2 rounded-lg bg-slate-800 hover:bg-slate-700 text-rose-400 cursor-pointer"
            >
              <Trash2 className="w-4 h-4" />
            </button>
          </div>
        ))}
        {packs.length === 0 && (
          <div className="col-span-2 p-8 text-center text-slate-500 bg-slate-900/50 border border-slate-800 rounded-2xl text-sm">
            客户端已内置 30 枚高清矢量动态贴纸；此处可发布额外云端同步公共贴纸包。
          </div>
        )}
      </div>
    </div>
  );
}

export function ReleasesPage({ client }: { client: AdminApiClient }) {
  const [releases, setReleases] = useState<AppRelease[]>([]);
  const [notice, setNotice] = useState('');
  const [form, setForm] = useState({
    platform: 'windows',
    version_name: '3.4.1',
    version_code: 30401,
    download_url: '',
    fallback_url: '',
    sha256: '',
    changelog: '',
    force_update: false,
  });

  const load = async () => {
    const res = await client.listReleases();
    setReleases(res.releases || []);
  };
  useEffect(() => {
    void load();
  }, [client]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    await client.createRelease(form);
    setNotice(`已发布 ${form.platform} v${form.version_name}，并向全网在线客户端实时推送底部「更新 发电报」提示条！`);
    setForm({ ...form, download_url: '', fallback_url: '', sha256: '', changelog: '' });
    await load();
  };

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-xl font-bold text-white flex items-center gap-2">
          <Rocket className="w-5 h-5 text-emerald-400" />
          客户端 OTA 热更新发布台
        </h2>
        <span className="text-xs text-emerald-300/90 bg-emerald-500/10 border border-emerald-500/20 px-3 py-1 rounded-full">
          发布后自动通过 WebSocket 秒级推送到所有在线端左侧底部「更新 发电报」横条
        </span>
      </div>
      {notice && (
        <div className="px-4 py-2.5 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-sm">
          {notice}
        </div>
      )}
      <form onSubmit={submit} className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 grid grid-cols-1 md:grid-cols-3 gap-3.5">
        <select
          value={form.platform}
          onChange={(e) => setForm({ ...form, platform: e.target.value })}
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        >
          <option value="windows">Windows x64 (.exe)</option>
          <option value="web">Web 网页端 (一键热重载)</option>
          <option value="macos">macOS (.dmg)</option>
          <option value="linux">Linux (.AppImage)</option>
          <option value="android">Android (.apk)</option>
          <option value="ios">iOS (.ipa)</option>
        </select>
        <input
          value={form.version_name}
          onChange={(e) => setForm({ ...form, version_name: e.target.value })}
          placeholder="版本号 如 3.4.1"
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          type="number"
          value={form.version_code}
          onChange={(e) => setForm({ ...form, version_code: Number(e.target.value) })}
          placeholder="version_code 如 30401"
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          required={form.platform !== 'web'}
          value={form.download_url}
          onChange={(e) => setForm({ ...form, download_url: e.target.value })}
          placeholder="主下载地址（如 /downloads/FaDianBao-Setup-3.4.1.exe 或 /）"
          className="md:col-span-2 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.sha256}
          onChange={(e) => setForm({ ...form, sha256: e.target.value })}
          placeholder="SHA-256 校验值"
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.fallback_url}
          onChange={(e) => setForm({ ...form, fallback_url: e.target.value })}
          placeholder="备用镜像下载地址（如 GitHub Releases 直链，可选）"
          className="md:col-span-3 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.changelog}
          onChange={(e) => setForm({ ...form, changelog: e.target.value })}
          placeholder="更新日志说明"
          className="md:col-span-2 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <div className="flex items-center justify-between gap-2">
          <label className="inline-flex items-center gap-1.5 text-xs text-slate-300">
            <input
              type="checkbox"
              checked={form.force_update}
              onChange={(e) => setForm({ ...form, force_update: e.target.checked })}
            />
            强制更新
          </label>
          <button className="px-4 py-2 rounded-xl bg-emerald-600 text-white text-sm font-semibold cursor-pointer">
            发布并推送更新
          </button>
        </div>
      </form>

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <table className="w-full text-left text-sm">
          <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
            <tr>
              <th className="px-4 py-3">平台</th>
              <th className="px-4 py-3">版本</th>
              <th className="px-4 py-3">下载地址</th>
              <th className="px-4 py-3">强制</th>
              <th className="px-4 py-3">发布时间</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-800/70">
            {releases.map((r) => (
              <tr key={r.id}>
                <td className="px-4 py-3 uppercase text-xs font-semibold text-sky-400">{r.platform}</td>
                <td className="px-4 py-3 text-white font-semibold">
                  v{r.version_name} ({r.version_code})
                </td>
                <td className="px-4 py-3 font-mono text-xs text-slate-400 max-w-xs truncate">{r.download_url}</td>
                <td className="px-4 py-3 text-xs">{r.force_update ? '是' : '否'}</td>
                <td className="px-4 py-3 text-xs text-slate-400">{new Date(r.published_at).toLocaleString()}</td>
              </tr>
            ))}
            {releases.length === 0 && (
              <tr>
                <td colSpan={5} className="px-4 py-8 text-center text-slate-500 text-sm">
                  默认优先自动同步 GitHub 公开仓库 Releases 热更新清单；也可在此下发私有节点版本。
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

export function RoutesAndLogsPage({ client }: { client: AdminApiClient }) {
  const [routes, setRoutes] = useState<Record<string, unknown> | null>(null);
  const [logs, setLogs] = useState<AdminAuditLog[]>([]);

  useEffect(() => {
    void Promise.all([client.getClusterRoutes(), client.listAuditLogs(100)]).then(([r, l]) => {
      setRoutes(r);
      setLogs(l.logs || []);
    });
  }, [client]);

  return (
    <div className="space-y-6">
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-3">
        <h2 className="text-base font-bold text-white flex items-center gap-2">
          <Network className="w-4 h-4 text-emerald-400" />
          抗 DDoS 边缘路由清单 (`/api/v1/cluster/routes`)
        </h2>
        <pre className="p-4 rounded-xl bg-slate-950 border border-slate-800 text-xs font-mono text-emerald-300 overflow-x-auto">
          {JSON.stringify(routes, null, 2)}
        </pre>
      </div>

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="px-5 py-4 border-b border-slate-800 flex items-center gap-2 text-base font-bold text-white">
          <ScrollText className="w-4 h-4 text-sky-400" />
          管理员操作审计日志
        </div>
        <table className="w-full text-left text-sm">
          <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
            <tr>
              <th className="px-4 py-3">操作人</th>
              <th className="px-4 py-3">动作</th>
              <th className="px-4 py-3">目标对象</th>
              <th className="px-4 py-3">来源 IP</th>
              <th className="px-4 py-3">时间</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-800/70">
            {logs.map((l) => (
              <tr key={l.id}>
                <td className="px-4 py-3 text-white font-medium">{l.admin_username}</td>
                <td className="px-4 py-3 font-mono text-xs text-emerald-400">{l.action}</td>
                <td className="px-4 py-3 font-mono text-xs text-slate-300">
                  {l.target_type}:{l.target_id}
                </td>
                <td className="px-4 py-3 font-mono text-xs text-slate-400">{l.ip_addr}</td>
                <td className="px-4 py-3 text-xs text-slate-400">{new Date(l.created_at).toLocaleString()}</td>
              </tr>
            ))}
            {logs.length === 0 && (
              <tr>
                <td colSpan={5} className="px-4 py-8 text-center text-slate-500 text-sm">
                  暂无管理员操作日志
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}
