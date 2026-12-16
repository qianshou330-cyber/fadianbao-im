import React, { useState } from 'react';
import { ShieldCheck, Server, Lock, User, ArrowRight, AlertCircle } from 'lucide-react';
import { AdminApiClient, defaultApiBase, StoredAdminSession } from '../api';

interface Props {
  onSuccess: (session: StoredAdminSession) => void;
}

export default function LoginPage({ onSuccess }: Props) {
  const detectedBase = defaultApiBase();
  const isSameOriginHosted = Boolean(
    detectedBase &&
      typeof window !== 'undefined' &&
      !window.location.hostname.endsWith('github.io') &&
      detectedBase === window.location.origin,
  );
  const [apiBase, setApiBase] = useState(detectedBase || window.location.origin);
  const [showServerInput, setShowServerInput] = useState(!isSameOriginHosted);
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [rememberLogin, setRememberLogin] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    if (!apiBase.trim()) {
      setError('请填写后端服务地址');
      return;
    }
    setLoading(true);
    try {
      const session = await AdminApiClient.login(apiBase.trim(), username.trim(), password);
      onSuccess({ ...session, remember: rememberLogin });
    } catch (err) {
      setError(err instanceof Error ? err.message : '登录失败，请检查账号和密码');
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="min-h-screen bg-[#0B0D11] flex items-center justify-center p-4 relative overflow-hidden">
      <div className="absolute inset-0 bg-[radial-gradient(ellipse_at_top,_rgba(51,144,236,0.14),_transparent_60%)] pointer-events-none" />
      <div className="w-full max-w-md bg-[#12151B]/95 border border-slate-800/90 rounded-2xl shadow-2xl p-8 relative z-10 backdrop-blur">
        <div className="flex flex-col items-center text-center mb-7">
          <div className="w-16 h-16 rounded-2xl bg-[#181B22] border border-white/10 flex items-center justify-center mb-4 shadow-xl shadow-black/50 overflow-hidden">
            <img src="./logo.png" alt="发电报" className="w-full h-full object-cover" />
          </div>
          <div className="inline-flex items-center gap-1.5 px-2.5 py-0.5 rounded-full bg-sky-500/10 border border-sky-500/20 text-sky-400 text-xs font-medium mb-2">
            <ShieldCheck className="w-3.5 h-3.5" />
            <span>企业运维管理控制台</span>
          </div>
          <h1 className="text-2xl font-bold text-white tracking-tight">发电报管理后台</h1>
          <p className="text-sm text-slate-400 mt-1">仅限管理员登录，与普通客户端完全隔离</p>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          {showServerInput && (
            <div>
              <label className="block text-xs font-medium text-slate-400 mb-1.5">服务节点地址</label>
              <div className="relative">
                <Server className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
                <input
                  type="url"
                  value={apiBase}
                  onChange={(e) => setApiBase(e.target.value)}
                  placeholder="https://im.example.com"
                  className="w-full pl-10 pr-3.5 py-2.5 bg-slate-950/80 border border-slate-800 rounded-xl text-sm text-slate-100 placeholder-slate-600 focus:outline-none focus:border-sky-500 focus:ring-1 focus:ring-sky-500"
                />
              </div>
            </div>
          )}

          <div>
            <label className="block text-xs font-medium text-slate-400 mb-1.5">管理员账号</label>
            <div className="relative">
              <User className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
              <input
                type="text"
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                required
                className="w-full pl-10 pr-3.5 py-2.5 bg-slate-950/80 border border-slate-800 rounded-xl text-sm text-slate-100 focus:outline-none focus:border-sky-500 focus:ring-1 focus:ring-sky-500"
              />
            </div>
          </div>

          <div>
            <label className="block text-xs font-medium text-slate-400 mb-1.5">管理员密码</label>
            <div className="relative">
              <Lock className="w-4 h-4 text-slate-500 absolute left-3.5 top-1/2 -translate-y-1/2" />
              <input
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="请输入管理员密码"
                required
                className="w-full pl-10 pr-3.5 py-2.5 bg-slate-950/80 border border-slate-800 rounded-xl text-sm text-slate-100 placeholder-slate-600 focus:outline-none focus:border-sky-500 focus:ring-1 focus:ring-sky-500"
              />
            </div>
          </div>

          <label className="flex items-center gap-2 text-xs text-slate-400 select-none cursor-pointer">
            <input
              type="checkbox"
              data-testid="admin-remember-login"
              checked={rememberLogin}
              onChange={(e) => setRememberLogin(e.target.checked)}
              className="rounded border-slate-700 bg-slate-900 accent-sky-500"
            />
            <span>保持登录状态（未勾选时关闭标签页自动退出）</span>
          </label>

          {error && (
            <div className="flex items-start gap-2 p-3 rounded-xl bg-rose-500/10 border border-rose-500/20 text-rose-300 text-xs">
              <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
              <span>{error}</span>
            </div>
          )}

          <button
            type="submit"
            disabled={loading}
            className="w-full py-2.5 px-4 rounded-xl bg-[#3390ec] hover:bg-[#2a80d8] disabled:opacity-50 text-white font-semibold text-sm flex items-center justify-center gap-2 transition cursor-pointer shadow-lg shadow-sky-600/20"
          >
            <span>{loading ? '正在验证身份...' : '安全进入控制台'}</span>
            <ArrowRight className="w-4 h-4" />
          </button>
        </form>

        <div className="mt-6 pt-5 border-t border-slate-800/80 flex items-center justify-between text-xs text-slate-500">
          <span>全操作写入安全审计日志</span>
          {!showServerInput && (
            <button
              type="button"
              onClick={() => setShowServerInput(true)}
              className="text-slate-400 hover:text-sky-400 cursor-pointer"
            >
              切换节点
            </button>
          )}
        </div>
      </div>
    </div>
  );
}
