import '../../global/actions/initial';

import type { FormEvent } from 'react';
import { memo, useEffect, useRef, useState } from '../../lib/teact/teact';
import { withGlobal } from '../../global';

import type { GlobalState } from '../../global/types';

import { FDB_CLIENT_VERSION } from '../../api/fadianbao/appUpdater';
import { FdbApiError, fdbClient } from '../../api/fadianbao/client';
import {
  discoverHealthyEndpoint,
  getServerBaseUrl,
  probeServerHealth,
  resolveMediaUrl,
  type RouteHealthResult,
  setServerBaseUrl,
} from '../../api/fadianbao/endpointRouter';
import { fdbFeatureFlags, useFdbFeatureFlags } from '../../api/fadianbao/featureFlags';
import { IS_TAURI } from '../../util/browser/globalEnvironment';
import { IS_MAC_OS } from '../../util/browser/windowEnvironment';
import { createStyledQrCode } from '../../util/qrCode/buildStyledQrCode';

import AnimatedIcon from '../common/AnimatedIcon';

import './Auth.scss';
import './FdbAuth.scss';

type StateProps = {
  authState: GlobalState['auth']['state'];
  authHint?: string;
};

function isLikelyNetworkError(err: any): boolean {
  const raw = String(err?.message || '').trim();
  return !raw || /failed to fetch|networkerror|load failed|fetch|abort|timeout|direct\/proxy/i.test(raw);
}

function formatFriendlyError(err: any): string {
  if (err?.code === 'ACCOUNT_FROZEN') {
    return '账号已冻结，请联系客服解冻';
  }
  if (err?.code === 'PASSWORD_HASH_INVALID') {
    return '二步验证密码错误，请重新输入';
  }
  if (err?.code === 'AUTH_TOKEN_EXPIRED') {
    return '二步验证已超时，请重新登录';
  }
  const raw = String(err?.message || '').trim();
  if (raw.includes('ACCOUNT_FROZEN')) {
    return '账号已冻结，请联系客服解冻';
  }
  if (raw.includes('PASSWORD_HASH_INVALID')) {
    return '二步验证密码错误，请重新输入';
  }
  if (raw.includes('AUTH_TOKEN_EXPIRED')) {
    return '二步验证已超时，请重新登录';
  }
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
  return stripped.replace(/\D/g, '').slice(0, 11);
}

function maskCnPhone(cleanPhone: string): string {
  if (cleanPhone.length === 11) {
    return `${cleanPhone.slice(0, 3)}****${cleanPhone.slice(-4)}`;
  }
  return cleanPhone;
}

const DEFAULT_LOGIN_LOGO_TGS_PATH = './fdb-logo.tgs';

const Auth = ({ authState, authHint }: StateProps) => {
  const {
    isAllowed,
    registrationMode,
    smsRegisterRequired,
    loginLogoTgsUrl,
  } = useFdbFeatureFlags();
  const canPasswordRegister = isAllowed('allow_user_register')
    && registrationMode !== 'admin_only'
    && !smsRegisterRequired;
  const allowQrLogin = isAllowed('allow_qr_login');
  const needsInvite = registrationMode === 'invite_only' || registrationMode === 'sms_and_invite';

  // Animated Lottie login logo (Style 3 default + cloud hot-swap via public config)
  const [isLogoLottieLoaded, setIsLogoLottieLoaded] = useState(false);
  const [remoteLogoFailed, setRemoteLogoFailed] = useState(false);

  const defaultLogoTgsUrl = typeof window !== 'undefined'
    ? new URL(DEFAULT_LOGIN_LOGO_TGS_PATH, window.location.href).href
    : DEFAULT_LOGIN_LOGO_TGS_PATH;
  const remoteLogoTgsUrl = loginLogoTgsUrl ? resolveMediaUrl(loginLogoTgsUrl) : '';
  const isUsingCustomLogo = Boolean(remoteLogoTgsUrl && !remoteLogoFailed);
  const activeLogoTgsUrl = isUsingCustomLogo ? remoteLogoTgsUrl : defaultLogoTgsUrl;

  useEffect(() => {
    setRemoteLogoFailed(false);
  }, [loginLogoTgsUrl]);

  useEffect(() => {
    setIsLogoLottieLoaded(false);
  }, [activeLogoTgsUrl]);

  useEffect(() => {
    if (!isUsingCustomLogo || isLogoLottieLoaded) return undefined;
    const timer = window.setTimeout(() => {
      setRemoteLogoFailed(true);
    }, 4500);
    return () => window.clearTimeout(timer);
  }, [isUsingCustomLogo, isLogoLottieLoaded]);

  // Default consumer flow: minimalist +86 SMS login-or-auto-register
  const [authMode, setAuthMode] = useState<'sms' | 'password' | 'qr'>('sms');
  const [smsStep, setSmsStep] = useState<'phone' | 'code'>('phone');
  const [passwordSubMode, setPasswordSubMode] = useState<'login' | 'register'>('login');

  // 2FA cloud password step (triggered by 401 SESSION_PASSWORD_NEEDED)
  const [twoFaRequired, setTwoFaRequired] = useState(false);
  const [twoFaHint, setTwoFaHint] = useState('');
  const [twoFaPassword, setTwoFaPassword] = useState('');

  // QR code login flow state
  const [qrToken, setQrToken] = useState('');
  const [qrUrl, setQrUrl] = useState('');
  const [qrStatus, setQrStatus] = useState<'idle' | 'loading' | 'ready' | 'expired' | 'unavailable' | 'error'>('idle');
  const [qrError, setQrError] = useState('');
  const qrCanvasRef = useRef<HTMLDivElement>();

  // SMS / In-App 777000 OTP flow state
  const [phone, setPhone] = useState('');
  const [lastSentPhone, setLastSentPhone] = useState('');
  const [smsCode, setSmsCode] = useState('');
  const [smsCooldown, setSmsCooldown] = useState(0);
  const [isSendingSms, setIsSendingSms] = useState(false);
  const [smsNotice, setSmsNotice] = useState('');
  const [deliveryChannel, setDeliveryChannel] = useState<'app' | 'sms'>('sms');
  const [canFallbackSms, setCanFallbackSms] = useState(false);
  const [inviteCode, setInviteCode] = useState('');

  // Password flow state (admins / legacy accounts)
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [nickname, setNickname] = useState('');

  const [isSubmitting, setIsSubmitting] = useState(false);
  const [errorMsg, setErrorMsg] = useState('');
  const [isNetError, setIsNetError] = useState(false);

  // Hidden 5-tap version route modal
  const [showRouteModal, setShowRouteModal] = useState(false);
  const [serverUrl, setServerUrl] = useState(() => getServerBaseUrl());
  const [health, setHealth] = useState<RouteHealthResult | undefined>();
  const [isChecking, setIsChecking] = useState(false);

  const tapCountRef = useRef(0);
  const tapTimerRef = useRef<number | undefined>(undefined);
  const lastSubmittedCodeRef = useRef('');
  const otpInputRef = useRef<HTMLInputElement>();

  useEffect(() => {
    const initial = getServerBaseUrl();
    setServerUrl(initial);
    void fdbFeatureFlags.fetchPublicConfig(initial);
    try {
      const notice = sessionStorage.getItem('fdb_auth_notice');
      if (notice) {
        sessionStorage.removeItem('fdb_auth_notice');
        setErrorMsg(notice);
      }
    } catch {
      // ignore storage errors
    }
  }, []);

  useEffect(() => {
    if (!canPasswordRegister && passwordSubMode === 'register') {
      setPasswordSubMode('login');
    }
  }, [canPasswordRegister, passwordSubMode]);

  useEffect(() => {
    if (smsCooldown <= 0) return undefined;
    const timer = window.setTimeout(() => {
      setSmsCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearTimeout(timer);
  }, [smsCooldown]);

  useEffect(() => {
    if (authMode === 'sms' && smsStep === 'code') {
      window.setTimeout(() => {
        otpInputRef.current?.focus();
      }, 60);
    }
  }, [authMode, smsStep]);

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

  const requestSmsCode = async (advanceStep = true, forceSms = false) => {
    if (isSendingSms || isSubmitting) return;
    setErrorMsg('');
    setIsNetError(false);

    const cleanPhone = normalizeCnPhone(phone);
    if (!/^1[3-9]\d{9}$/.test(cleanPhone)) {
      setErrorMsg('请输入正确的 11 位中国大陆手机号');
      return;
    }

    // If a valid code was already just sent to this exact phone (and user is not requesting SMS fallback), advance straight to code entry
    if (!forceSms && advanceStep && smsCooldown > 0 && lastSentPhone === cleanPhone) {
      setPhone(cleanPhone);
      setSmsStep('code');
      return;
    }
    if (!forceSms && smsCooldown > 0) return;

    const activeServer = getServerBaseUrl();
    setIsSendingSms(true);
    try {
      const res = await fdbClient.sendRegisterSmsCode(cleanPhone, activeServer, 'login_or_register', forceSms);
      const channel: 'app' | 'sms' = res?.delivery_channel === 'app' && !forceSms ? 'app' : 'sms';
      const allowFallback = channel === 'app' && (res?.can_fallback_sms !== false);
      const cooldown = res?.cooldown_sec && res.cooldown_sec > 0 ? res.cooldown_sec : 60;
      const expireMins = Math.max(1, Math.round((res?.expires_in_sec || 300) / 60));
      setPhone(cleanPhone);
      setLastSentPhone(cleanPhone);
      setDeliveryChannel(channel);
      setCanFallbackSms(allowFallback);
      setSmsCooldown(cooldown);
      setSmsCode('');
      lastSubmittedCodeRef.current = '';
      setSmsNotice(
        channel === 'app'
          ? `验证码已发送至您已登录设备的「发电报」服务通知，请打开原设备查看（${expireMins} 分钟内有效）`
          : `验证码已发送至 +86 ${maskCnPhone(cleanPhone)}，${expireMins} 分钟内有效`,
      );
      if (advanceStep) {
        setSmsStep('code');
      }
    } catch (err: any) {
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSendingSms(false);
    }
  };

  const submitSmsVerification = async (codeOverride?: string) => {
    if (isSubmitting) return;
    const cleanPhone = normalizeCnPhone(phone);
    const cleanCode = (codeOverride ?? smsCode).replace(/\D/g, '').slice(0, 6);

    if (!/^1[3-9]\d{9}$/.test(cleanPhone)) {
      setErrorMsg('请输入正确的 11 位中国大陆手机号');
      setSmsStep('phone');
      return;
    }
    if (!/^\d{6}$/.test(cleanCode)) {
      setErrorMsg('请输入完整的 6 位验证码');
      return;
    }

    lastSubmittedCodeRef.current = cleanCode;
    setErrorMsg('');
    setIsNetError(false);
    setIsSubmitting(true);
    try {
      await fdbClient.smsLoginOrRegister({
        phone: cleanPhone,
        code: cleanCode,
        inviteCode: inviteCode.trim() || undefined,
        serverUrl: getServerBaseUrl(),
      });
    } catch (err: any) {
      lastSubmittedCodeRef.current = '';
      if (err?.code === 'SESSION_PASSWORD_NEEDED' || err?.data?.two_fa_required) {
        setTwoFaRequired(true);
        setTwoFaHint(String(err?.data?.hint || fdbClient.pending2FAHint || ''));
        setTwoFaPassword('');
        setErrorMsg('');
        setIsNetError(false);
        return;
      }
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleSmsPhoneSubmit = (e: FormEvent) => {
    e.preventDefault();
    void requestSmsCode(true);
  };

  const handleSmsCodeSubmit = (e: FormEvent) => {
    e.preventDefault();
    void submitSmsVerification();
  };

  const handleOtpInput = (raw: string) => {
    const digits = raw.replace(/\D/g, '').slice(0, 6);
    setSmsCode(digits);
    if (errorMsg) {
      setErrorMsg('');
      setIsNetError(false);
    }
    if (digits.length < 6) {
      lastSubmittedCodeRef.current = '';
      return;
    }
    if (digits.length === 6 && !isSubmitting && lastSubmittedCodeRef.current !== digits) {
      void submitSmsVerification(digits);
    }
  };

  const handlePasswordSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    setIsNetError(false);

    const activeServer = getServerBaseUrl();
    const isRegister = canPasswordRegister && passwordSubMode === 'register';

    if (!isRegister) {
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
        if (err?.code === 'SESSION_PASSWORD_NEEDED' || err?.data?.two_fa_required) {
          setTwoFaRequired(true);
          setTwoFaHint(String(err?.data?.hint || fdbClient.pending2FAHint || ''));
          setTwoFaPassword('');
          setErrorMsg('');
          setIsNetError(false);
          return;
        }
        setIsNetError(isLikelyNetworkError(err));
        setErrorMsg(formatFriendlyError(err));
      } finally {
        setIsSubmitting(false);
      }
      return;
    }

    const cleanUsername = username.trim().replace(/^@/, '');
    if (!cleanUsername) {
      setErrorMsg('请输入账号或用户名');
      return;
    }
    if (!/^[A-Za-z][A-Za-z0-9_]{4,31}$/.test(cleanUsername)) {
      setErrorMsg('用户名需为 5~32 位，以字母开头，仅含字母、数字或下划线');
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
        password,
        nickname: nickname.trim() || cleanUsername,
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

  const loadQrLoginToken = async () => {
    setQrStatus('loading');
    setQrError('');
    setQrToken('');
    setQrUrl('');
    try {
      const res = await fdbClient.createQrLoginToken(getServerBaseUrl());
      const tok = String(res?.token || '').trim();
      if (!tok) {
        setQrStatus('error');
        setQrError('二维码生成失败，请稍后重试');
        return;
      }
      setQrToken(tok);
      setQrUrl(String(res?.qr_url || '').trim() || `fdb://login?token=${encodeURIComponent(tok)}`);
      setQrStatus('ready');
    } catch (err: any) {
      if (err instanceof FdbApiError && err.status === 404) {
        setQrStatus('unavailable');
        setQrError('当前服务器暂未开启网页扫码登录，请改用手机号或账号密码登录');
        return;
      }
      setQrStatus('error');
      setQrError(formatFriendlyError(err) || '获取登录二维码失败，请重试');
    }
  };

  const handleTwoFaSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (isSubmitting) return;
    if (!twoFaPassword) {
      setErrorMsg('请输入二步验证密码');
      return;
    }
    setErrorMsg('');
    setIsNetError(false);
    setIsSubmitting(true);
    try {
      await fdbClient.verifyTwoFactorLogin(twoFaPassword, undefined, getServerBaseUrl());
      setTwoFaRequired(false);
      setTwoFaPassword('');
    } catch (err: any) {
      const errCode = String(err?.code || '').toUpperCase();
      const rawMsg = String(err?.message || '');
      if (errCode === 'AUTH_TOKEN_EXPIRED' || rawMsg.includes('AUTH_TOKEN_EXPIRED')) {
        fdbClient.clearPending2FA();
        setTwoFaRequired(false);
        setTwoFaHint('');
        setTwoFaPassword('');
        fdbClient.emit({
          '@type': 'updateAuthorizationState',
          authorizationState: 'authorizationStateWaitPhoneNumber',
        });
        if (authMode === 'qr') {
          void loadQrLoginToken();
        }
      }
      setIsNetError(isLikelyNetworkError(err));
      setErrorMsg(formatFriendlyError(err));
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleCancelTwoFa = () => {
    fdbClient.clearPending2FA();
    setTwoFaRequired(false);
    setTwoFaHint('');
    setTwoFaPassword('');
    setErrorMsg('');
    setIsNetError(false);
    fdbClient.emit({
      '@type': 'updateAuthorizationState',
      authorizationState: 'authorizationStateWaitPhoneNumber',
    });
    if (authMode === 'qr') {
      void loadQrLoginToken();
    }
  };

  useEffect(() => {
    if (authMode !== 'qr') return undefined;
    void loadQrLoginToken();
    return undefined;
  }, [authMode]);

  useEffect(() => {
    if (authMode !== 'qr' || qrStatus !== 'ready' || !qrUrl) return undefined;
    let cancelled = false;
    void createStyledQrCode({ size: 208, margin: 0, color: '#111827' })
      .then((qr) => {
        if (cancelled || !qrCanvasRef.current) return;
        qr.update({ data: qrUrl });
        qrCanvasRef.current.innerHTML = '';
        qr.append(qrCanvasRef.current);
      })
      .catch(() => {
        if (!cancelled) {
          setQrStatus('error');
          setQrError('二维码渲染失败，请点击刷新重试');
        }
      });
    return () => {
      cancelled = true;
    };
  }, [authMode, qrStatus, qrUrl]);

  useEffect(() => {
    if (authMode !== 'qr' || qrStatus !== 'ready' || !qrToken || twoFaRequired) return undefined;
    let stopped = false;
    let pollingInFlight = false;
    const timer = window.setInterval(() => {
      if (stopped || pollingInFlight) return;
      pollingInFlight = true;
      void fdbClient.pollQrLoginStatus(qrToken, getServerBaseUrl())
        .then((res) => {
          if (stopped) return;
          if (res.status === 'two_fa_required') {
            setTwoFaRequired(true);
            setTwoFaHint(String(res.hint || fdbClient.pending2FAHint || ''));
            setTwoFaPassword('');
            setErrorMsg('');
            setIsNetError(false);
            return;
          }
          if (res.status === 'expired' || res.status === 'invalid' || res.status === 'consumed') {
            setQrStatus('expired');
          }
        })
        .catch((err: any) => {
          if (stopped) return;
          if (err instanceof FdbApiError && (err.status === 404 || err.status === 410)) {
            setQrStatus('expired');
          }
        })
        .finally(() => {
          pollingInFlight = false;
        });
    }, 2000);
    return () => {
      stopped = true;
      pollingInFlight = false;
      window.clearInterval(timer);
    };
  }, [authMode, qrStatus, qrToken, twoFaRequired]);

  const switchToPasswordMode = () => {
    setAuthMode('password');
    setPasswordSubMode('login');
    setErrorMsg('');
    setIsNetError(false);
  };

  const switchToSmsMode = () => {
    setAuthMode('sms');
    setSmsStep('phone');
    setErrorMsg('');
    setIsNetError(false);
  };

  const switchToQrMode = () => {
    if (!allowQrLogin) return;
    setAuthMode('qr');
    setErrorMsg('');
    setIsNetError(false);
  };

  useEffect(() => {
    if (!allowQrLogin && authMode === 'qr') {
      setAuthMode('sms');
    }
  }, [allowQrLogin, authMode]);

  const isTwoFaStep = twoFaRequired || authState === 'authorizationStateWaitPassword';
  const effectiveTwoFaHint = twoFaHint || authHint || fdbClient.pending2FAHint || '';
  const cleanPhonePreview = normalizeCnPhone(phone);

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
            className={`FdbAuth__logoImg ${isLogoLottieLoaded ? 'FdbAuth__logoImg--hidden' : ''}`}
          />
          <div className={`FdbAuth__logoLottie ${isLogoLottieLoaded ? 'FdbAuth__logoLottie--loaded' : ''}`}>
            <AnimatedIcon
              key={activeLogoTgsUrl}
              tgsUrl={activeLogoTgsUrl}
              size={isUsingCustomLogo ? 88 : 118}
              noLoop={false}
              play
              forceAlways
              nonInteractive
              noTransition
              onLoad={() => setIsLogoLottieLoaded(true)}
            />
          </div>
        </div>

        <h1 className="FdbAuth__title">
          {isTwoFaStep
            ? '两步验证'
            : (authMode === 'sms' && smsStep === 'code'
              ? '输入验证码'
              : (authMode === 'qr' ? '扫码登录发电报' : '发电报'))}
        </h1>
        <p className="FdbAuth__subtitle">
          {isTwoFaStep
            ? '您的账号已开启两步验证，请输入云端二步验证密码完成登录'
            : (authMode === 'qr'
              ? '使用手机端「发电报」扫描下方二维码快捷安全登录'
              : (authMode === 'sms'
                ? (smsStep === 'phone'
                  ? '输入手机号快捷登录，未注册将自动创建账号'
                  : (deliveryChannel === 'app'
                    ? '验证码已发送至您已登录设备的「发电报」服务通知，请打开原设备查看'
                    : `已发送 6 位短信验证码至 +86 ${maskCnPhone(cleanPhonePreview)}`))
                : (passwordSubMode === 'register' && canPasswordRegister
                  ? '创建您的发电报专属账号'
                  : '管理员与老用户账号密码登录')))}
        </p>

        {isTwoFaStep && (
          <form className="FdbAuth__form" onSubmit={handleTwoFaSubmit} data-testid="auth-2fa-form">
            {effectiveTwoFaHint && (
              <div className="FdbAuth__appOtpBanner">
                <div className="FdbAuth__appOtpTitle">密码提示</div>
                <div className="FdbAuth__appOtpDesc">{effectiveTwoFaHint}</div>
              </div>
            )}
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-2fa-password">
                二步验证密码
              </label>
              <input
                id="fdb-2fa-password"
                name="twoFaPassword"
                type="password"
                autoComplete="current-password"
                className="FdbAuth__input"
                placeholder={effectiveTwoFaHint ? `提示：${effectiveTwoFaHint}` : '请输入二步验证密码'}
                value={twoFaPassword}
                data-testid="auth-2fa-password"
                onInput={(e) => {
                  setTwoFaPassword((e.target as HTMLInputElement).value);
                  if (errorMsg) {
                    setErrorMsg('');
                    setIsNetError(false);
                  }
                }}
                disabled={isSubmitting}
              />
            </div>

            {errorMsg && (
              <div className="FdbAuth__error" role="alert">
                <div>{errorMsg}</div>
              </div>
            )}

            <button
              type="submit"
              className="FdbAuth__submit"
              disabled={isSubmitting || !twoFaPassword}
              data-testid="auth-2fa-submit"
            >
              {isSubmitting ? '正在验证二步密码…' : '验证并登录'}
            </button>

            <div className="FdbAuth__switchRow">
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={handleCancelTwoFa}
                disabled={isSubmitting}
              >
                返回重新登录
              </button>
            </div>
          </form>
        )}

        {!isTwoFaStep && authMode === 'sms' && smsStep === 'phone' && (
          <form className="FdbAuth__form" onSubmit={handleSmsPhoneSubmit}>
            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-phone">
                手机号码
              </label>
              <div className="FdbAuth__phoneGroup">
                <span className="FdbAuth__phonePrefix" aria-hidden="true">+86</span>
                <input
                  id="fdb-phone"
                  name="phone"
                  type="tel"
                  inputMode="numeric"
                  autoComplete="tel"
                  maxLength={20}
                  className="FdbAuth__phoneInput"
                  placeholder="请输入 11 位手机号"
                  value={phone}
                  onInput={(e) => {
                    setPhone((e.target as HTMLInputElement).value);
                    if (errorMsg) {
                      setErrorMsg('');
                      setIsNetError(false);
                    }
                  }}
                  disabled={isSendingSms || isSubmitting}
                />
              </div>
            </div>

            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-invite">
                {needsInvite ? '邀请码（必填）' : '邀请码（选填）'}
              </label>
              <input
                id="fdb-invite"
                name="inviteCode"
                type="text"
                maxLength={16}
                className="FdbAuth__input"
                placeholder={needsInvite ? '请输入 6 位邀请码' : '选填，填写后自动关联专属联系人'}
                value={inviteCode}
                onInput={(e) => setInviteCode((e.target as HTMLInputElement).value)}
                disabled={isSendingSms || isSubmitting}
              />
            </div>

            {errorMsg && (
              <div className="FdbAuth__error" role="alert">
                <div>{errorMsg}</div>
                {isNetError && (
                  <button
                    type="button"
                    className="FdbAuth__smallBtn FdbAuth__diagBtn"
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
              disabled={isSendingSms || isSubmitting}
            >
              {isSendingSms ? '正在发送验证码…' : '下一步 / 获取验证码'}
            </button>

            <div className="FdbAuth__switchRow">
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={switchToPasswordMode}
                disabled={isSendingSms || isSubmitting}
              >
                使用账号密码登录
              </button>
              {allowQrLogin && (
                <button
                  type="button"
                  className="FdbAuth__linkBtn"
                  onClick={switchToQrMode}
                  disabled={isSendingSms || isSubmitting}
                  data-testid="auth-switch-qr"
                >
                  扫码登录
                </button>
              )}
            </div>
          </form>
        )}

        {!isTwoFaStep && authMode === 'sms' && smsStep === 'code' && (
          <form className="FdbAuth__form" onSubmit={handleSmsCodeSubmit}>
            <div className="FdbAuth__phonePill">
              <span className="FdbAuth__phonePillNum">+86 {maskCnPhone(cleanPhonePreview)}</span>
              <button
                type="button"
                className="FdbAuth__inlineLink"
                onClick={() => {
                  setSmsStep('phone');
                  setSmsCode('');
                  lastSubmittedCodeRef.current = '';
                  setErrorMsg('');
                  setIsNetError(false);
                }}
                disabled={isSubmitting}
              >
                修改手机号
              </button>
            </div>

            {deliveryChannel === 'app' && (
              <div className="FdbAuth__appOtpBanner">
                <div className="FdbAuth__appOtpTitle">原设备免短信安全验证</div>
                <div className="FdbAuth__appOtpDesc">
                  验证码已发送至您已登录设备的「发电报」服务通知，请打开原设备查看
                </div>
              </div>
            )}

            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-sms-otp">
                {deliveryChannel === 'app' ? '6 位原设备验证码' : '6 位短信验证码'}
              </label>
              <input
                ref={otpInputRef}
                id="fdb-sms-otp"
                name="smsCode"
                type="text"
                inputMode="numeric"
                autoComplete="one-time-code"
                maxLength={6}
                className="FdbAuth__input FdbAuth__otpInput"
                placeholder="• • • • • •"
                value={smsCode}
                onInput={(e) => handleOtpInput((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
              <div className="FdbAuth__otpMeta">
                <span className="FdbAuth__otpHint">
                  {smsNotice || '输入第 6 位验证码后自动登录'}
                </span>
                <button
                  type="button"
                  className="FdbAuth__inlineLink"
                  onClick={() => void requestSmsCode(false, deliveryChannel === 'sms')}
                  disabled={isSendingSms || isSubmitting || smsCooldown > 0}
                >
                  {isSendingSms
                    ? '发送中…'
                    : (smsCooldown > 0 ? `${smsCooldown}s 后重发` : '重新获取')}
                </button>
              </div>
            </div>

            {deliveryChannel === 'app' && canFallbackSms && (
              <button
                type="button"
                className="FdbAuth__fallbackSmsBtn"
                onClick={() => void requestSmsCode(false, true)}
                disabled={isSendingSms || isSubmitting}
              >
                {isSendingSms ? '正在切换至手机短信发送…' : '未收到？改用手机短信接收验证码'}
              </button>
            )}

            {errorMsg && (
              <div className="FdbAuth__error" role="alert">
                <div>{errorMsg}</div>
                {isNetError && (
                  <button
                    type="button"
                    className="FdbAuth__smallBtn FdbAuth__diagBtn"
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
              disabled={isSubmitting || smsCode.length < 6}
            >
              {isSubmitting ? '正在验证并进入…' : '确认登录'}
            </button>

            <div className="FdbAuth__switchRow">
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={switchToPasswordMode}
                disabled={isSubmitting}
              >
                使用账号密码登录
              </button>
            </div>
          </form>
        )}

        {!isTwoFaStep && authMode === 'password' && (
          <form className="FdbAuth__form" onSubmit={handlePasswordSubmit}>
            {canPasswordRegister && (
              <div className="FdbAuth__tabs" role="tablist">
                <button
                  type="button"
                  role="tab"
                  aria-selected={passwordSubMode === 'login'}
                  className={`FdbAuth__tab ${passwordSubMode === 'login' ? 'FdbAuth__tab--active' : ''}`}
                  onClick={() => {
                    setPasswordSubMode('login');
                    setErrorMsg('');
                    setIsNetError(false);
                  }}
                >
                  账号登录
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={passwordSubMode === 'register'}
                  className={`FdbAuth__tab ${passwordSubMode === 'register' ? 'FdbAuth__tab--active' : ''}`}
                  onClick={() => {
                    setPasswordSubMode('register');
                    setErrorMsg('');
                    setIsNetError(false);
                  }}
                >
                  密码注册
                </button>
              </div>
            )}

            <div className="FdbAuth__field">
              <label className="FdbAuth__label" htmlFor="fdb-username">
                账号 / 用户名 / 手机号
              </label>
              <input
                id="fdb-username"
                name="username"
                type="text"
                autoComplete="username"
                className="FdbAuth__input"
                placeholder="请输入账号、用户名或手机号"
                value={username}
                onInput={(e) => setUsername((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
            </div>

            {canPasswordRegister && passwordSubMode === 'register' && (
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
                autoComplete={passwordSubMode === 'login' ? 'current-password' : 'new-password'}
                className="FdbAuth__input"
                placeholder="请输入登录密码"
                value={password}
                onInput={(e) => setPassword((e.target as HTMLInputElement).value)}
                disabled={isSubmitting}
              />
            </div>

            {canPasswordRegister && passwordSubMode === 'register' && (
              <div className="FdbAuth__field">
                <label className="FdbAuth__label" htmlFor="fdb-pwd-invite">
                  {needsInvite ? '邀请码（必填）' : '邀请码（选填）'}
                </label>
                <input
                  id="fdb-pwd-invite"
                  name="inviteCode"
                  type="text"
                  className="FdbAuth__input"
                  placeholder={needsInvite ? '请输入管理员 6 位邀请码' : '选填，填写后自动关联专属联系人'}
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
                    className="FdbAuth__smallBtn FdbAuth__diagBtn"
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
                ? (passwordSubMode === 'register' && canPasswordRegister ? '正在创建账号…' : '正在安全登录…')
                : (passwordSubMode === 'register' && canPasswordRegister ? '注册并进入聊天' : '登录发电报')}
            </button>

            <div className="FdbAuth__switchRow">
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={switchToSmsMode}
                disabled={isSubmitting}
              >
                使用手机号验证码登录
              </button>
              {allowQrLogin && (
                <button
                  type="button"
                  className="FdbAuth__linkBtn"
                  onClick={switchToQrMode}
                  disabled={isSubmitting}
                  data-testid="auth-switch-qr"
                >
                  扫码登录
                </button>
              )}
            </div>
          </form>
        )}

        {!isTwoFaStep && allowQrLogin && authMode === 'qr' && (
          <div className="FdbAuth__qrPanel" data-testid="auth-qr-panel">
            <div className="FdbAuth__qrBox">
              <div ref={qrCanvasRef} className="FdbAuth__qrCanvas" />
              {qrStatus === 'loading' && (
                <div className="FdbAuth__qrOverlay">
                  <span>正在生成安全二维码…</span>
                </div>
              )}
              {(qrStatus === 'expired' || qrStatus === 'error') && (
                <div className="FdbAuth__qrOverlay">
                  <span>{qrStatus === 'expired' ? '二维码已过期' : (qrError || '二维码加载失败')}</span>
                  <button
                    type="button"
                    className="FdbAuth__smallBtn FdbAuth__smallBtn--primary"
                    onClick={() => void loadQrLoginToken()}
                  >
                    刷新二维码
                  </button>
                </div>
              )}
              {qrStatus === 'unavailable' && (
                <div className="FdbAuth__qrOverlay">
                  <span>{qrError || '当前服务器暂未开启网页扫码登录'}</span>
                </div>
              )}
            </div>

            <ol className="FdbAuth__qrSteps">
              <li>打开手机端「发电报」客户端</li>
              <li>进入「设置 → 设备 → 关联桌面设备」</li>
              <li>扫描上方二维码并点击确认即可登录</li>
            </ol>

            {qrStatus === 'ready' && (
              <button
                type="button"
                className="FdbAuth__smallBtn"
                onClick={() => void loadQrLoginToken()}
              >
                刷新二维码
              </button>
            )}

            <div className="FdbAuth__switchRow">
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={switchToSmsMode}
              >
                使用手机号验证码登录
              </button>
              <button
                type="button"
                className="FdbAuth__linkBtn"
                onClick={switchToPasswordMode}
              >
                使用账号密码登录
              </button>
            </div>
          </div>
        )}

        <div className="FdbAuth__footer">
          <button
            type="button"
            className="FdbAuth__versionBtn"
            onClick={handleVersionTap}
          >
            发电报 v{FDB_CLIENT_VERSION}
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
      authHint: global.auth.hint,
    };
  },
)(Auth));
