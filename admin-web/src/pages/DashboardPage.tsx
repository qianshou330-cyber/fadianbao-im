import React, { useEffect, useState } from 'react';
import {
  Users,
  Radio,
  MessageSquare,
  ShieldAlert,
  Layers,
  HardDrive,
  RefreshCw,
  Sparkles,
  Server,
  AlertCircle,
} from 'lucide-react';
import { AdminApiClient, DashboardStats, formatClusterNodeLabel, SystemSettings } from '../api';

interface Props {
  client: AdminApiClient;
  onJumpToUsersBatch: () => void;
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

export default function DashboardPage({ client, onJumpToUsersBatch }: Props) {
  const [stats, setStats] = useState<DashboardStats | null>(null);
  const [settings, setSettings] = useState<SystemSettings | null>(null);
  const [meta, setMeta] = useState({ clusterId: '', wsUrl: '' });
  const [stickerCounts, setStickerCounts] = useState<{ total: number; builtin: number; custom: number }>({
    total: 0,
    builtin: 0,
    custom: 0,
  });
  const [loading, setLoading] = useState(true);
  const [errorMsg, setErrorMsg] = useState('');
  const [revealWsUrl, setRevealWsUrl] = useState(false);

  const load = async () => {
    setLoading(true);
    setErrorMsg('');
    try {
      const [res, stickerRes] = await Promise.all([
        client.getDashboard(),
        client.listStickers().catch(() => ({ packs: [] })),
      ]);
      setStats(res.stats);
      setSettings(res.settings);
      setMeta({ clusterId: res.cluster_id, wsUrl: res.ws_url });
      const packs = stickerRes.packs || [];
      const builtin = packs.filter((p) => Boolean(p.is_builtin)).length;
      const custom = packs.length - builtin;
      const total = Math.max(res.stats?.sticker_packs ?? 0, packs.length);
      setStickerCounts({ total, builtin, custom });
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '加载仪表盘数据失败，请稍后重试');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const maxMsgs = Math.max(1, ...(stats?.daily_trend.map((d) => d.messages) || [1]));
  const wsDisplay = formatClusterNodeLabel(meta.wsUrl, '香港生产集群 · 实时通道');
  const totalStickerPacks = Math.max(stats?.sticker_packs ?? 0, stickerCounts.total);
  const stickerSubText =
    stickerCounts.builtin > 0
      ? `贴纸包 ${totalStickerPacks} 套（内置 ${stickerCounts.builtin} · 自定义 ${stickerCounts.custom}）`
      : `贴纸包 ${totalStickerPacks} 套`;

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="text-xl font-bold text-white">运行总览仪表盘</h2>
          <p className="text-sm text-slate-400 mt-0.5">
            集群标识 <code className="text-emerald-400">{meta.clusterId || '-'}</code> · 实时信令{' '}
            <button
              type="button"
              onClick={() => setRevealWsUrl((v) => !v)}
              title={revealWsUrl ? '点击隐藏原始信令地址' : '点击查看原始信令地址'}
              className="text-sky-400 hover:text-sky-300 cursor-pointer"
            >
              {revealWsUrl ? <code>{meta.wsUrl || '-'}</code> : <span>{wsDisplay.label}</span>}
            </button>
          </p>
        </div>
        <div className="flex items-center gap-2.5">
          <button
            onClick={onJumpToUsersBatch}
            className="px-4 py-2 rounded-xl bg-[#3390ec] hover:bg-[#2a80d8] text-white text-sm font-semibold inline-flex items-center gap-2 cursor-pointer transition"
          >
            <Sparkles className="w-4 h-4" />
            批量创建成员账号
          </button>
          <button
            onClick={() => void load()}
            disabled={loading}
            className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
            刷新
          </button>
        </div>
      </div>

      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* KPI Cards */}
      <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-6 gap-4">
        <KpiCard
          icon={<Radio className="w-5 h-5 text-emerald-400" />}
          label="当前在线"
          value={`${stats?.online_users ?? 0}`}
          sub={`${stats?.online_sessions ?? 0} 个活跃设备连接`}
          accent="emerald"
        />
        <KpiCard
          icon={<Users className="w-5 h-5 text-sky-400" />}
          label="注册用户"
          value={`${stats?.total_users ?? 0}`}
          sub={`正常启用 ${stats?.active_users ?? 0} 人`}
          accent="sky"
        />
        <KpiCard
          icon={<MessageSquare className="w-5 h-5 text-indigo-400" />}
          label="今日消息"
          value={`${stats?.today_messages ?? 0}`}
          sub={`历史总计 ${stats?.total_messages ?? 0} 条`}
          accent="indigo"
        />
        <KpiCard
          icon={<ShieldAlert className="w-5 h-5 text-amber-400" />}
          label="防撤回留存"
          value={`${stats?.recalled_retained ?? 0}`}
          sub={
            (settings?.anti_recall_mode || 'hide_member_revoke') === 'hide_member_revoke'
              ? '模式：隐藏普通成员撤回（默认）'
              : settings?.anti_recall_mode === 'allow_normal'
                ? '模式：允许正常撤回'
                : settings?.anti_recall_policy === 'all_users'
                  ? '模式：留痕防撤回（全员可见）'
                  : '模式：留痕防撤回（仅管理员可见）'
          }
          accent="amber"
        />
        <KpiCard
          icon={<Layers className="w-5 h-5 text-purple-400" />}
          label="群组 / 频道"
          value={`${stats?.total_groups ?? 0} / ${stats?.total_channels ?? 0}`}
          sub={stickerSubText}
          accent="purple"
        />
        <KpiCard
          icon={<HardDrive className="w-5 h-5 text-teal-400" />}
          label="媒体存储"
          value={formatBytes(stats?.total_media_bytes ?? 0)}
          sub={stats?.engine_mode === 'wukongim_cluster' ? 'WuKongIM 集群模式' : '内置 WS 单容器模式'}
          accent="teal"
        />
      </div>

      {/* 7-day trend bar chart + system posture */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-5">
        <div className="lg:col-span-2 bg-slate-900/80 border border-slate-800 rounded-2xl p-5">
          <div className="flex items-center justify-between mb-4">
            <h3 className="text-sm font-semibold text-white">近 7 日消息活跃趋势</h3>
            <span className="text-xs text-slate-400">按自然日实时统计</span>
          </div>
          <div className="h-48 flex items-end justify-between gap-3 pt-4">
            {(stats?.daily_trend ?? []).map((d) => {
              const pct = Math.max(6, Math.round((d.messages / maxMsgs) * 100));
              return (
                <div key={d.date} className="flex-1 flex flex-col items-center gap-2">
                  <span className="text-xs font-mono text-emerald-400">{d.messages}</span>
                  <div className="w-full max-w-[44px] h-32 bg-slate-800/70 rounded-lg flex items-end overflow-hidden">
                    <div
                      className="w-full bg-gradient-to-t from-emerald-600 to-teal-400 rounded-t-lg transition-all duration-500"
                      style={{ height: `${pct}%` }}
                    />
                  </div>
                  <span className="text-[11px] text-slate-500">{d.date.slice(5)}</span>
                </div>
              );
            })}
          </div>
        </div>

        <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
          <div className="flex items-center gap-2">
            <Server className="w-4 h-4 text-emerald-400" />
            <h3 className="text-sm font-semibold text-white">核心安全与网关状态</h3>
          </div>
          <div className="space-y-2.5 text-sm">
            <Row label="实时通讯内核" value={stats?.engine_mode === 'wukongim_cluster' ? 'WuKongIM v3 集群' : 'Go 内置 WS Hub'} ok />
            <Row
              label="注册策略"
              value={
                settings?.registration_mode === 'sms_open'
                  ? '短信验证码（邀请码选填）'
                  : settings?.registration_mode === 'sms_and_invite'
                    ? '短信验证码 + 邀请码'
                    : settings?.registration_mode === 'open'
                      ? '开放注册'
                      : settings?.registration_mode === 'admin_only'
                        ? '仅管理员开号'
                        : '仅邀请码注册'
              }
              ok
            />
            <Row
              label="消息自动留存"
              value={`群聊 ${settings?.group_message_retention_days === 0 ? '永久' : `${settings?.group_message_retention_days ?? 3} 天`} / 私聊 ${settings?.private_message_retention_days === 0 ? '永久' : `${settings?.private_message_retention_days ?? 30} 天`}`}
              ok
            />
            <Row
              label="防撤回策略"
              value={
                (settings?.anti_recall_mode || 'hide_member_revoke') === 'hide_member_revoke'
                  ? '隐藏普通成员撤回（推荐）'
                  : settings?.anti_recall_mode === 'allow_normal'
                    ? '允许正常撤回'
                    : settings?.anti_recall_policy === 'all_users'
                      ? '留痕防撤回（全员可见）'
                      : '留痕防撤回（仅管理员可见）'
              }
              ok
            />
            <Row
              label="快捷群发权限"
              value={settings?.broadcast_policy === 'all_users' ? '全员可用' : '仅管理员可用'}
              ok
            />
            <Row
              label="待处理举报"
              value={stats?.pending_reports ? `${stats.pending_reports} 条待审核` : '0 条待审核'}
              ok={!stats?.pending_reports}
            />
          </div>
        </div>
      </div>
    </div>
  );
}

function KpiCard({
  icon,
  label,
  value,
  sub,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
  accent: string;
}) {
  return (
    <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between">
      <div className="flex items-center justify-between mb-3">
        <span className="text-xs font-medium text-slate-400">{label}</span>
        {icon}
      </div>
      <div className="text-2xl font-bold text-white tracking-tight">{value}</div>
      <div className="text-[11px] text-slate-500 mt-1 truncate">{sub}</div>
    </div>
  );
}

function Row({ label, value, ok }: { label: string; value: string; ok?: boolean }) {
  return (
    <div className="flex items-center justify-between py-2 border-b border-slate-800/70 last:border-0">
      <span className="text-slate-400 text-xs">{label}</span>
      <span className={`text-xs font-medium ${ok ? 'text-emerald-400' : 'text-amber-400'}`}>{value}</span>
    </div>
  );
}
