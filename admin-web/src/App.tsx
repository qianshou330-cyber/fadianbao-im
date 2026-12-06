import React, { useMemo, useState } from 'react';
import {
  LayoutDashboard,
  Users,
  MessagesSquare,
  ShieldAlert,
  Sliders,
  Smile,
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
import UsersPage from './pages/UsersPage';
import GroupsPage from './pages/GroupsPage';
import AuditPage from './pages/AuditPage';
import {
  PoliciesPage,
  ReleasesPage,
  RoutesAndLogsPage,
  StickersPage,
} from './pages/PoliciesAndOpsPages';

type TabKey = 'dashboard' | 'users' | 'groups' | 'audit' | 'policies' | 'stickers' | 'releases' | 'routes';

const NAV_ITEMS: { key: TabKey; label: string; icon: React.ReactNode }[] = [
  { key: 'dashboard', label: '运行总览', icon: <LayoutDashboard className="w-4 h-4" /> },
  { key: 'users', label: '用户与测试号', icon: <Users className="w-4 h-4" /> },
  { key: 'groups', label: '群组与频道', icon: <MessagesSquare className="w-4 h-4" /> },
  { key: 'audit', label: '消息与防撤回审计', icon: <ShieldAlert className="w-4 h-4" /> },
  { key: 'policies', label: '安全策略与邀请码', icon: <Sliders className="w-4 h-4" /> },
  { key: 'stickers', label: '公共贴纸包', icon: <Smile className="w-4 h-4" /> },
  { key: 'releases', label: '客户端热更新', icon: <Rocket className="w-4 h-4" /> },
  { key: 'routes', label: '抗DDoS与操作日志', icon: <Network className="w-4 h-4" /> },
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

  return (
    <div className="min-h-screen bg-slate-950 text-slate-100 flex">
      {/* Left Navigation Sidebar */}
      <aside className="w-64 shrink-0 bg-slate-900/90 border-r border-slate-800 flex flex-col">
        <div className="h-16 px-5 border-b border-slate-800 flex items-center gap-3">
          <img src="./logo.png" alt="发电报" className="w-8 h-8 rounded-lg object-cover" />
          <div>
            <div className="font-bold text-white text-sm leading-tight">发电报管理后台</div>
            <div className="text-[11px] text-emerald-400 font-medium">Admin Console v3.0</div>
          </div>
        </div>

        <nav className="flex-1 p-3 space-y-1">
          {NAV_ITEMS.map((item) => {
            const active = tab === item.key;
            return (
              <button
                key={item.key}
                onClick={() => setTab(item.key)}
                className={`w-full flex items-center gap-3 px-3.5 py-2.5 rounded-xl text-sm font-medium transition cursor-pointer ${
                  active
                    ? 'bg-emerald-600/20 text-emerald-300 border border-emerald-500/30'
                    : 'text-slate-400 hover:bg-slate-800/70 hover:text-slate-100 border border-transparent'
                }`}
              >
                {item.icon}
                <span>{item.label}</span>
              </button>
            );
          })}
        </nav>

        <div className="p-4 border-t border-slate-800 space-y-3">
          <a
            href={`https://qianshou330-cyber.github.io/fadianbao-im/?server=${encodeURIComponent(session.apiBase)}`}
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
        <header className="h-16 px-6 border-b border-slate-800 bg-slate-900/40 flex items-center justify-between">
          <div className="text-xs text-slate-400 flex items-center gap-2">
            <span className="w-2 h-2 rounded-full bg-emerald-400 animate-pulse" />
            <span>已安全连接私有节点：</span>
            <code className="text-slate-200">{session.apiBase}</code>
          </div>
          <span className="text-xs text-slate-500">独立管理系统 · RBAC 权限隔离</span>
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
          {tab === 'users' && (
            <UsersPage
              client={client}
              autoOpenBatch={autoOpenBatch}
              onConsumedAutoOpen={() => setAutoOpenBatch(false)}
            />
          )}
          {tab === 'groups' && <GroupsPage client={client} />}
          {tab === 'audit' && <AuditPage client={client} />}
          {tab === 'policies' && <PoliciesPage client={client} />}
          {tab === 'stickers' && <StickersPage client={client} />}
          {tab === 'releases' && <ReleasesPage client={client} />}
          {tab === 'routes' && <RoutesAndLogsPage client={client} />}
        </div>
      </main>
    </div>
  );
}
