import React, { useEffect, useRef, useState } from 'react';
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
  Upload,
  Package,
  RotateCcw,
  Cloud,
  Route,
  Gamepad2,
  Wifi,
  HardDrive,
  FileArchive,
  Clock,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminMiniApp,
  MiniAppHostingMode,
  MiniAppOpenMode,
  MiniAppPkgHistoryItem,
  MiniAppRouteMode,
  MiniAppVisibility,
  safeHttpHref,
  UpsertMiniAppPayload,
} from '../api';
import ConfirmActionModal from '../components/ConfirmActionModal';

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

const ROUTE_MODE_META: Record<MiniAppRouteMode, { label: string; short: string; desc: string; badge: string }> = {
  enterprise_first: {
    label: '企业服优先 → 失败自动切平台分发 (enterprise_first · 推荐)',
    short: '企业服优先·自动灾备',
    desc: '优先直连企业主地址，3.5 秒内异常或拦截自动无缝切换至灾备加速或兼容线路',
    badge: 'bg-emerald-500/15 border-emerald-500/35 text-emerald-300',
  },
  cdn_first: {
    label: '平台 CDN 优先 (cdn_first)',
    short: '平台 CDN 优先',
    desc: '优先从平台香港 OSS / 全球加速节点加载，主线路作为回退备选',
    badge: 'bg-sky-500/15 border-sky-500/35 text-sky-300',
  },
  proxy_only: {
    label: '强制香港兼容代理 (proxy_only)',
    short: '香港兼容代理',
    desc: '所有网页端请求统一经平台香港兼容代理转发，彻底规避嵌套限制',
    badge: 'bg-indigo-500/15 border-indigo-500/35 text-indigo-300',
  },
};

function normalizeOpenMode(mode?: string): MiniAppOpenMode {
  if (mode === 'fullscreen_webview' || mode === 'fullscreen') return 'fullscreen_webview';
  if (mode === 'external_browser') return 'external_browser';
  return 'inline_webview';
}

function normalizeVisibility(v?: string): MiniAppVisibility {
  return v === 'admin_only' ? 'admin_only' : 'all';
}

function normalizeHostingMode(v?: string): MiniAppHostingMode {
  return v === 'oss_static' ? 'oss_static' : 'external_url';
}

function normalizeRouteMode(v?: string, useCompatProxy?: boolean): MiniAppRouteMode {
  if (v === 'enterprise_first' || v === 'cdn_first' || v === 'proxy_only') return v;
  return useCompatProxy === false ? 'enterprise_first' : 'proxy_only';
}

function formatBytes(bytes?: number): string {
  const n = Number(bytes || 0);
  if (!Number.isFinite(n) || n <= 0) return '0 B';
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(2)} MB`;
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

function formatShortTime(raw?: string): string {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const EMPTY_FORM: UpsertMiniAppPayload = {
  slug: '',
  title: '',
  short_name: '',
  bot_username: '',
  url: '',
  icon_emoji: '🧩',
  icon_svg: '',
  description: '',
  enabled: true,
  show_in_side_menu: true,
  show_in_attach_menu: true,
  open_mode: 'inline_webview',
  visibility: 'all',
  sort_order: 100,
  use_compat_proxy: true,
  allow_insecure_ssl: false,
  pinned_ssl_sha256: '',
  hosting_mode: 'external_url',
  route_mode: 'enterprise_first',
  fallback_url: '',
  ws_relay_enabled: false,
  ws_upstream_url: '',
  ws_max_conns: 500,
  monthly_quota_gb: 50,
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
  const [shortNameTouched, setShortNameTouched] = useState(false);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  // ZIP package upload & rollback state
  const [pkgNote, setPkgNote] = useState('');
  const [uploadingPkg, setUploadingPkg] = useState(false);
  const [uploadProgress, setUploadProgress] = useState(0);
  const [dragOverPkg, setDragOverPkg] = useState(false);
  const [pkgFeedback, setPkgFeedback] = useState<{
    type: 'ok' | 'err';
    text: string;
    meta?: { version?: number; sha256?: string; file_count?: number; size_bytes?: number; url?: string };
  } | null>(null);
  const [rollingBackVer, setRollingBackVer] = useState<number | null>(null);
  const [pendingRollbackPkg, setPendingRollbackPkg] = useState<MiniAppPkgHistoryItem | null>(null);
  const pkgInputRef = useRef<HTMLInputElement | null>(null);
  const pkgSectionRef = useRef<HTMLDivElement | null>(null);

  // Delete modal state
  const [deleteTarget, setDeleteTarget] = useState<AdminMiniApp | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState('');

  const toastTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (toastTimerRef.current !== null) {
        window.clearTimeout(toastTimerRef.current);
      }
    };
  }, []);

  const showToast = (msg: string) => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast(msg);
    toastTimerRef.current = window.setTimeout(() => {
      setToast('');
      toastTimerRef.current = null;
    }, 3500);
  };

  const load = async (): Promise<AdminMiniApp[]> => {
    setLoading(true);
    setErrorMsg('');
    try {
      const res = await client.listMiniApps();
      const sorted = [...(res.items || [])].sort(
        (a, b) => Number(a.sort_order ?? 100) - Number(b.sort_order ?? 100),
      );
      setItems(sorted);
      return sorted;
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '加载小程序列表失败');
      return [];
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const openCreateModal = () => {
    setEditingItem(null);
    setShortNameTouched(false);
    setForm({
      ...EMPTY_FORM,
      sort_order: items.length > 0 ? Math.max(...items.map((it) => Number(it.sort_order || 0))) + 10 : 10,
    });
    setFormError('');
    setPkgNote('');
    setPkgFeedback(null);
    setUploadProgress(0);
    setModalOpen(true);
  };

  const openEditModal = (item: AdminMiniApp, focusPackageSection = false) => {
    setEditingItem(item);
    setShortNameTouched(Boolean(item.short_name && item.short_name !== item.title));
    setForm({
      slug: item.slug || '',
      title: item.title || '',
      short_name: item.short_name || item.title || '',
      bot_username: item.bot_username || '',
      url: item.url || '',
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
      pinned_ssl_sha256: item.pinned_ssl_sha256 || '',
      hosting_mode: normalizeHostingMode(item.hosting_mode),
      route_mode: normalizeRouteMode(item.route_mode, item.use_compat_proxy),
      fallback_url: item.fallback_url || '',
      ws_relay_enabled: Boolean(item.ws_relay_enabled),
      ws_upstream_url: item.ws_upstream_url || '',
      ws_max_conns: Number(item.ws_max_conns ?? 500),
      monthly_quota_gb: Number(item.monthly_quota_gb ?? 50),
    });
    setFormError('');
    setPkgNote('');
    setPkgFeedback(null);
    setUploadProgress(0);
    setModalOpen(true);
    if (focusPackageSection) {
      window.setTimeout(() => {
        pkgSectionRef.current?.scrollIntoView({ behavior: 'smooth', block: 'center' });
      }, 120);
    }
  };

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    const title = form.title.trim();
    const shortName = (form.short_name || title).trim();
    const hostingMode = normalizeHostingMode(form.hosting_mode);
    const routeMode = normalizeRouteMode(form.route_mode, form.use_compat_proxy);

    if (!title) {
      setFormError('请输入小程序名称');
      return;
    }

    const rawSlug = (form.slug || '').trim().toLowerCase();
    let finalSlug = rawSlug;
    let url = form.url.trim();
    const fallbackUrl = (form.fallback_url || '').trim();

    if (!editingItem && !finalSlug) {
      let hostBase = '';
      try {
        if (/^https?:\/\/\S+/i.test(url)) {
          const parsed = new URL(url);
          hostBase = parsed.hostname.replace(/^www\./, '').replace(/[^a-z0-9]+/gi, '_').replace(/^_+|_+$/g, '').toLowerCase();
        }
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

    if (hostingMode === 'oss_static' && (!url || url === 'https://' || url === 'http://')) {
      if (fallbackUrl && /^https?:\/\/\S+/i.test(fallbackUrl)) {
        url = fallbackUrl;
      } else {
        const slugForPlaceholder = finalSlug || 'miniapp';
        const baseOrigin = (client.apiBase || (typeof window !== 'undefined' ? window.location.origin : '') || 'https://localhost').replace(/\/+$/, '');
        url = `${baseOrigin}/miniapps/${slugForPlaceholder}/index.html`;
      }
    }

    if (!/^https?:\/\/\S+/i.test(url)) {
      setFormError('请输入有效的目标页面 URL（需以 https:// 或 http:// 开头）');
      return;
    }

    if (fallbackUrl && !/^https?:\/\/\S+/i.test(fallbackUrl)) {
      setFormError('灾备回退地址格式无效（需以 https:// 或 http:// 开头）');
      return;
    }

    const cleanBotUsername = (form.bot_username || '').trim().replace(/^@+/, '');
    if (cleanBotUsername && !/^[a-zA-Z][a-zA-Z0-9_]{2,31}$/.test(cleanBotUsername)) {
      setFormError('Bot 用户名需以英文字母开头，3-32 位字母/数字/下划线');
      return;
    }

    const wsUpstream = (form.ws_upstream_url || '').trim();
    if (form.ws_relay_enabled) {
      if (!wsUpstream) {
        setFormError('开启企业游戏服 WS 中继时，必须填写上游 WS 地址（ws:// 或 wss://）');
        return;
      }
      if (!/^wss?:\/\/\S+/i.test(wsUpstream)) {
        setFormError('企业游戏服 WS 地址需以 wss:// 或 ws:// 开头');
        return;
      }
    }

    const normalizedPinnedSha = String(form.pinned_ssl_sha256 || '')
      .trim()
      .replace(/[:\s-]+/g, '')
      .toLowerCase();
    if (normalizedPinnedSha && !/^[0-9a-f]{64}$/.test(normalizedPinnedSha)) {
      setFormError('SSL 证书 SHA-256 指纹需为 64 位十六进制字符（或留空由服务端自动探测）');
      return;
    }

    const wsMaxConns = Math.max(1, Math.min(50000, Math.round(Number(form.ws_max_conns) || 500)));
    const monthlyQuotaGb = Math.max(1, Math.min(100000, Number(form.monthly_quota_gb) || 50));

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
        icon_svg: (form.icon_svg || '').trim() || undefined,
        description: (form.description || '').trim(),
        sort_order: Number.isFinite(Number(form.sort_order)) ? Number(form.sort_order) : 100,
        use_compat_proxy: form.use_compat_proxy !== false,
        allow_insecure_ssl: Boolean(form.allow_insecure_ssl),
        pinned_ssl_sha256: normalizedPinnedSha,
        hosting_mode: hostingMode,
        route_mode: routeMode,
        fallback_url: fallbackUrl,
        ws_relay_enabled: Boolean(form.ws_relay_enabled),
        ws_upstream_url: wsUpstream,
        ws_max_conns: wsMaxConns,
        monthly_quota_gb: monthlyQuotaGb,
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

  const handleUploadPackageFile = async (file?: File | null) => {
    if (!file || !editingItem || uploadingPkg) return;
    if (!file.name.toLowerCase().endsWith('.zip')) {
      setPkgFeedback({ type: 'err', text: '仅支持上传 .zip 格式的静态前端压缩包（需包含 index.html）' });
      return;
    }
    setUploadingPkg(true);
    setUploadProgress(5);
    setPkgFeedback(null);
    try {
      const res = await client.uploadMiniAppPackage(
        editingItem.id,
        file,
        pkgNote,
        (pct) => setUploadProgress(pct),
      );
      const updatedApp = res.item || res.mini_app || res.app;
      const hostedUrl =
        updatedApp?.fallback_url ||
        res.fallback_url ||
        res.url ||
        res.pkg?.url ||
        '';
      const version = updatedApp?.current_pkg_version ?? res.version ?? res.pkg?.version;
      const sha256 = res.sha256 || res.pkg?.sha256;
      const fileCount = res.file_count ?? res.pkg?.file_count;
      const sizeBytes = res.size_bytes ?? res.pkg?.size_bytes ?? file.size;

      setForm((prev) => ({
        ...prev,
        fallback_url: hostedUrl || prev.fallback_url,
        url:
          prev.hosting_mode === 'oss_static' && (updatedApp?.url || hostedUrl)
            ? updatedApp?.url || hostedUrl
            : prev.url,
      }));

      setPkgNote('');
      setPkgFeedback({
        type: 'ok',
        text: `静态包上传发布成功${version ? `（v${version}）` : ''}，已自动回填香港 OSS 托管分发地址`,
        meta: {
          version,
          sha256,
          file_count: fileCount,
          size_bytes: sizeBytes,
          url: hostedUrl,
        },
      });
      showToast(`小程序「${editingItem.title}」静态包已发布${version ? ` v${version}` : ''}`);

      const reloaded = await load();
      const fresh = reloaded.find((it) => String(it.id) === String(editingItem.id)) || updatedApp;
      if (fresh) {
        setEditingItem(fresh);
        if (fresh.fallback_url) {
          setForm((prev) => ({ ...prev, fallback_url: fresh.fallback_url || prev.fallback_url }));
        }
      }
    } catch (err) {
      setPkgFeedback({
        type: 'err',
        text: err instanceof Error ? err.message : '静态包上传失败',
      });
    } finally {
      setUploadingPkg(false);
      if (pkgInputRef.current) pkgInputRef.current.value = '';
    }
  };

  const handleRollbackPackage = async (version: number) => {
    if (!editingItem || rollingBackVer !== null) return;
    setRollingBackVer(version);
    setPkgFeedback(null);
    try {
      const res = await client.rollbackMiniAppPackage(editingItem.id, version);
      const updatedApp = res.item || res.mini_app || res.app;
      const nextUrl = updatedApp?.fallback_url || res.fallback_url || res.url || '';
      if (nextUrl) {
        setForm((prev) => ({
          ...prev,
          fallback_url: nextUrl,
          url: prev.hosting_mode === 'oss_static' ? updatedApp?.url || nextUrl : prev.url,
        }));
      }
      setPkgFeedback({
        type: 'ok',
        text: `已一键回滚至历史版本 v${version}，客户端将立即使用该版本分发地址`,
      });
      showToast(`已将「${editingItem.title}」回滚至 v${version}`);
      const reloaded = await load();
      const fresh = reloaded.find((it) => String(it.id) === String(editingItem.id)) || updatedApp;
      if (fresh) {
        setEditingItem(fresh);
      }
    } catch (err) {
      setPkgFeedback({
        type: 'err',
        text: err instanceof Error ? err.message : '版本回滚失败',
      });
    } finally {
      setRollingBackVer(null);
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
    setDeleteError('');
    try {
      await client.deleteMiniApp(deleteTarget.id);
      showToast(`已删除小程序「${deleteTarget.title}」`);
      setDeleteTarget(null);
      setDeleteError('');
      await load();
    } catch (err) {
      const msg = err instanceof Error ? err.message : '删除失败';
      setDeleteError(msg);
      setErrorMsg(msg);
    } finally {
      setDeleting(false);
    }
  };

  const enabledCount = items.filter((it) => it.enabled).length;
  const sideMenuCount = items.filter((it) => it.enabled && it.show_in_side_menu).length;
  const attachMenuCount = items.filter((it) => it.enabled && it.show_in_attach_menu).length;
  const ossHostedCount = items.filter((it) => it.hosting_mode === 'oss_static' || Number(it.current_pkg_version || 0) > 0).length;
  const wsRelayCount = items.filter((it) => Boolean(it.ws_relay_enabled)).length;

  const pkgHistory: MiniAppPkgHistoryItem[] = Array.isArray(editingItem?.pkg_history)
    ? [...editingItem.pkg_history].sort((a, b) => Number(b.version) - Number(a.version))
    : [];

  const editQuotaBytes = Math.max(1, Number(form.monthly_quota_gb || editingItem?.monthly_quota_gb || 50)) * 1024 * 1024 * 1024;
  const editUsedBytes = Math.max(0, Number(editingItem?.used_bytes_month || 0));
  const editTrafficPct = Math.min(100, Math.round((editUsedBytes / editQuotaBytes) * 1000) / 10);
  const editMaxConns = Math.max(1, Number(form.ws_max_conns || editingItem?.ws_max_conns || 500));
  const editActiveConns = Math.max(0, Number(editingItem?.ws_active_conns || 0));
  const editConnPct = Math.min(100, Math.round((editActiveConns / editMaxConns) * 1000) / 10);

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="text-xl font-bold text-white flex items-center gap-2">
            <AppWindow className="w-5 h-5 text-sky-400" />
            小程序管理 · 静态托管与多线灾备
          </h2>
          <p className="text-sm text-slate-400 mt-0.5">
            统一管理左侧主菜单、聊天附件入口、香港 OSS 静态包托管回滚、企业服优先灾备及联机小游戏 WS 兜底中继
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
      <div className="grid grid-cols-2 lg:grid-cols-5 gap-3.5">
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
            左侧 / 附件入口
          </div>
          <div className="text-2xl font-bold text-indigo-300 mt-1.5">
            {sideMenuCount} <span className="text-sm text-slate-500">/</span> {attachMenuCount}
          </div>
        </div>
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <Cloud className="w-3.5 h-3.5 text-teal-400" />
            香港 OSS 托管包
          </div>
          <div className="text-2xl font-bold text-teal-300 mt-1.5">{ossHostedCount}</div>
        </div>
        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4">
          <div className="text-xs text-slate-400 flex items-center gap-1.5">
            <Gamepad2 className="w-3.5 h-3.5 text-amber-400" />
            WS 兜底中继开启
          </div>
          <div className="text-2xl font-bold text-amber-300 mt-1.5">{wsRelayCount}</div>
        </div>
      </div>

      {/* Mini Apps Table / Cards */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">小程序信息与地址</th>
                <th className="px-4 py-3">托管与多线分发</th>
                <th className="px-4 py-3">WS 兜底护栏</th>
                <th className="px-4 py-3">入口与权限</th>
                <th className="px-4 py-3">打开与兼容</th>
                <th className="px-4 py-3">排序 / 状态</th>
                <th className="px-4 py-3 text-right">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {items.map((app) => {
                const isBusy = busyId === String(app.id);
                const hostingMode = normalizeHostingMode(app.hosting_mode);
                const routeMode = normalizeRouteMode(app.route_mode, app.use_compat_proxy);
                const routeMeta = ROUTE_MODE_META[routeMode];
                const pkgVer = Number(app.current_pkg_version || 0);
                const quotaGb = Math.max(1, Number(app.monthly_quota_gb || 50));
                const usedBytes = Math.max(0, Number(app.used_bytes_month || 0));
                const usedPct = Math.min(100, Math.round((usedBytes / (quotaGb * 1024 * 1024 * 1024)) * 100));
                const activeConns = Math.max(0, Number(app.ws_active_conns || 0));
                const maxConns = Math.max(1, Number(app.ws_max_conns || 500));

                return (
                  <tr key={String(app.id)} className="hover:bg-slate-800/30 align-top">
                    <td className="px-4 py-3.5">
                      <div className="flex items-start gap-3">
                        <div className="w-9 h-9 rounded-xl bg-sky-500/15 border border-sky-500/30 flex items-center justify-center text-base shrink-0">
                          {app.icon_emoji || '🧩'}
                        </div>
                        <div className="min-w-0 max-w-xs">
                          <div className="font-semibold text-white flex flex-wrap items-center gap-1.5">
                            <span>{app.title}</span>
                            {app.short_name && app.short_name !== app.title && (
                              <span className="text-[11px] px-1.5 py-0.5 rounded bg-slate-800 text-slate-400">
                                {app.short_name}
                              </span>
                            )}
                          </div>
                          {safeHttpHref(app.url, '') ? (
                            <a
                              href={safeHttpHref(app.url)}
                              target="_blank"
                              rel="noopener noreferrer"
                              className="text-xs text-sky-400 hover:text-sky-300 inline-flex items-center gap-1 mt-0.5 break-all"
                            >
                              <span className="truncate max-w-[220px]" title={app.url}>{app.url}</span>
                              <ExternalLink className="w-3 h-3 shrink-0" />
                            </a>
                          ) : (
                            <span className="text-xs text-rose-400 inline-flex items-center gap-1 mt-0.5 break-all" title="不安全的链接协议已拦截">
                              <span className="truncate max-w-[220px]">{app.url}</span>
                            </span>
                          )}
                          {app.fallback_url && (
                            <div
                              className="text-[11px] text-teal-400/90 mt-0.5 truncate max-w-[240px] font-mono"
                              title={`灾备回退地址：${app.fallback_url}`}
                            >
                              灾备：{app.fallback_url}
                            </div>
                          )}
                          {app.description && (
                            <div className="text-xs text-slate-500 mt-0.5 line-clamp-1">{app.description}</div>
                          )}
                        </div>
                      </div>
                    </td>

                    {/* Hosting + Route Strategy */}
                    <td className="px-4 py-3.5">
                      <div className="flex flex-col gap-1.5">
                        <span
                          className={`inline-flex w-fit items-center gap-1 px-2 py-0.5 rounded-md border text-[11px] font-medium ${
                            hostingMode === 'oss_static'
                              ? 'bg-teal-500/15 border-teal-500/35 text-teal-300'
                              : 'bg-slate-800 border-slate-700 text-slate-300'
                          }`}
                        >
                          {hostingMode === 'oss_static' ? <Cloud className="w-3 h-3" /> : <Globe className="w-3 h-3" />}
                          {hostingMode === 'oss_static' ? '香港 OSS 静态包' : '企业自建网址'}
                          {pkgVer > 0 && <span className="font-mono text-teal-200 ml-0.5">v{pkgVer}</span>}
                        </span>
                        <span
                          className={`inline-flex w-fit items-center gap-1 px-2 py-0.5 rounded-md border text-[11px] font-medium ${routeMeta.badge}`}
                        >
                          <Route className="w-3 h-3" />
                          {routeMeta.short}
                        </span>
                      </div>
                    </td>

                    {/* WSS Game Relay Guardrails */}
                    <td className="px-4 py-3.5 min-w-[165px]">
                      {app.ws_relay_enabled ? (
                        <div className="space-y-1.5">
                          <div className="flex items-center justify-between text-[11px]">
                            <span className="inline-flex items-center gap-1 text-amber-300 font-medium">
                              <Wifi className="w-3 h-3" />
                              中继已开启
                            </span>
                            <span className="font-mono text-slate-300">
                              {activeConns}/{maxConns}
                            </span>
                          </div>
                          <div className="w-full h-1.5 bg-slate-800 rounded-full overflow-hidden">
                            <div
                              className={`h-full rounded-full ${
                                usedPct >= 90 ? 'bg-rose-500' : usedPct >= 75 ? 'bg-amber-500' : 'bg-emerald-500'
                              }`}
                              style={{ width: `${Math.max(4, usedPct)}%` }}
                            />
                          </div>
                          <div className="text-[10px] font-mono text-slate-400">
                            月流量 {formatBytes(usedBytes)} / {quotaGb} GB
                          </div>
                        </div>
                      ) : (
                        <span className="text-xs text-slate-500">未开启</span>
                      )}
                    </td>

                    {/* Menus & Visibility */}
                    <td className="px-4 py-3.5">
                      <div className="flex flex-col gap-1.5">
                        <div className="flex flex-wrap gap-1">
                          {app.show_in_side_menu && (
                            <span className="px-2 py-0.5 rounded-md bg-indigo-500/15 border border-indigo-500/30 text-[11px] text-indigo-300">
                              左侧菜单
                            </span>
                          )}
                          {app.show_in_attach_menu && (
                            <span className="px-2 py-0.5 rounded-md bg-amber-500/15 border border-amber-500/30 text-[11px] text-amber-300">
                              附件菜单
                            </span>
                          )}
                          {!app.show_in_side_menu && !app.show_in_attach_menu && (
                            <span className="text-xs text-slate-500">未挂载</span>
                          )}
                        </div>
                        <span
                          className={`inline-flex w-fit items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-medium ${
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
                      </div>
                    </td>

                    {/* Open mode & Compat */}
                    <td className="px-4 py-3.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-slate-800 text-[11px] text-slate-200">
                          {app.open_mode === 'external_browser' ? (
                            <Globe className="w-3 h-3 text-sky-400" />
                          ) : app.open_mode === 'fullscreen_webview' || app.open_mode === 'fullscreen' ? (
                            <Maximize2 className="w-3 h-3 text-purple-400" />
                          ) : (
                            <AppWindow className="w-3 h-3 text-emerald-400" />
                          )}
                          {OPEN_MODE_LABELS[app.open_mode] || '应用内打开'}
                        </span>
                        {app.open_mode !== 'external_browser' &&
                          (app.use_compat_proxy !== false ? (
                            <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-sky-500/15 border border-sky-500/30 text-[11px] font-medium text-sky-300">
                              <Layers className="w-3 h-3" />
                              兼容代理
                            </span>
                          ) : (
                            <span className="inline-flex items-center px-2 py-0.5 rounded-md bg-slate-800/80 border border-slate-700 text-[11px] text-slate-400">
                              直连
                            </span>
                          ))}
                        {app.allow_insecure_ssl && (
                          <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-amber-500/15 border border-amber-500/35 text-[11px] font-medium text-amber-300">
                            <ShieldAlert className="w-3 h-3" />
                            忽略证书
                          </span>
                        )}
                        {app.pinned_ssl_sha256 && (
                          <span
                            title={`已钉扎叶子证书 SHA-256 指纹：${app.pinned_ssl_sha256}`}
                            className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-emerald-500/15 border border-emerald-500/35 text-[11px] font-mono text-emerald-300"
                          >
                            SHA256:{app.pinned_ssl_sha256.slice(0, 10)}…
                          </span>
                        )}
                      </div>
                    </td>

                    {/* Sort & Status */}
                    <td className="px-4 py-3.5 whitespace-nowrap">
                      <div className="flex flex-col gap-1.5">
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
                        <span className="text-[11px] font-mono text-slate-500">排序 #{app.sort_order ?? 100}</span>
                      </div>
                    </td>

                    {/* Actions */}
                    <td className="px-4 py-3.5 text-right whitespace-nowrap space-x-1">
                      <button
                        type="button"
                        onClick={() => openEditModal(app, true)}
                        title="静态包上传与版本回滚"
                        className="p-1.5 rounded-lg bg-teal-500/15 hover:bg-teal-500/25 border border-teal-500/30 text-teal-300 cursor-pointer"
                      >
                        <Package className="w-3.5 h-3.5" />
                      </button>
                      {safeHttpHref(app.url, '') ? (
                        <a
                          href={safeHttpHref(app.url)}
                          target="_blank"
                          rel="noopener noreferrer"
                          title="新窗口测试打开"
                          className="inline-flex items-center justify-center p-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-sky-300"
                        >
                          <ExternalLink className="w-3.5 h-3.5" />
                        </a>
                      ) : (
                        <span
                          title="不安全的链接协议已拦截"
                          className="inline-flex items-center justify-center p-1.5 rounded-lg bg-slate-900 text-slate-600 cursor-not-allowed"
                        >
                          <ExternalLink className="w-3.5 h-3.5" />
                        </span>
                      )}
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
                        onClick={() => {
                          setDeleteError('');
                          setDeleteTarget(app);
                        }}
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
        <div className="fixed inset-0 z-50 bg-black/75 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="w-full max-w-2xl bg-[#111318] border border-slate-800 rounded-2xl shadow-2xl overflow-hidden">
            <div className="px-5 py-4 border-b border-slate-800 flex items-center justify-between">
              <div className="font-semibold text-white text-sm flex items-center gap-2">
                <AppWindow className="w-4 h-4 text-sky-400" />
                {editingItem ? `编辑小程序：${editingItem.title}` : '新增小程序'}
                {editingItem && Number(editingItem.current_pkg_version || 0) > 0 && (
                  <span className="px-2 py-0.5 rounded-md bg-teal-500/15 border border-teal-500/35 text-[11px] font-mono text-teal-300">
                    静态包 v{editingItem.current_pkg_version}
                  </span>
                )}
              </div>
              <button
                type="button"
                onClick={() => setModalOpen(false)}
                className="p-1 rounded-lg hover:bg-slate-800 text-slate-400 hover:text-white cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <form onSubmit={handleSave} className="p-5 space-y-5 max-h-[82vh] overflow-y-auto">
              {/* Basic Info */}
              <div className="space-y-3">
                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div className="sm:col-span-2">
                    <label className="block text-xs text-slate-400 mb-1">小程序名称 *</label>
                    <input
                      type="text"
                      required
                      value={form.title}
                      onChange={(e) => {
                        const nextTitle = e.target.value;
                        setForm((prev) => ({
                          ...prev,
                          title: nextTitle,
                          short_name: shortNameTouched ? prev.short_name : nextTitle,
                        }));
                      }}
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

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">菜单简称</label>
                    <input
                      type="text"
                      value={form.short_name}
                      onChange={(e) => {
                        const val = e.target.value;
                        setShortNameTouched(val.length > 0);
                        setForm((prev) => ({ ...prev, short_name: val }));
                      }}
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
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">Bot 用户名（选填）</label>
                    <input
                      type="text"
                      value={form.bot_username || ''}
                      onChange={(e) => setForm((prev) => ({ ...prev, bot_username: e.target.value }))}
                      placeholder="例如：game_center_bot"
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-sky-500"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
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
                  <div>
                    <label className="block text-xs text-slate-400 mb-1">自定义 SVG 图标代码（选填）</label>
                    <input
                      type="text"
                      value={form.icon_svg || ''}
                      onChange={(e) => setForm((prev) => ({ ...prev, icon_svg: e.target.value }))}
                      placeholder="<svg viewBox='0 0 24 24'>...</svg>"
                      className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-sky-500"
                    />
                  </div>
                </div>
              </div>

              {/* Stage 4: Hosting Mode & Routing Strategy */}
              <div className="bg-slate-950/70 border border-slate-800 rounded-xl p-4 space-y-3.5">
                <div className="flex items-center gap-2 text-xs font-semibold text-white">
                  <Cloud className="w-4 h-4 text-teal-400" />
                  托管方式与多线分发策略
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                  <button
                    type="button"
                    onClick={() => setForm((prev) => ({ ...prev, hosting_mode: 'external_url' }))}
                    className={`p-3 rounded-xl border text-left transition cursor-pointer ${
                      normalizeHostingMode(form.hosting_mode) === 'external_url'
                        ? 'bg-sky-500/15 border-sky-500/50 text-white'
                        : 'bg-[#111318] border-slate-800 text-slate-400 hover:border-slate-700'
                    }`}
                  >
                    <div className="flex items-center gap-2 text-xs font-semibold">
                      <Globe className="w-3.5 h-3.5 text-sky-400" />
                      企业自建网址 (external_url)
                    </div>
                    <div className="text-[11px] text-slate-400 mt-1">
                      直连企业自有 H5/游戏域名，支持配灾备地址实现断线秒切
                    </div>
                  </button>

                  <button
                    type="button"
                    onClick={() =>
                      setForm((prev) => ({
                        ...prev,
                        hosting_mode: 'oss_static',
                        url: !editingItem && (!prev.url || prev.url === 'https://' || prev.url === 'http://') ? '' : prev.url,
                      }))
                    }
                    className={`p-3 rounded-xl border text-left transition cursor-pointer ${
                      normalizeHostingMode(form.hosting_mode) === 'oss_static'
                        ? 'bg-teal-500/15 border-teal-500/50 text-white'
                        : 'bg-[#111318] border-slate-800 text-slate-400 hover:border-slate-700'
                    }`}
                  >
                    <div className="flex items-center gap-2 text-xs font-semibold">
                      <Cloud className="w-3.5 h-3.5 text-teal-400" />
                      平台香港 OSS 静态包托管 (oss_static)
                    </div>
                    <div className="text-[11px] text-slate-400 mt-1">
                      上传 ZIP 静态包直接托管至香港 OSS + 全球加速，免自建前端服务器
                    </div>
                  </button>
                </div>

                <div>
                  <label className="block text-xs text-slate-400 mb-1">
                    {normalizeHostingMode(form.hosting_mode) === 'oss_static'
                      ? '主入口页面 URL（可留空，上传静态包后自动填充）'
                      : '企业主页面 URL *'}
                  </label>
                  <input
                    type="text"
                    required={normalizeHostingMode(form.hosting_mode) === 'external_url'}
                    value={form.url}
                    onChange={(e) => setForm((prev) => ({ ...prev, url: e.target.value }))}
                    placeholder={
                      normalizeHostingMode(form.hosting_mode) === 'oss_static'
                        ? '可留空，保存并上传 ZIP 静态包后自动生成'
                        : 'https://example.com'
                    }
                    className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-sky-500"
                  />
                </div>

                <div>
                  <label className="block text-xs text-slate-400 mb-1">网络分发策略 (route_mode)</label>
                  <select
                    value={normalizeRouteMode(form.route_mode, form.use_compat_proxy)}
                    onChange={(e) =>
                      setForm((prev) => ({ ...prev, route_mode: e.target.value as MiniAppRouteMode }))
                    }
                    className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-sm text-white focus:outline-none focus:border-sky-500"
                  >
                    <option value="enterprise_first">{ROUTE_MODE_META.enterprise_first.label}</option>
                    <option value="cdn_first">{ROUTE_MODE_META.cdn_first.label}</option>
                    <option value="proxy_only">{ROUTE_MODE_META.proxy_only.label}</option>
                  </select>
                  <p className="text-[11px] text-slate-400 mt-1">
                    {ROUTE_MODE_META[normalizeRouteMode(form.route_mode, form.use_compat_proxy)].desc}
                  </p>
                </div>

                <div>
                  <label className="block text-xs text-slate-400 mb-1">
                    灾备回退地址 (fallback_url)
                    <span className="text-teal-400/90 ml-1.5">· 上传静态包后自动回填香港加速地址</span>
                  </label>
                  <input
                    type="url"
                    value={form.fallback_url || ''}
                    onChange={(e) => setForm((prev) => ({ ...prev, fallback_url: e.target.value }))}
                    placeholder="https://cdn.example.com/miniapps/your-app/v1/index.html"
                    className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-teal-500"
                  />
                </div>
              </div>

              {/* Stage 4: ZIP Drag & Drop Package Upload & Version Rollback */}
              <div
                ref={pkgSectionRef}
                className="bg-slate-950/70 border border-slate-800 rounded-xl p-4 space-y-3.5"
              >
                <div className="flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2 text-xs font-semibold text-white">
                    <FileArchive className="w-4 h-4 text-teal-400" />
                    静态包拖拽上传与历史版本回滚
                  </div>
                  {editingItem && Number(editingItem.current_pkg_version || 0) > 0 && (
                    <span className="text-[11px] font-mono text-teal-300">
                      当前生效：v{editingItem.current_pkg_version}
                    </span>
                  )}
                </div>

                {!editingItem ? (
                  <div className="px-3.5 py-3 rounded-xl bg-slate-900/70 border border-dashed border-slate-700 text-xs text-slate-400 flex items-center gap-2.5">
                    <Package className="w-4 h-4 text-slate-500 shrink-0" />
                    <span>请先点击底部「确认新增」保存小程序，随后在编辑弹窗中即可拖拽上传 ZIP 静态包并管理历史版本回滚。</span>
                  </div>
                ) : (
                  <div className="space-y-3">
                    <div>
                      <label className="block text-[11px] text-slate-400 mb-1">本次发版备注（选填）</label>
                      <input
                        type="text"
                        value={pkgNote}
                        onChange={(e) => setPkgNote(e.target.value)}
                        placeholder="例如：修复移动端分辨率适配、新增节日活动皮肤"
                        className="w-full px-3 py-1.5 bg-[#0B0D11] border border-slate-800 rounded-lg text-xs text-white focus:outline-none focus:border-teal-500"
                      />
                    </div>

                    <div
                      onDragOver={(e) => {
                        e.preventDefault();
                        setDragOverPkg(true);
                      }}
                      onDragLeave={() => setDragOverPkg(false)}
                      onDrop={(e) => {
                        e.preventDefault();
                        setDragOverPkg(false);
                        const file = e.dataTransfer.files?.[0];
                        if (file) void handleUploadPackageFile(file);
                      }}
                      onClick={() => !uploadingPkg && pkgInputRef.current?.click()}
                      className={`rounded-xl border-2 border-dashed p-5 text-center transition cursor-pointer ${
                        dragOverPkg
                          ? 'border-teal-400 bg-teal-500/10'
                          : 'border-slate-700 hover:border-teal-500/60 bg-[#0B0D11]/80'
                      } ${uploadingPkg ? 'opacity-75 pointer-events-none' : ''}`}
                    >
                      <input
                        ref={pkgInputRef}
                        type="file"
                        accept=".zip,application/zip"
                        className="hidden"
                        onChange={(e) => {
                          const file = e.target.files?.[0];
                          if (file) void handleUploadPackageFile(file);
                        }}
                      />
                      <Upload className="w-6 h-6 text-teal-400 mx-auto mb-2" />
                      <div className="text-xs font-medium text-slate-200">
                        {uploadingPkg ? `正在上传并解压分发至香港 OSS (${uploadProgress}%)...` : '拖拽 .zip 静态前端包到此处，或点击选择文件上传'}
                      </div>
                      <div className="text-[11px] text-slate-500 mt-1">
                        压缩包根目录需包含 index.html，系统自动计算 SHA-256 校验、生成版本号并回填灾备地址
                      </div>

                      {uploadingPkg && (
                        <div className="mt-3 max-w-xs mx-auto">
                          <div className="w-full h-1.5 bg-slate-800 rounded-full overflow-hidden">
                            <div
                              className="h-full bg-teal-400 transition-all duration-200"
                              style={{ width: `${uploadProgress}%` }}
                            />
                          </div>
                        </div>
                      )}
                    </div>

                    {pkgFeedback && (
                      <div
                        className={`p-3 rounded-xl border text-xs space-y-1.5 ${
                          pkgFeedback.type === 'ok'
                            ? 'bg-emerald-500/10 border-emerald-500/30 text-emerald-200'
                            : 'bg-rose-500/10 border-rose-500/30 text-rose-200'
                        }`}
                      >
                        <div className="flex items-center gap-1.5 font-medium">
                          {pkgFeedback.type === 'ok' ? (
                            <CheckCircle2 className="w-3.5 h-3.5 text-emerald-400 shrink-0" />
                          ) : (
                            <AlertCircle className="w-3.5 h-3.5 text-rose-400 shrink-0" />
                          )}
                          <span>{pkgFeedback.text}</span>
                        </div>
                        {pkgFeedback.meta && (
                          <div className="flex flex-wrap gap-3 text-[11px] font-mono text-emerald-300/90 pl-5">
                            {pkgFeedback.meta.file_count !== undefined && <span>文件数：{pkgFeedback.meta.file_count}</span>}
                            {pkgFeedback.meta.size_bytes !== undefined && <span>体积：{formatBytes(pkgFeedback.meta.size_bytes)}</span>}
                            {pkgFeedback.meta.sha256 && (
                              <span title={pkgFeedback.meta.sha256}>
                                SHA-256：{pkgFeedback.meta.sha256.slice(0, 16)}...
                              </span>
                            )}
                          </div>
                        )}
                      </div>
                    )}

                    {/* Package History List */}
                    <div className="space-y-2">
                      <div className="text-[11px] font-medium text-slate-400 flex items-center gap-1.5">
                        <Clock className="w-3 h-3" />
                        历史静态包版本（共 {pkgHistory.length} 个版本）
                      </div>
                      {pkgHistory.length === 0 ? (
                        <div className="text-xs text-slate-500 py-2 px-3 rounded-lg bg-[#0B0D11] border border-slate-800/80">
                          暂未上传过静态包版本
                        </div>
                      ) : (
                        <div className="space-y-1.5 max-h-48 overflow-y-auto pr-1">
                          {pkgHistory.map((pkg) => {
                            const isCurrent = Number(editingItem.current_pkg_version) === Number(pkg.version);
                            const isRolling = rollingBackVer === pkg.version;
                            return (
                              <div
                                key={`${pkg.version}_${pkg.sha256}`}
                                className={`p-2.5 rounded-xl border flex flex-wrap items-center justify-between gap-2 ${
                                  isCurrent
                                    ? 'bg-teal-500/10 border-teal-500/35'
                                    : 'bg-[#0B0D11] border-slate-800/90'
                                }`}
                              >
                                <div className="min-w-0 space-y-0.5">
                                  <div className="flex flex-wrap items-center gap-2 text-xs">
                                    <span className="font-mono font-bold text-white">v{pkg.version}</span>
                                    {isCurrent && (
                                      <span className="px-1.5 py-0.5 rounded bg-teal-500/20 text-teal-300 text-[10px] font-semibold">
                                        当前生效
                                      </span>
                                    )}
                                    <span className="text-[11px] text-slate-400 font-mono">
                                      {pkg.file_count} 文件 · {formatBytes(pkg.size_bytes)}
                                    </span>
                                    <span className="text-[11px] text-slate-500 font-mono">
                                      {formatShortTime(pkg.uploaded_at)}
                                    </span>
                                  </div>
                                  <div className="text-[10px] font-mono text-slate-500 truncate max-w-md" title={pkg.sha256}>
                                    SHA-256: {pkg.sha256 || '-'}
                                  </div>
                                  {pkg.note && (
                                    <div className="text-[11px] text-slate-300">备注：{pkg.note}</div>
                                  )}
                                </div>

                                {!isCurrent && (
                                  <button
                                    type="button"
                                    disabled={rollingBackVer !== null}
                                    onClick={() => setPendingRollbackPkg(pkg)}
                                    className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-amber-500/20 border border-slate-700 hover:border-amber-500/40 text-amber-300 text-xs font-medium inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
                                  >
                                    <RotateCcw className={`w-3 h-3 ${isRolling ? 'animate-spin' : ''}`} />
                                    {isRolling ? '回滚中...' : '一键回滚'}
                                  </button>
                                )}
                              </div>
                            );
                          })}
                        </div>
                      )}
                    </div>
                  </div>
                )}
              </div>

              {/* Stage 4: Online Mini-Game WebSocket Fallback Relay Guardrails */}
              <div className="bg-slate-950/70 border border-slate-800 rounded-xl p-4 space-y-3.5">
                <div className="flex items-center justify-between gap-3">
                  <div className="flex items-center gap-2 text-xs font-semibold text-white">
                    <Gamepad2 className="w-4 h-4 text-amber-400" />
                    联机小游戏 WebSocket 兜底中继护栏
                  </div>
                  <label className="inline-flex items-center gap-2 text-xs text-amber-200 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={Boolean(form.ws_relay_enabled)}
                      onChange={(e) => setForm((prev) => ({ ...prev, ws_relay_enabled: e.target.checked }))}
                      className="rounded border-slate-700 bg-slate-900 accent-amber-500"
                    />
                    启用 WS 兜底中继
                  </label>
                </div>
                <p className="text-[11px] text-slate-400 leading-relaxed">
                  H5 联机小游戏优先直连企业游戏服 WS，若用户侧网络受限可通过 <code className="text-sky-300">FdbNetworkBridge</code> 无缝切入平台 WS 中继，并受并发连接数与月流量配额保护。
                </p>

                {form.ws_relay_enabled && (
                  <div className="space-y-3 pt-1">
                    <div>
                      <label className="block text-xs text-slate-400 mb-1">企业游戏服 WS 上游地址 (ws_upstream_url)</label>
                      <input
                        type="text"
                        value={form.ws_upstream_url || ''}
                        onChange={(e) => setForm((prev) => ({ ...prev, ws_upstream_url: e.target.value }))}
                        placeholder="wss://game.example.com/ws"
                        className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-amber-500"
                      />
                    </div>

                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                      <div>
                        <label className="block text-xs text-slate-400 mb-1">单应用最大并发连接 (ws_max_conns)</label>
                        <input
                          type="number"
                          min={1}
                          max={50000}
                          value={form.ws_max_conns ?? 500}
                          onChange={(e) => setForm((prev) => ({ ...prev, ws_max_conns: Number(e.target.value) }))}
                          className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-amber-500"
                        />
                      </div>
                      <div>
                        <label className="block text-xs text-slate-400 mb-1">月度中继流量配额 (GB)</label>
                        <input
                          type="number"
                          min={1}
                          max={100000}
                          value={form.monthly_quota_gb ?? 50}
                          onChange={(e) => setForm((prev) => ({ ...prev, monthly_quota_gb: Number(e.target.value) }))}
                          className="w-full px-3 py-2 bg-[#0B0D11] border border-slate-800 rounded-xl text-sm text-white font-mono focus:outline-none focus:border-amber-500"
                        />
                      </div>
                    </div>

                    {editingItem && (
                      <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 p-3 rounded-xl bg-[#0B0D11] border border-slate-800/90">
                        <div className="space-y-1.5">
                          <div className="flex items-center justify-between text-[11px]">
                            <span className="text-slate-400 flex items-center gap-1">
                              <HardDrive className="w-3 h-3 text-teal-400" />
                              本月已用中继流量
                            </span>
                            <span className="font-mono text-slate-200">
                              {formatBytes(editUsedBytes)} / {form.monthly_quota_gb ?? 50} GB ({editTrafficPct}%)
                            </span>
                          </div>
                          <div className="w-full h-2 bg-slate-800 rounded-full overflow-hidden">
                            <div
                              className={`h-full rounded-full transition-all ${
                                editTrafficPct >= 90 ? 'bg-rose-500' : editTrafficPct >= 75 ? 'bg-amber-500' : 'bg-emerald-500'
                              }`}
                              style={{ width: `${Math.max(2, editTrafficPct)}%` }}
                            />
                          </div>
                        </div>

                        <div className="space-y-1.5">
                          <div className="flex items-center justify-between text-[11px]">
                            <span className="text-slate-400 flex items-center gap-1">
                              <Wifi className="w-3 h-3 text-sky-400" />
                              当前在线中继连接
                            </span>
                            <span className="font-mono text-slate-200">
                              {editActiveConns} / {editMaxConns} ({editConnPct}%)
                            </span>
                          </div>
                          <div className="w-full h-2 bg-slate-800 rounded-full overflow-hidden">
                            <div
                              className={`h-full rounded-full transition-all ${
                                editConnPct >= 90 ? 'bg-rose-500' : editConnPct >= 75 ? 'bg-amber-500' : 'bg-sky-500'
                              }`}
                              style={{ width: `${Math.max(2, editConnPct)}%` }}
                            />
                          </div>
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </div>

              {/* Open mode, Visibility, Sort */}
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

              {/* Menu placements & Enabled */}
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

              {/* Compat Proxy & Insecure SSL (Round 6/7 preserved) */}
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
                      默认开启：作为兼容代理兜底线路，自动绕过浏览器防嵌套限制，确保网页端窗口内顺畅打开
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
                <div className="pt-1 space-y-1.5">
                  <label className="block text-xs font-medium text-slate-300">
                    SSL 证书钉扎指纹（`pinned_ssl_sha256`，可选）
                  </label>
                  <input
                    type="text"
                    data-testid="miniapp-pinned-ssl-sha256"
                    value={form.pinned_ssl_sha256 || ''}
                    onChange={(e) => setForm((prev) => ({ ...prev, pinned_ssl_sha256: e.target.value }))}
                    placeholder="64位 SHA-256 十六进制指纹（留空保存时若开启自签证书将由服务端自动探测填充）"
                    className="w-full px-3 py-2 bg-slate-900 border border-slate-800 rounded-lg text-xs font-mono text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
                  />
                  <div className="text-[11px] text-slate-500 leading-relaxed">
                    64位 SHA-256 证书指纹，留空保存时若开启自签证书将由服务端自动探测填充；原生端（Windows / iOS）将优先严格校验该指纹防止中间人劫持。
                  </div>
                </div>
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
            {deleteError && (
              <div className="px-3 py-2 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
                <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
                <span>{deleteError}</span>
              </div>
            )}
            <div className="flex justify-end gap-2.5">
              <button
                type="button"
                disabled={deleting}
                onClick={() => {
                  setDeleteError('');
                  setDeleteTarget(null);
                }}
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

      <ConfirmActionModal
        open={Boolean(pendingRollbackPkg)}
        danger
        loading={rollingBackVer !== null}
        testId="confirm-miniapp-rollback-modal"
        confirmTestId="confirm-miniapp-rollback-submit"
        title="确认回滚生产小程序静态包？"
        description={
          pendingRollbackPkg
            ? `确定将小程序「${editingItem?.title || form.title || '当前小程序'}」回滚至历史版本 v${pendingRollbackPkg.version} 吗？`
            : ''
        }
        impactSummary={
          pendingRollbackPkg
            ? `回滚生效后，线上全部 Web / Android / iOS / Windows 客户端将立即加载 v${pendingRollbackPkg.version}（${pendingRollbackPkg.file_count} 文件 · ${formatBytes(pendingRollbackPkg.size_bytes)}）。`
            : undefined
        }
        confirmText="确认回滚"
        onCancel={() => {
          if (rollingBackVer === null) setPendingRollbackPkg(null);
        }}
        onConfirm={async () => {
          if (!pendingRollbackPkg) return;
          const ver = pendingRollbackPkg.version;
          await handleRollbackPackage(ver);
          setPendingRollbackPkg(null);
        }}
      />
    </div>
  );
}
