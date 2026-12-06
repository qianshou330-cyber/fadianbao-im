import '../../global/actions/initial';

import type { FormEvent } from 'react';
import { memo, useEffect, useState } from '../../lib/teact/teact';
import { withGlobal } from '../../global';

import type { GlobalState } from '../../global/types';

import { fdbClient } from '../../api/fadianbao/client';
import {
  discoverHealthyEndpoint,
  getAdminConsoleUrl,
  getServerBaseUrl,
  probeServerHealth,
  type RouteHealthResult,
  setServerBaseUrl,
} from '../../api/fadianbao/endpointRouter';
import { IS_TAURI } from '../../util/browser/globalEnvironment';
import { IS_MAC_OS } from '../../util/browser/windowEnvironment';

import './Auth.scss';
import './FdbAuth.scss';

type StateProps = {
  authState: GlobalState['auth']['state'];
};

const Auth = (_props: StateProps) => {
  const [mode, setMode] = useState<'login' | 'register'>('login');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [nickname, setNickname] = useState('');
  const [inviteCode, setInviteCode] = useState('');
  const [serverUrl, setServerUrl] = useState(() => getServerBaseUrl());
  const [health, setHealth] = useState<RouteHealthResult | undefined>();
  const [isChecking, setIsChecking] = useState(false);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [errorMsg, setErrorMsg] = useState('');

  const runHealthCheck = async (targetUrl: string) => {
    setIsChecking(true);
    const result = await probeServerHealth(targetUrl);
    setHealth(result);
    setIsChecking(false);
  };

  useEffect(() => {
    void runHealthCheck(serverUrl);
  }, []);

  const handleSaveServer = () => {
    const saved = setServerBaseUrl(serverUrl);
    setServerUrl(saved);
    void runHealthCheck(saved);
  };

  const handleAutoDiscover = async () => {
    setIsChecking(true);
    const best = await discoverHealthyEndpoint();
    if (best) {
      setServerUrl(best.url);
      setHealth(best);
    }
    setIsChecking(false);
  };

  const handleFillTestAccount = (account: 'test01' | 'test02') => {
    setMode('login');
    setUsername(account);
    setPassword('Test123456!');
    setErrorMsg('');
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    if (!username.trim() || !password) {
      setErrorMsg('请输入账号和密码');
      return;
    }

    const savedUrl = setServerBaseUrl(serverUrl);
    setServerUrl(savedUrl);
    setIsSubmitting(true);
    try {
      if (mode === 'login') {
        await fdbClient.login({
          username: username.trim(),
          password,
          serverUrl: savedUrl,
        });
      } else {
        await fdbClient.register({
          username: username.trim(),
          password,
          nickname: nickname.trim() || username.trim(),
          inviteCode: inviteCode.trim(),
          serverUrl: savedUrl,
        });
      }
    } catch (err: any) {
      setErrorMsg(err?.message || '登录失败，请检查服务器地址与账号密码');
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleOpenAdmin = () => {
    const adminUrl = getAdminConsoleUrl(serverUrl);
    window.open(adminUrl, '_blank', 'noopener,noreferrer');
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
          1:1 复刻官方体验 · 私有高可用加密即时通讯
        </p>

        <div className="FdbAuth__tabs" role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'login'}
            className={`FdbAuth__tab ${mode === 'login' ? 'FdbAuth__tab--active' : ''}`}
            onClick={() => { setMode('login'); setErrorMsg(''); }}
          >
            账号登录
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'register'}
            className={`FdbAuth__tab ${mode === 'register' ? 'FdbAuth__tab--active' : ''}`}
            onClick={() => { setMode('register'); setErrorMsg(''); }}
          >
            注册新号
          </button>
        </div>

        <form className="FdbAuth__form" onSubmit={handleSubmit}>
          <div className="FdbAuth__field">
            <label className="FdbAuth__label" htmlFor="fdb-username">用户名 / 手机号</label>
            <input
              id="fdb-username"
              name="username"
              type="text"
              autoComplete="username"
              className="FdbAuth__input"
              placeholder="例如 test01"
              value={username}
              onInput={(e) => setUsername((e.target as HTMLInputElement).value)}
              disabled={isSubmitting}
            />
          </div>

          {mode === 'register' && (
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
              placeholder="请输入密码"
              value={password}
              onInput={(e) => setPassword((e.target as HTMLInputElement).value)}
              disabled={isSubmitting}
            />
          </div>

          {mode === 'register' && (
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-invite">邀请码（开放注册时可留空）</label>
              <input
                id="fdb-invite"
                name="inviteCode"
                type="text"
                className="FdbAuth__input"
                placeholder="如 FDB2026"
                value={inviteCode}
                onInput={(e) => setInviteCode((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
            </div>
          )}

          {errorMsg && (
            <div className="FdbAuth__error" role="alert">
              {errorMsg}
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

        <div className="FdbAuth__serverBox">
          <div className="FdbAuth__serverHeader">
            <span>私有服务器节点</span>
            {health && (
              <span
                className={`FdbAuth__statusBadge ${
                  health.ok ? 'FdbAuth__statusBadge--ok' : 'FdbAuth__statusBadge--fail'
                }`}
              >
                {health.ok ? `● 在线 ${health.latencyMs}ms` : `● ${health.error || '离线'}`}
              </span>
            )}
          </div>
          <div className="FdbAuth__serverRow">
            <input
              type="url"
              aria-label="服务器地址"
              className="FdbAuth__serverInput"
              value={serverUrl}
              placeholder="https://your-server.example.com"
              onInput={(e) => setServerUrl((e.target as HTMLInputElement).value)}
            />
            <button
              type="button"
              className="FdbAuth__smallBtn"
              onClick={handleSaveServer}
              disabled={isChecking}
            >
              {isChecking ? '检测中' : '测速'}
            </button>
            <button
              type="button"
              className="FdbAuth__smallBtn"
              onClick={handleAutoDiscover}
              disabled={isChecking}
              title="抗攻击多线路自动优选"
            >
              优选
            </button>
          </div>
        </div>

        <div className="FdbAuth__quickTest">
          <span>双号联调快捷填充：</span>
          <div className="FdbAuth__quickBtns">
            <button
              type="button"
              className="FdbAuth__smallBtn"
              onClick={() => handleFillTestAccount('test01')}
            >
              填入 test01
            </button>
            <button
              type="button"
              className="FdbAuth__smallBtn"
              onClick={() => handleFillTestAccount('test02')}
            >
              填入 test02
            </button>
          </div>
        </div>

        <div className="FdbAuth__footer">
          <span style="color: var(--color-text-secondary, #707579);">v3.0.0 官方高保真内核</span>
          <button type="button" className="FdbAuth__link" onClick={handleOpenAdmin}>
            打开独立管理后台 →
          </button>
        </div>
      </div>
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
