import React, { useEffect, useState } from 'react';
import {
  AppWindow,
  Plus,
  RefreshCw,
  ExternalLink,
  Pencil,
  Trash2,
  X,
  CheckCircle2,
  AlertCircle,
  LayoutGrid,
  Shield,
  ShieldAlert,
  Layers,
  Users,
  Globe,
  Maximize2,
  PanelLeft,
  Paperclip,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminMiniApp,
  MiniAppOpenMode,
  MiniAppVisibility,
  UpsertMiniAppPayload,
} from '../api';

const OPEN_MODE_LABELS: Record<string, string> = {
  inline_webview: '应用内打开',
  fullscreen_webview: '全屏打开',
  external_browser: '外部浏览器',
  in_app: '应用内打开',
  fullscreen: '全屏打开',
};

const VISIBILITY_LABELS: Record<string, string> = {
  all: '全员可见',
  admin_only: '仅管理员',
};

function normalizeOpenMode(mode?: string): MiniAppOpenMode {
  if (mode === 'fullscreen_webview' || mode === 'fullscreen') return 'fullscreen_webview';
  if (mode === 'external_browser') return 'external_browser';
  return 'inline_webview';
}

function normalizeVisibility(v?: string): MiniAppVisibility {
  return v === 'admin_only' ? 'admin_only' : 'all';
}

const EMPTY_FORM: UpsertMiniAppPayload = {
  slug: '',
  title: '',
  short_name: '',
  bot_username: '',
  url: 'https://',
  icon_emoji: '🧩',
  description: '',
  enabled: true,
  show_in_side_menu: true,
  show_in_attach_menu: true,
  open_mode: 'inline_webview',
  visibility: 'all',
  sort_order: 100,
  use_compat_proxy: true,
  allow_insecure_ssl: false,
};

export default function MiniAppsPage({ client }: { client: AdminApiClient }) {
  const [items, setItems] = useState<AdminMiniApp[]>([]);
  const [loading, setLoading] = useState(true);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [toast, setToast] = useState('');
  const [errorMsg, setErrorMsg] = useState('');

  // Create / Edit modal state
  const [modalOpen, setModalOpen] = useState(false);
  const [editingItem, setEditingItem] = useState<AdminMiniApp | null>(null);
  const [form, setForm] = useState<UpsertMiniAppPayload>(EMPTY_FORM);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  // Delete modal state
  const [deleteTarget, setDeleteTarget] = useState<AdminMiniApp | null>(null);
  const [deleting, setDeleting] = useState(false);

  const showToast = (msg: string) => {
    setToast(msg);
    window.setTimeout(() => setToast(''), 3200);
  };

  const load = async () => {
    setLoading(true);
    setErrorMsg('');
    try {
      const res = await client.listMiniApps();
      const sorted = [...(res.items || [])].sort(
        (a, b) => Number(a.sort_order ?? 100) - Number(b.sort_order ?? 100),
      );
      setItems(sorted);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '加载小程序列表失败');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const openCreateModal = () => {
    setEditingItem(null);
    setForm({
      ...EMPTY_FORM,
      sort_order: items.length > 0 ? Math.max(...items.map((it) => Number(it.sort_order || 0))) + 10 : 10,
    });
    setFormError('');
    setModalOpen(true);
  };

  const openEditModal = (item: AdminMiniApp) => {
    setEditingItem(item);
    setForm({
      slug: item.slug || '',
      title: item.title || '',
      short_name: item.short_name || item.title || '',
      bot_username: item.bot_username || '',
      url: item.url || 'https://',
      icon_emoji: item.icon_emoji || '🧩',
      icon_svg: item.icon_svg || '',
      description: item.description || '',
      enabled: Boolean(item.enabled),
      show_in_side_menu: Boolean(item.show_in_side_menu),
      show_in_attach_menu: Boolean(item.show_in_attach_menu),
      open_mode: normalizeOpenMode(item.open_mode),
      visibility: normalizeVisibility(item.visibility),
      sort_order: Number(item.sort_order ?? 100),
      use_compat_proxy: item.use_compat_proxy !== false,
      allow_insecure_ssl: Boolean(item.allow_insecure_ssl),
    });
    setFormError('');
    setModalOpen(true);
  };

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    const title = form.title.trim();
    const shortName = (form.short_name || title).trim();
    const url = form.url.trim();
    if (!title) {
      setFormError('请输入小程序名称');
      return;
    }
    if (!/^https?:\/\/\S+/i.test(url)) {
      setFormError('请输入有效的访问地址（需以 https:// 或 http:// 开头）');
      return;
    }

    const rawSlug = (form.slug || '').trim().toLowerCase();
    let finalSlug = rawSlug;
    if (!editingItem && !finalSlug) {
      let hostBase = '';
      try {
        const parsed = new URL(url);
        hostBase = parsed.hostname.replace(/^www\./, '').replace(/[^a-z0-9]+/gi, '_').replace(/^_+|_+$/g, '').toLowerCase();
      } catch {
        hostBase = '';
      }
      const suffix = Date.now().toString(36).slice(-5);
      const prefix = hostBase && /^[a-z]/.test(hostBase) ? hostBase.slice(0, 18) : `app_${hostBase.slice(0, 12)}`;
      finalSlug = `${prefix.replace(/_+$/, '')}_${suffix}`.slice(0, 40);
    }
    if (finalSlug && !/^[a-zA-Z0-9][a-zA-Z0-9_-]{1,47}$/.test(finalSlug)) {
      setFormError('标识 slug 仅支持 2-48 位英文字母、数字、下划线或短横线');
      return;
    }
    const cleanBotUsername = (form.bot_username || '').trim().replace(/^@+/, '');
    if (cleanBotUsername && !/^[a-zA-Z][a-zA-Z0-9_]{2,31}$/.test(cleanBotUsername)) {
      setFormError('Bot 用户名需以英文字母开头，3-32 位字母/数字/下划线');
      return;
    }

    setSaving(true);
    setFormError('');
    try {
      const payload: UpsertMiniAppPayload = {
        ...form,
        title,
        short_name: shortName,
        slug: finalSlug || undefined,
        bot_username: cleanBotUsername || undefined,
        url,
        icon_emoji: (form.icon_emoji || '🧩').trim(),
        description: (form.description || '').trim(),
        sort_order: Number.isFinite(Number(form.sort_order)) ? Number(form.sort_order) : 100,
        use_compat_proxy: form.use_compat_proxy !== false,
        allow_insecure_ssl: Boolean(form.allow_insecure_ssl),
      };
      if (editingItem) {
        await client.updateMiniApp(editingItem.id, payload);
        showToast(`已更新小程序「${title}」并实时同步至在线客户端`);
      } else {
        await client.createMiniApp(payload);
        showToast(`已新增小程序「${title}」并实时同步至在线客户端`);
      }
      setModalOpen(false);
      await load();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : '保存失败');
    } finally {
      setSaving(false);
    }
  };

  const toggleEnabled = async (item: AdminMiniApp) => {
    const idKey = String(item.id);
    if (busyId) return;
    setBusyId(idKey);
    try {
      await client.updateMiniApp(item.id, { enabled: !item.enabled });
      showToast(`「${item.title}」已${!item.enabled ? '启用' : '停用'}，在线客户端实时生效`);
      await load();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '状态切换失败');
    } finally {
      setBusyId(null);
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await client.deleteMiniApp(deleteTarget.id);
      showToast(`已删除小程序「${deleteTarget.title}」`);
      setDeleteTarget(null);
      await load();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '删除失败');
    } finally {
      setDeleting(false);
    }
  };

  const enabledCount = items.filter((it) => it.enabled).length;
  const sideMenuCount = items.filter((it) => it.enabled && it.show_in_side_menu).length;
  const attachMenuCount = items.filter((it) => it.enabled && it.show_in_attach_menu).length;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="text-xl font-bold text-white flex items-center gap-2">
            <AppWindow className="w-5 h-5 text-sky-400" />
            小程序管理
          </h2>
          <p className="text-sm text-slate-400 mt-0.5">
            统一管理左侧主菜单与聊天附件菜单中的内置应用入口，保存后 1 秒内实时推送至网页端、桌面端与移动端
          </p>
        </div>
        <div className="flex items-center gap-2.5">
          <button
            type="button"
            onClick={() => void load()}
            className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
          >
            <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
            刷新
          </button>
          <button
            type="button"
            onClick={openCreateModal}
            className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer shadow-lg shadow-sky-900/30"
          >
            <Plus className="w-4 h-4" />
            新增小程序
          </button>
        </div>
      </div>

      {/* Feedback banners */}
      {toast && (
        <div className="px-4 py-3 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-300 text-xs flex items-center gap-2">
          <CheckCircle2 className="w-4 h-4 shrink-0" />
          <span>{toast}</span>
        </div>
      )}
      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-300 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* Summary metrics */}
      <div className="grid grid-cols-2 lg:grid-cols-4 gap-3.5">
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <LayoutGrid className="w-3.5 h-3.5 text-sky-400" />
            小程序总数
          </div>
          <div className="text-2xl font-bold text-white mt-1.5">{items.length}</div>
        </div>
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <CheckCircle2 className="w-3.5 h-3.5 text-emerald-400" />
            当前已启用
          </div>
          <div className="text-2xl font-bold text-emerald-400 mt-1.5">{enabledCount}</div>
        </div>
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <PanelLeft className="w-3.5 h-3.5 text-indigo-400" />
            左侧主菜单入口
          </div>
          <div className="text-2xl font-bold text-indigo-300 mt-1.5">{sideMenuCount}</div>
        </div>
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <Paperclip className="w-3.5 h-3.5 text-amber-400" />
            聊天附件菜单入口
          </div>
          <div className="text-2xl font-bold text-amber-300 mt-1.5">{attachMenuCount}</div>
        </div>
      </div>

      {/* Mini Apps Table */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">小程序信息</th>
                <th className="px-4 py-3">入口位置</th>
                <th className="px-4 py-3">可见范围</th>
                <th className="px-4 py-3">打开方式</th>
                <th className="px-4 py-3">排序</th>
                <th className="px-4 py-3">状态</th>
                <th className="px-4 py-3 text-right">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {items.map((app) => {
                const isBusy = busyId === String(app.id);
                return (
                  <tr key={String(app.id)} className="hover:bg-slate-800/30">
                    <td className="px-4 py-3.5">
                      <div className="flex items-start gap-3">
                        <div className="w-9 h-9 rounded-xl bg-sky-500/15 border border-sky-500/30 flex items-center justify-center text-base shrink-0">
                          {app.icon_emoji || '🧩'}
                        </div>
                        <div className="min-w-0">
                          <div className="font-semibold text-white flex items-center gap-2">
                            <span>{app.title}</span>
                            {app.short_name && app.short_name !== app.title && (
                              <span className="text-[11px] px-1.5 py-0.5 rounded bg-slate-800 text-slate-400">
                                {app.short_name}
                              </span>
                            )}
                          </div>
                          <a
                            href={app.url}
                            target="_blank"
                            rel="noreferrer"
                            className="text-xs text-sky-400 hover:text-sky-300 inline-flex items-center gap-1 mt-0.5 break-all"
                          >
                            <span>{app.url}</span>
                            <ExternalLink className="w-3 h-3 shrink-0" />
                          </a>
                          {app.description && (
                            <div className="text-xs text-slate-500 mt-0.5 line-clamp-1">{app.description}</div>
                          )}
                        </div>
                      </div>
                    </td>
                    <td className="px-4 py-3.5">
                      <div className="flex flex-wrap gap-1.5">
                        {app.show_in_side_menu && (
                          <span className="px-2 py-0.5 rounded-md bg-indigo-500/15 border border-indigo-500/30 text-[11px] text-indigo-300">
                            左侧主菜单
                          </span>
                        )}
                        {app.show_in_attach_menu && (
                          <span className="px-2 py-0.5 rounded-md bg-amber-500/15 border border-amber-500/30 text-[11px] text-amber-300">
                            聊天附件菜单
                          </span>
                        )}
                        {!app.show_in_side_menu && !app.show_in_attach_menu && (
                          <span className="text-xs text-slate-500">未挂载入口</span>
                        )}
                      </div>
                    </td>
                    <td className="px-4 py-3.5">
                      <span
                        className={`inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-xs font-medium ${
                          app.visibility === 'admin_only'
                            ? 'bg-amber-500/15 text-amber-300 border border-amber-500/30'
                            : 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                        }`}
                      >
                        {app.visibility === 'admin_only' ? (
                          <Shield className="w-3 h-3" />
                        ) : (
                          <Users className="w-3 h-3" />
                        )}
                        {VISIBILITY_LABELS[app.visibility] || '全员可见'}
                      </span>
                    </td>
                    <td className="px-4 py-3.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-slate-800 text-xs text-slate-200">
                          {app.open_mode === 'external_browser' ? (
                            <Globe className="w-3 h-3 text-sky-400" />
                          ) : app.open_mode === 'fullscreen_webview' || app.open_mode === 'fullscreen' ? (
                            <Maximize2 className="w-3 h-3 text-purple-400" />
                          ) : (
                            <AppWindow className="w-3 h-3 text-emerald-400" />
                          )}
                          {OPEN_MODE_LABELS[app.open_mode] || '应用内打开'}
                        </span>
                        {app.open_mode !== 'external_browser' && (
                          app.use_compat_proxy !== false ? (
                            <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-sky-500/15 border border-sky-500/30 text-[11px] font-medium text-sky-300">
                              <Layers className="w-3 h-3" />
                              兼容代理
                            </span>
                          ) : (
                            <span className="inline-flex items-center px-2 py-0.5 rounded-md bg-slate-800/80 border border-slate-700 text-[11px] text-slate-400">
                              直连
                            </span>
                          )
                        )}
                        {app.allow_insecure_ssl && (
                          <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-amber-500/15 border border-amber-500/35 text-[11px] font-medium text-amber-300">
                            <ShieldAlert className="w-3 h-3" />
                            忽略证书
                          </span>
                        )}
                      </div>
                    </td>
                    <td className="px-4 py-3.5 font-mono text-xs text-slate-300">
                      {app.sort_order ?? 100}
                    </td>
                    <td className="px-4 py-3.5">
                      <div className="flex items-center gap-2">
                        <button
                          type="button"
                          role="switch"
                          aria-checked={Boolean(app.enabled)}
                          disabled={isBusy}
                          onClick={() => void toggleEnabled(app)}
                          className={`relative inline-flex h-5 w-9 shrink-0 rounded-full transition-colors ${
                            app.enabled ? 'bg-emerald-500' : 'bg-slate-700'
                          } ${isBusy ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                        >
                          <span
                            className={`inline-block h-3.5 w-3.5 transform rounded-full bg-white shadow transition-transform mt-[3px] ${
                              app.enabled ? 'translate-x-[18px]' : 'translate-x-[3px]'
                            }`}
                          />
                        </button>
                        <span className={`text-xs ${app.enabled ? 'text-emerald-400' : 'text-slate-500'}`}>
                          {app.enabled ? '已启用' : '已停用'}
                        </span>
                      </div>
                    </td>
                    <td className="px-4 py-3.5 text-right whitespace-nowrap space-x-1.5">
                      <a
                        href={app.url}
                        target="_blank"
                        rel="noreferrer"
                        title="新窗口测试打开"
                        className="inline-flex items-center justify-center p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-sky-300"
                      >
                        <ExternalLink className="w-3.5 h-3.5" />
                      </a>
                      <button
                        type="button"
                        onClick={() => openEditModal(app)}
                        title="编辑小程序"
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 cursor-pointer"
                      >
                        <Pencil className="w-3.5 h-3.5" />
                      </button>
                      <button
                        type="button"
                        onClick={() => setDeleteTarget(app)}
                        title="删除小程序"
                        className="p-1.5 rounded-lg bg-slate-800 hover:bg-rose-500/20 text-rose-400 cursor-pointer"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    </td>
                  </tr>
                );
              })}
              {!loading && items.length === 0 && (
                <tr>
                  <td colSpan={7} className="px-4 py-10 text-center text-slate-500 text-sm">
                    暂无小程序配置，点击右上角「新增小程序」快速添加
                  </td>
                </tr>
              )}
              {loading && (
                <tr>
                  <td colSpan={7} className="px-4 py-10 text-center text-slate-500 text-sm">
                    正在加载小程序配置...
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* Create / Edit Modal */}
      {modalOpen && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-lg bg-[#111318] border border-slate-800 rounded-2xl shadow-2xl overflow-hidden">
            <div className="px-5 py-4 border-b border-slate-800 flex items-center justify-between">
              <div className="font-semibold text-white text-sm flex items-center gap-2">
                <AppWindow className="w-4 h-4 text-sky-400" />
                {editingItem ? `编辑小程序：${editingItem.title}` : '新增小程序'}
              </div>
              <button
                type="button"
                onClick={() => setModalOpen(false)}
                className="p-1 rounded-lg hover:bg-slate-800 text-slate-400 hover:text-white cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <form onSubmit={handleSave} className="p-5 space-y-4 max-h-[80vh] overflow-y-auto">
              <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                <div className="sm:col-span-2">
                  <label className="block text-xs text-slate-400 mb-1">小程序名称 *</label>
                  <input
                    type="text"
                    required
                    value={form.title}
                    onChange={(e) => setForm((prev) => ({
                      ...prev,
                      title: e.target.value,
                      short_name: prev.short_name || e.target.value,
                    }))}
                    placeholder="例如：应用中心"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  />
                </div>
                <div>
                  <label className="block text-xs text-slate-400 mb-1">图标 Emoji</label>
                  <input
                    type="text"
                    value={form.icon_emoji || ''}
                    onChange={(e) => setForm((prev) => ({ ...prev, icon_emoji: e.target.value }))}
                    placeholder="🧩"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white text-center focus:outline-none focus:border-sky-500"
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label className="block text-xs text-slate-400 mb-1">菜单简称</label>
                  <input
                    type="text"
                    value={form.short_name}
                    onChange={(e) => setForm((prev) => ({ ...prev, short_name: e.target.value }))}
                    placeholder="左侧/附件菜单展示名"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  />
                </div>
                <div>
                  <label className="block text-xs text-slate-400 mb-1">唯一标识 Slug（选填）</label>
                  <input
                    type="text"
                    value={form.slug || ''}
                    onChange={(e) => setForm((prev) => ({ ...prev, slug: e.target.value }))}
                    placeholder="例如：app_center"
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-sky-500"
                  />
                </div>
              </div>

              <div>
                <label className="block text-xs text-slate-400 mb-1">目标页面 URL *</label>
                <input
                  type="url"
                  required
                  value={form.url}
                  onChange={(e) => setForm((prev) => ({ ...prev, url: e.target.value }))}
                  placeholder="https://example.com"
                  className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-sky-500"
                />
              </div>

              <div>
                <label className="block text-xs text-slate-400 mb-1">简介说明（选填）</label>
                <input
                  type="text"
                  value={form.description || ''}
                  onChange={(e) => setForm((prev) => ({ ...prev, description: e.target.value }))}
                  placeholder="简短介绍该小程序的用途"
                  className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                />
              </div>

              <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                <div>
                  <label className="block text-xs text-slate-400 mb-1">打开方式</label>
                  <select
                    value={form.open_mode}
                    onChange={(e) => setForm((prev) => ({ ...prev, open_mode: e.target.value as MiniAppOpenMode }))}
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  >
                    <option value="inline_webview">应用内打开</option>
                    <option value="fullscreen_webview">全屏打开</option>
                    <option value="external_browser">外部浏览器</option>
                  </select>
                </div>
                <div>
                  <label className="block text-xs text-slate-400 mb-1">可见范围</label>
                  <select
                    value={form.visibility}
                    onChange={(e) => setForm((prev) => ({ ...prev, visibility: e.target.value as MiniAppVisibility }))}
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  >
                    <option value="all">全员可见</option>
                    <option value="admin_only">仅管理员</option>
                  </select>
                </div>
                <div>
                  <label className="block text-xs text-slate-400 mb-1">排序权重</label>
                  <input
                    type="number"
                    value={form.sort_order}
                    onChange={(e) => setForm((prev) => ({ ...prev, sort_order: Number(e.target.value) }))}
                    className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  />
                </div>
              </div>

              <div className="bg-slate-950/70 border border-slate-800 rounded-xl p-3.5 space-y-2.5">
                <div className="text-xs font-medium text-slate-300">入口位置与状态</div>
                <div className="flex flex-wrap gap-4">
                  <label className="inline-flex items-center gap-2 text-xs text-slate-200 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={form.show_in_side_menu}
                      onChange={(e) => setForm((prev) => ({ ...prev, show_in_side_menu: e.target.checked }))}
                      className="rounded border-slate-700 bg-slate-900 accent-sky-500"
                    />
                    显示在左侧主菜单
                  </label>
                  <label className="inline-flex items-center gap-2 text-xs text-slate-200 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={form.show_in_attach_menu}
                      onChange={(e) => setForm((prev) => ({ ...prev, show_in_attach_menu: e.target.checked }))}
                      className="rounded border-slate-700 bg-slate-900 accent-sky-500"
                    />
                    显示在聊天附件菜单
                  </label>
                  <label className="inline-flex items-center gap-2 text-xs text-emerald-300 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={form.enabled}
                      onChange={(e) => setForm((prev) => ({ ...prev, enabled: e.target.checked }))}
                      className="rounded border-slate-700 bg-slate-900 accent-emerald-500"
                    />
                    立即启用
                  </label>
                </div>
              </div>

              <div className="bg-slate-950/70 border border-slate-800 rounded-xl p-3.5 space-y-3">
                <div className="text-xs font-medium text-slate-300">兼容与安全策略</div>
                <label className="flex items-start gap-2.5 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={form.use_compat_proxy !== false}
                    onChange={(e) => setForm((prev) => ({ ...prev, use_compat_proxy: e.target.checked }))}
                    className="mt-0.5 rounded border-slate-700 bg-slate-900 accent-sky-500"
                  />
                  <div className="space-y-0.5">
                    <div className="text-xs font-medium text-slate-200">启用网页端兼容代理</div>
                    <div className="text-[11px] text-slate-400 leading-relaxed">
                      默认开启：自动绕过浏览器防嵌套限制，确保网页端小程序窗口内直接打开
                    </div>
                  </div>
                </label>
                <label className="flex items-start gap-2.5 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={Boolean(form.allow_insecure_ssl)}
                    onChange={(e) => setForm((prev) => ({ ...prev, allow_insecure_ssl: e.target.checked }))}
                    className="mt-0.5 rounded border-slate-700 bg-slate-900 accent-amber-500"
                  />
                  <div className="space-y-0.5">
                    <div className="text-xs font-medium text-amber-200">忽略非标准 SSL 证书告警</div>
                    <div className="text-[11px] text-slate-400 leading-relaxed">
                      默认关闭：仅建议对使用自签或非标准证书的内部/自定义站点开启
                    </div>
                  </div>
                </label>
              </div>

              {formError && (
                <div className="px-3 py-2 rounded-xl bg-rose-500/15 border border-rose-500/30 text-xs text-rose-300">
                  {formError}
                </div>
              )}

              <div className="flex justify-end gap-2.5 pt-2">
                <button
                  type="button"
                  onClick={() => setModalOpen(false)}
                  className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="submit"
                  disabled={saving}
                  className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-50"
                >
                  {saving ? '保存中...' : editingItem ? '保存修改' : '确认新增'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Delete Confirmation Modal */}
      {deleteTarget && (
        <div className="fixed inset-0 z-50 bg-black/70 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-md bg-[#111318] border border-slate-800 rounded-2xl p-5 space-y-4 shadow-2xl">
            <div className="flex items-center gap-2 text-rose-400 font-semibold text-sm">
              <Trash2 className="w-4 h-4" />
              确认删除小程序
            </div>
            <p className="text-sm text-slate-300 leading-relaxed">
              确定要删除小程序「<span className="text-white font-semibold">{deleteTarget.title}</span>」吗？删除后，所有客户端的左侧菜单与附件菜单将同步移除该入口。
            </p>
            <div className="flex justify-end gap-2.5">
              <button
                type="button"
                disabled={deleting}
                onClick={() => setDeleteTarget(null)}
                className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-300 text-sm cursor-pointer"
              >
                取消
              </button>
              <button
                type="button"
                disabled={deleting}
                onClick={() => void confirmDelete()}
                className="px-4 py-2 rounded-xl bg-rose-600 hover:bg-rose-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-50"
              >
                {deleting ? '删除中...' : '确认删除'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
