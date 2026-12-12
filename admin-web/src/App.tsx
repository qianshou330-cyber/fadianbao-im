import React, { useMemo, useState } from 'react';
import {
  LayoutDashboard,
  Activity,
  Users,
  MessagesSquare,
  ShieldAlert,
  Flag,
  Sliders,
  ToggleRight,
  Smile,
  AppWindow,
  Rocket,
  Network,
  LogOut,
  ExternalLink,
} from 'lucide-react';
import {
  AdminApiClient,
  loadAdminSession,
  saveAdminSession,
  StoredAdminSession,
} from './api';
import LoginPage from './pages/LoginPage';
import DashboardPage from './pages/DashboardPage';
import HealthWatchdogPage from './pages/HealthWatchdogPage';
import FeatureFlagsPage from './pages/FeatureFlagsPage';
import UsersPage from './pages/UsersPage';
import GroupsPage from './pages/GroupsPage';
import AuditPage from './pages/AuditPage';
import ReportsPage from './pages/ReportsPage';
import MiniAppsPage from './pages/MiniAppsPage';
import {
  PoliciesPage,
  ReleasesPage,
  RoutesAndLogsPage,
  StickersPage,
} from './pages/PoliciesAndOpsPages';

type TabKey =
  | 'dashboard'
  | 'health'
  | 'features'
  | 'users'
  | 'groups'
  | 'audit'
  | 'reports'
  | 'policies'
  | 'stickers'
  | 'mini_apps'
  | 'releases'
  | 'routes';

const NAV_ITEMS: { key: TabKey; label: string; icon: React.ReactNode }[] = [
  { key: 'dashboard', label: '运行总览', icon: <LayoutDashboard className="w-4 h-4" /> },
  { key: 'health', label: '健康巡检与修复', icon: <Activity className="w-4 h-4" /> },
  { key: 'features', label: '功能总控开关', icon: <ToggleRight className="w-4 h-4" /> },
  { key: 'users', label: '用户账号管理', icon: <Users className="w-4 h-4" /> },
  { key: 'groups', label: '群组与频道', icon: <MessagesSquare className="w-4 h-4" /> },
  { key: 'audit', label: '消息与防撤回审计', icon: <ShieldAlert className="w-4 h-4" /> },
  { key: 'reports', label: '举报审核中心', icon: <Flag className="w-4 h-4" /> },
  { key: 'policies', label: '安全策略与邀请码', icon: <Sliders className="w-4 h-4" /> },
  { key: 'stickers', label: '公共贴纸包', icon: <Smile className="w-4 h-4" /> },
  { key: 'mini_apps', label: '小程序管理', icon: <AppWindow className="w-4 h-4" /> },
  { key: 'releases', label: '客户端版本发布', icon: <Rocket className="w-4 h-4" /> },
  { key: 'routes', label: '高可用线路与日志', icon: <Network className="w-4 h-4" /> },
];

export default function App() {
  const [session, setSession] = useState<StoredAdminSession | null>(() => loadAdminSession());
  const [tab, setTab] = useState<TabKey>('dashboard');
  const [autoOpenBatch, setAutoOpenBatch] = useState(false);

  const client = useMemo(
    () => (session ? new AdminApiClient(session.apiBase, session.token) : null),
    [session],
  );

  if (!session || !client) {
    return (
      <LoginPage
        onSuccess={(s) => {
          saveAdminSession(s);
          setSession(s);
        }}
      />
    );
  }

  const handleLogout = () => {
    saveAdminSession(null);
    setSession(null);
  };

  const webChatHref = `${session.apiBase.replace(/\/+$/, '')}/`;

  return (
    <div className="min-h-screen bg-[#0B0D11] text-slate-100 flex">
      {/* Left Navigation Sidebar */}
      <aside className="w-64 shrink-0 bg-[#111318] border-r border-slate-800/90 flex flex-col">
        <div className="h-16 px-5 border-b border-slate-800/90 flex items-center gap-3">
          <img
            src="./logo.png"
            alt="发电报"
            className="w-9 h-9 rounded-xl object-cover ring-1 ring-white/15 shadow-md"
          />
          <div>
            <div className="font-bold text-white text-sm leading-tight">发电报管理后台</div>
            <div className="text-[11px] text-sky-400 font-medium">企业管理控制台</div>
          </div>
        </div>

        <nav className="flex-1 p-3 space-y-1">
          {NAV_ITEMS.map((item) => {
            const active = tab === item.key;
            return (
              <button
                key={item.key}
                data-admin-tab={item.key}
                onClick={() => setTab(item.key)}
                className={`w-full flex items-center gap-3 px-3.5 py-2.5 rounded-xl text-sm font-medium transition cursor-pointer ${
                  active
                    ? 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                    : 'text-slate-400 hover:bg-slate-800/70 hover:text-slate-100 border border-transparent'
                }`}
              >
                {item.icon}
                <span>{item.label}</span>
              </button>
            );
          })}
        </nav>

        <div className="p-4 border-t border-slate-800/90 space-y-3">
          <a
            href={webChatHref}
            target="_blank"
            rel="noreferrer"
            className="w-full px-3 py-2 rounded-xl bg-slate-800/80 hover:bg-slate-800 text-xs text-sky-300 flex items-center justify-between"
          >
            <span>打开网页聊天端</span>
            <ExternalLink className="w-3.5 h-3.5" />
          </a>
          <div className="flex items-center justify-between">
            <div className="min-w-0">
              <div className="text-xs font-semibold text-white truncate">{session.user.nickname}</div>
              <div className="text-[11px] text-slate-500 truncate">@{session.user.username}</div>
            </div>
            <button
              onClick={handleLogout}
              title="退出后台"
              className="p-2 rounded-lg bg-slate-800 hover:bg-rose-500/20 text-slate-400 hover:text-rose-300 cursor-pointer"
            >
              <LogOut className="w-4 h-4" />
            </button>
          </div>
        </div>
      </aside>

      {/* Main Content Workspace */}
      <main className="flex-1 min-w-0 flex flex-col">
        <header className="h-16 px-6 border-b border-slate-800/90 bg-[#111318]/60 flex items-center justify-between">
          <div className="text-xs text-slate-400 flex items-center gap-2">
            <span className="w-2 h-2 rounded-full bg-emerald-400 animate-pulse" />
            <span>运行节点：</span>
            <code className="text-slate-200">{session.apiBase}</code>
          </div>
          <span className="text-xs text-slate-500">商业版独立管理控制台 · 权限隔离</span>
        </header>

        <div className="flex-1 p-6 overflow-y-auto">
          {tab === 'dashboard' && (
            <DashboardPage
              client={client}
              onJumpToUsersBatch={() => {
                setAutoOpenBatch(true);
                setTab('users');
              }}
            />
          )}
          {tab === 'health' && <HealthWatchdogPage client={client} />}
          {tab === 'features' && <FeatureFlagsPage client={client} />}
          {tab === 'users' && (
            <UsersPage
              client={client}
              currentUserRole={session.user.role}
              autoOpenBatch={autoOpenBatch}
              onConsumedAutoOpen={() => setAutoOpenBatch(false)}
            />
          )}
          {tab === 'groups' && <GroupsPage client={client} />}
          {tab === 'audit' && <AuditPage client={client} />}
          {tab === 'reports' && <ReportsPage client={client} />}
          {tab === 'policies' && <PoliciesPage client={client} />}
          {tab === 'stickers' && <StickersPage client={client} />}
          {tab === 'mini_apps' && <MiniAppsPage client={client} />}
          {tab === 'releases' && <ReleasesPage client={client} />}
          {tab === 'routes' && <RoutesAndLogsPage client={client} />}
        </div>
      </main>
    </div>
  );
}
