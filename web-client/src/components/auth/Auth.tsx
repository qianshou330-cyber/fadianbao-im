import '../../global/actions/initial';

import type { FormEvent } from 'react';
import { memo, useEffect, useRef, useState } from '../../lib/teact/teact';
import { withGlobal } from '../../global';

import type { GlobalState } from '../../global/types';

import { fdbClient } from '../../api/fadianbao/client';
import {
  discoverHealthyEndpoint,
  getServerBaseUrl,
  probeServerHealth,
  type RouteHealthResult,
  setServerBaseUrl,
} from '../../api/fadianbao/endpointRouter';
import { fdbFeatureFlags, useFdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { IS_TAURI } from '../../util/browser/globalEnvironment';
import { IS_MAC_OS } from '../../util/browser/windowEnvironment';

import './Auth.scss';
import './FdbAuth.scss';

type StateProps = {
  authState: GlobalState['auth']['state'];
};

function isLikelyNetworkError(err: any): boolean {
  const raw = String(err?.message || '').trim();
  return !raw || /failed to fetch|networkerror|load failed|fetch|abort|timeout|direct\/proxy/i.test(raw);
}

function formatFriendlyError(err: any): string {
  const raw = String(err?.message || '').trim();
  if (isLikelyNetworkError(err)) {
    return '网络连接异常，请检查网络状态后重试';
  }
  return raw;
}

const Auth = (_props: StateProps) => {
  const { isAllowed, registrationMode } = useFdbFeatureFlags();
  const canRegister = isAllowed('allow_user_register') && registrationMode !== 'admin_only';
  const needsInvite = registrationMode === 'invite_only';

  const [mode, setMode] = useState<'login' | 'register'>('login');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [nickname, setNickname] = useState('');
  const [inviteCode, setInviteCode] = useState('');
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [errorMsg, setErrorMsg] = useState('');
  const [isNetError, setIsNetError] = useState(false);

  // Hidden 5-tap version route modal (invisible to ordinary commercial users; also reachable via network-error diagnose button)
  const [showRouteModal, setShowRouteModal] = useState(false);
  const [serverUrl, setServerUrl] = useState(() => getServerBaseUrl());
  const [health, setHealth] = useState<RouteHealthResult | undefined>();
  const [isChecking, setIsChecking] = useState(false);
  const tapCountRef = useRef(0);
  const tapTimerRef = useRef<number | undefined>(undefined);

  useEffect(() => {
    const initial = getServerBaseUrl();
    setServerUrl(initial);
    void fdbFeatureFlags.fetchPublicConfig(initial);
  }, []);

  useEffect(() => {
    if (!canRegister && mode === 'register') {
      setMode('login');
    }
  }, [canRegister, mode]);

  const handleVersionTap = () => {
    tapCountRef.current += 1;
    if (tapTimerRef.current) {
      window.clearTimeout(tapTimerRef.current);
    }
    if (tapCountRef.current >= 5) {
      tapCountRef.current = 0;
      const cur = getServerBaseUrl();
      setServerUrl(cur);
      setShowRouteModal(true);
      void runHealthCheck(cur);
      return;
    }
    tapTimerRef.current = window.setTimeout(() => {
      tapCountRef.current = 0;
    }, 3000);
  };

  const runHealthCheck = async (targetUrl: string) => {
    setIsChecking(true);
    const result = await probeServerHealth(targetUrl);
    setHealth(result);
    setIsChecking(false);
  };

  const handleSaveServer = async () => {
    const saved = setServerBaseUrl(serverUrl);
    setServerUrl(saved);
    await runHealthCheck(saved);
    await fdbFeatureFlags.fetchPublicConfig(saved);
  };

  const handleAutoDiscover = async () => {
    setIsChecking(true);
    const best = await discoverHealthyEndpoint();
    if (best) {
      setServerUrl(best.url);
      setHealth(best);
      if (best.ok) {
        setErrorMsg('');
        setIsNetError(false);
      }
      await fdbFeatureFlags.fetchPublicConfig(best.url);
    }
    setIsChecking(false);
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    setIsNetError(false);
    if (!username.trim() || !password) {
      setErrorMsg('请输入账号和密码');
      return;
    }

    const activeServer = getServerBaseUrl();
    setIsSubmitting(true);
    try {
      if (mode === 'login' || !canRegister) {
        await fdbClient.login({
          username: username.trim(),
          password,
          serverUrl: activeServer,
        });
      } else {
        await fdbClient.register({
          username: username.trim(),
          password,
          nickname: nickname.trim() || username.trim(),
          inviteCode: inviteCode.trim(),
          serverUrl: activeServer,
        });
      }
    } catch (err: any) {
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSubmitting(false);
    }
  };

  return (
    <div
      className="FdbAuth"
      data-tauri-drag-region={IS_TAURI && IS_MAC_OS ? true : undefined}
    >
      <div className="FdbAuth__card">
        <div className="FdbAuth__logoWrap">
          <img
            src="./fadianbao-logo.png"
            alt="发电报"
            className="FdbAuth__logoImg"
          />
        </div>

        <h1 className="FdbAuth__title">发电报</h1>
        <p className="FdbAuth__subtitle">
          安全、极速的私有加密即时通讯
        </p>

        {canRegister && (
          <div className="FdbAuth__tabs" role="tablist">
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'login'}
              className={`FdbAuth__tab ${mode === 'login' ? 'FdbAuth__tab--active' : ''}`}
              onClick={() => { setMode('login'); setErrorMsg(''); setIsNetError(false); }}
            >
              账号登录
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'register'}
              className={`FdbAuth__tab ${mode === 'register' ? 'FdbAuth__tab--active' : ''}`}
              onClick={() => { setMode('register'); setErrorMsg(''); setIsNetError(false); }}
            >
              注册新号
            </button>
          </div>
        )}

        <form className="FdbAuth__form" onSubmit={handleSubmit}>
          <div className="FdbAuth__field">
            <label className="FdbAuth__label" htmlFor="fdb-username">用户名 / 手机号</label>
            <input
              id="fdb-username"
              name="username"
              type="text"
              autoComplete="username"
              className="FdbAuth__input"
              placeholder="请输入用户名或手机号"
              value={username}
              onInput={(e) => setUsername((e.target as HTMLInputElement).value)}
              disabled={isSubmitting}
            />
          </div>

          {canRegister && mode === 'register' && (
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-nickname">显示昵称</label>
              <input
                id="fdb-nickname"
                name="nickname"
                type="text"
                className="FdbAuth__input"
                placeholder="聊天中展示的昵称"
                value={nickname}
                onInput={(e) => setNickname((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
            </div>
          )}

          <div className="FdbAuth__field">
            <label className="FdbAuth__label" htmlFor="fdb-password">登录密码</label>
            <input
              id="fdb-password"
              name="password"
              type="password"
              autoComplete={mode === 'login' ? 'current-password' : 'new-password'}
              className="FdbAuth__input"
              placeholder="请输入登录密码"
              value={password}
              onInput={(e) => setPassword((e.target as HTMLInputElement).value)}
              disabled={isSubmitting}
            />
          </div>

          {canRegister && mode === 'register' && (
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-invite">
                {needsInvite ? '管理员邀请码' : '管理员邀请码（选填）'}
              </label>
              <input
                id="fdb-invite"
                name="inviteCode"
                type="text"
                className="FdbAuth__input"
                placeholder={needsInvite ? '请输入管理员的 6 位专属邀请码' : '填写后注册成功自动加该管理员为好友'}
                value={inviteCode}
                onInput={(e) => setInviteCode((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
            </div>
          )}

          {errorMsg && (
            <div className="FdbAuth__error" role="alert">
              <div>{errorMsg}</div>
              {isNetError && (
                <button
                  type="button"
                  className="FdbAuth__smallBtn"
                  style="margin-top: 8px; font-size: 12px;"
                  onClick={() => {
                    const cur = getServerBaseUrl();
                    setServerUrl(cur);
                    setShowRouteModal(true);
                    void handleAutoDiscover();
                  }}
                >
                  一键测速诊断
                </button>
              )}
            </div>
          )}

          <button
            type="submit"
            className="FdbAuth__submit"
            disabled={isSubmitting}
          >
            {isSubmitting
              ? (mode === 'login' ? '正在安全登录…' : '正在创建账号…')
              : (mode === 'login' ? '登录发电报' : '注册并进入聊天')}
          </button>
        </form>

        <div className="FdbAuth__footer">
          <button
            type="button"
            className="FdbAuth__versionBtn"
            onClick={handleVersionTap}
          >
            发电报 v3.4.1
          </button>
        </div>
      </div>

      {showRouteModal && (
        <div
          className="FdbAuth__modalBackdrop"
          role="dialog"
          aria-modal="true"
          aria-label="网络线路设置"
          onClick={() => setShowRouteModal(false)}
        >
          <div className="FdbAuth__modal" onClick={(e) => e.stopPropagation()}>
            <div className="FdbAuth__modalHeader">
              <h3>网络线路设置</h3>
              <button
                type="button"
                className="FdbAuth__modalClose"
                onClick={() => setShowRouteModal(false)}
                aria-label="关闭"
              >
                ✕
              </button>
            </div>
            <div className="FdbAuth__serverHeader">
              <span>服务器线路地址</span>
              {health && (
                <span
                  className={`FdbAuth__statusBadge ${
                    health.ok ? 'FdbAuth__statusBadge--ok' : 'FdbAuth__statusBadge--fail'
                  }`}
                >
                  {health.ok ? `● 在线 ${health.latencyMs}ms` : '● 连接异常'}
                </span>
              )}
            </div>
            <div className="FdbAuth__serverRow">
              <input
                type="url"
                aria-label="服务器地址"
                className="FdbAuth__serverInput"
                value={serverUrl}
                placeholder="https://im.example.com"
                onInput={(e) => setServerUrl((e.target as HTMLInputElement).value)}
              />
            </div>
            <div className="FdbAuth__modalActions">
              <button
                type="button"
                className="FdbAuth__smallBtn"
                onClick={() => void handleAutoDiscover()}
                disabled={isChecking}
              >
                自动优选
              </button>
              <button
                type="button"
                className="FdbAuth__smallBtn FdbAuth__smallBtn--primary"
                onClick={() => void handleSaveServer()}
                disabled={isChecking}
              >
                {isChecking ? '检测中…' : '保存并测速'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
};

export default memo(withGlobal(
  (global): Complete<StateProps> => {
    return {
      authState: global.auth.state,
    };
  },
)(Auth));
