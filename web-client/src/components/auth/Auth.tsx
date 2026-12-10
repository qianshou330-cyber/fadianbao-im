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

function normalizeCnPhone(raw: string): string {
  const stripped = raw.replace(/[\s-]/g, '').replace(/^\+/, '');
  if (stripped.startsWith('0086') && stripped.length === 15) {
    return stripped.slice(4);
  }
  if (stripped.startsWith('86') && stripped.length === 13) {
    return stripped.slice(2);
  }
  return stripped;
}

const Auth = (_props: StateProps) => {
  const {
    isAllowed,
    registrationMode,
    smsEnabled,
    smsRegisterRequired,
  } = useFdbFeatureFlags();
  const canRegister = isAllowed('allow_user_register') && registrationMode !== 'admin_only';
  const isSmsRegistrationMode = registrationMode === 'sms_open' || registrationMode === 'sms_and_invite';
  const showSmsRegister = isSmsRegistrationMode && (smsRegisterRequired || smsEnabled);
  const needsInvite = registrationMode === 'invite_only' || registrationMode === 'sms_and_invite';

  const [mode, setMode] = useState<'login' | 'register'>('login');
  const [username, setUsername] = useState('');
  const [phone, setPhone] = useState('');
  const [smsCode, setSmsCode] = useState('');
  const [smsCooldown, setSmsCooldown] = useState(0);
  const [isSendingSms, setIsSendingSms] = useState(false);
  const [smsNotice, setSmsNotice] = useState('');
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

  useEffect(() => {
    if (smsCooldown <= 0) return undefined;
    const timer = window.setTimeout(() => {
      setSmsCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearTimeout(timer);
  }, [smsCooldown]);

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

  const handleSendSmsCode = async () => {
    if (isSendingSms || smsCooldown > 0 || isSubmitting) return;
    setErrorMsg('');
    setIsNetError(false);
    setSmsNotice('');

    const cleanPhone = normalizeCnPhone(phone);
    if (!/^1[3-9]\d{9}$/.test(cleanPhone)) {
      setErrorMsg('请输入正确的 11 位中国大陆手机号');
      return;
    }

    const activeServer = getServerBaseUrl();
    setIsSendingSms(true);
    try {
      const res = await fdbClient.sendRegisterSmsCode(cleanPhone, activeServer);
      const cooldown = res?.cooldown_sec && res.cooldown_sec > 0 ? res.cooldown_sec : 60;
      const expireMins = Math.max(1, Math.round((res?.expires_in_sec || 300) / 60));
      setPhone(cleanPhone);
      setSmsCooldown(cooldown);
      setSmsNotice(`验证码已发送至 ${cleanPhone.slice(0, 3)}****${cleanPhone.slice(-4)}，${expireMins} 分钟内有效`);
    } catch (err: any) {
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSendingSms(false);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    setIsNetError(false);

    const activeServer = getServerBaseUrl();
    const isRegisterMode = canRegister && mode === 'register';

    if (!isRegisterMode) {
      if (!username.trim() || !password) {
        setErrorMsg('请输入账号和密码');
        return;
      }
      setIsSubmitting(true);
      try {
        await fdbClient.login({
          username: username.trim(),
          password,
          serverUrl: activeServer,
        });
      } catch (err: any) {
        setIsNetError(isLikelyNetworkError(err));
        setErrorMsg(formatFriendlyError(err));
      } finally {
        setIsSubmitting(false);
      }
      return;
    }

    const cleanPhone = normalizeCnPhone(phone);
    const cleanCode = smsCode.trim();
    const cleanUsername = username.trim();

    if (showSmsRegister && smsRegisterRequired) {
      if (!/^1[3-9]\d{9}$/.test(cleanPhone)) {
        setErrorMsg('请输入正确的 11 位中国大陆手机号');
        return;
      }
      if (!/^\d{6}$/.test(cleanCode)) {
        setErrorMsg('请输入 6 位短信验证码');
        return;
      }
    } else if (!cleanUsername && (!showSmsRegister || !cleanPhone)) {
      setErrorMsg(showSmsRegister ? '请输入账号或手机号' : '请输入账号 / 用户名');
      return;
    }

    if (!password) {
      setErrorMsg('请输入登录密码');
      return;
    }

    if (needsInvite && !inviteCode.trim()) {
      setErrorMsg('请输入管理员 6 位邀请码');
      return;
    }

    setIsSubmitting(true);
    try {
      await fdbClient.register({
        username: cleanUsername,
        phone: showSmsRegister && cleanPhone ? cleanPhone : undefined,
        smsCode: showSmsRegister && cleanCode ? cleanCode : undefined,
        password,
        nickname: nickname.trim() || cleanUsername || cleanPhone,
        inviteCode: inviteCode.trim(),
        serverUrl: activeServer,
      });
    } catch (err: any) {
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSubmitting(false);
    }
  };

  const isRegisterMode = canRegister && mode === 'register';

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
              onClick={() => {
                setMode('login');
                setErrorMsg('');
                setSmsNotice('');
                setIsNetError(false);
              }}
            >
              账号登录
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'register'}
              className={`FdbAuth__tab ${mode === 'register' ? 'FdbAuth__tab--active' : ''}`}
              onClick={() => {
                setMode('register');
                setErrorMsg('');
                setIsNetError(false);
              }}
            >
              注册新号
            </button>
          </div>
        )}

        <form className="FdbAuth__form" onSubmit={handleSubmit}>
          {isRegisterMode && showSmsRegister && (
            <>
              <div className="FdbAuth__field">
                <label className="FdbAuth__label" htmlFor="fdb-phone">
                  {smsRegisterRequired ? '手机号（必填）' : '手机号（接收短信验证码）'}
                </label>
                <div className="FdbAuth__smsRow">
                  <input
                    id="fdb-phone"
                    name="phone"
                    type="tel"
                    inputMode="numeric"
                    autoComplete="tel"
                    maxLength={20}
                    className="FdbAuth__input"
                    placeholder="请输入 11 位手机号"
                    value={phone}
                    onInput={(e) => setPhone((e.target as HTMLInputElement).value)}
                    disabled={isSubmitting}
                  />
                  <button
                    type="button"
                    className="FdbAuth__smsBtn"
                    onClick={() => void handleSendSmsCode()}
                    disabled={isSubmitting || isSendingSms || smsCooldown > 0}
                  >
                    {isSendingSms
                      ? '发送中…'
                      : (smsCooldown > 0 ? `${smsCooldown}s 后重发` : '获取验证码')}
                  </button>
                </div>
              </div>

              <div className="FdbAuth__field">
                <label className="FdbAuth__label" htmlFor="fdb-sms-code">
                  {smsRegisterRequired ? '6 位短信验证码（必填）' : '6 位短信验证码'}
                </label>
                <input
                  id="fdb-sms-code"
                  name="smsCode"
                  type="text"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  maxLength={6}
                  className="FdbAuth__input"
                  placeholder="请输入 6 位短信验证码"
                  value={smsCode}
                  onInput={(e) => {
                    const digits = (e.target as HTMLInputElement).value.replace(/\D/g, '').slice(0, 6);
                    setSmsCode(digits);
                  }}
                  disabled={isSubmitting}
                />
                {smsNotice && (
                  <div className="FdbAuth__notice" role="status">
                    {smsNotice}
                  </div>
                )}
              </div>
            </>
          )}

          <div className="FdbAuth__field">
            <label className="FdbAuth__label" htmlFor="fdb-username">
              {isRegisterMode
                ? (showSmsRegister && smsRegisterRequired ? '账号 / 用户名（选填）' : '账号 / 用户名 / 手机号')
                : '账号 / 用户名 / 手机号'}
            </label>
            <input
              id="fdb-username"
              name="username"
              type="text"
              autoComplete="username"
              className="FdbAuth__input"
              placeholder={
                isRegisterMode && showSmsRegister && smsRegisterRequired
                  ? '账号/用户名（留空默认用手机号）'
                  : '账号 / 用户名 / 手机号'
              }
              value={username}
              onInput={(e) => setUsername((e.target as HTMLInputElement).value)}
              disabled={isSubmitting}
            />
          </div>

          {isRegisterMode && (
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

          {isRegisterMode && (
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-invite">
                {needsInvite
                  ? '管理员 6 位邀请码（必填）'
                  : '管理员 6 位邀请码（选填，填了自动加管理员）'}
              </label>
              <input
                id="fdb-invite"
                name="inviteCode"
                type="text"
                className="FdbAuth__input"
                placeholder={
                  needsInvite
                    ? '请输入管理员的 6 位专属邀请码'
                    : '填写后注册成功自动加该管理员为好友'
                }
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
            发电报 v4.0.5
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
