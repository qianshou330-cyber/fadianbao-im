import React, { useEffect, useRef, useState } from 'react';
import {
  Shield,
  Ticket,
  Smile,
  Rocket,
  Network,
  ScrollText,
  Plus,
  Trash2,
  Save,
  Copy,
  Check,
  Clock,
  Smartphone,
  Wallet,
  Send,
  RefreshCw,
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  Eye,
  EyeOff,
  Languages,
  Upload,
  Link2,
  Sparkles,
  Lock,
  Film,
  Image as ImageIcon,
  X,
  Search,
  Globe,
  HardDrive,
  Activity,
  ChevronLeft,
  ChevronRight,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminAuditLog,
  AdminUser,
  AITestResponse,
  AntiRecallMode,
  AppRelease,
  copyTextToClipboard,
  FeatureFlags,
  InviteCode,
  MediaOSSStatusResponse,
  SmsLogItem,
  SmsOverageResponse,
  SmsTestResponse,
  StickerItem,
  StickerPack,
  SystemSettings,
  TranslateTestResponse,
} from '../api';
import { isImeEvent } from '../ime';
import ConfirmActionModal from '../components/ConfirmActionModal';
import AuthorizedMedia, { AuthorizedDownloadButton } from '../components/AuthorizedMedia';

const ANTI_RECALL_MODE_OPTIONS: {
  value: AntiRecallMode;
  title: string;
  badge?: string;
  desc: string;
}[] = [
  {
    value: 'hide_member_revoke',
    title: '隐藏普通成员撤回按钮',
    badge: '默认推荐',
    desc: '私聊仅本地删（隐藏「同时为对方删除」），群聊隐藏普通成员撤回/删除按钮，管理员保留完整撤回权限。',
  },
  {
    value: 'keep_with_notice',
    title: '允许撤回但留痕防撤回',
    desc: '成员可点击撤回，服务端保留原文并在客户端展示防撤回提示，便于合规留痕审计。',
  },
  {
    value: 'allow_normal',
    title: '允许正常撤回',
    desc: '恢复标准双向删除与撤回体验，私聊与群聊成员均可正常撤回已发消息。',
  },
];

function resolveAntiRecallMode(raw?: SystemSettings | null): AntiRecallMode {
  const candidate = (raw?.anti_recall_mode || raw?.features?.anti_recall_mode || '').toLowerCase();
  if (candidate === 'hide_member_revoke' || candidate === 'keep_with_notice' || candidate === 'allow_normal') {
    return candidate;
  }
  if ((raw?.anti_recall_policy || '').toLowerCase() === 'disabled') {
    return 'allow_normal';
  }
  return 'hide_member_revoke';
}

const GROUP_RETENTION_PRESETS = [
  { label: '1天', days: 1 },
  { label: '3天（默认）', days: 3 },
  { label: '7天', days: 7 },
  { label: '30天', days: 30 },
  { label: '永久(0)', days: 0 },
];

const PRIVATE_RETENTION_PRESETS = [
  { label: '7天', days: 7 },
  { label: '15天', days: 15 },
  { label: '30天（默认）', days: 30 },
  { label: '90天', days: 90 },
  { label: '永久(0)', days: 0 },
];

const DEFAULT_INVITE_GREETING = '用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了';
const DEFAULT_SMS_TEMPLATE_EXAMPLE = '【发电报】您的验证码是%，5分钟内有效。请勿泄露给他人。';
const DEFAULT_GEMINI_API_URL = 'https://generativelanguage.googleapis.com';
const DEFAULT_TRANSLATE_MODEL = 'gemini-flash-lite-latest';
const DEFAULT_TRANSLATE_TEST_TEXT = "Hello! Welcome to FaDianBao, today's team meeting is confirmed.";

const TRANSLATE_MODEL_OPTIONS = [
  { value: 'gemini-flash-lite-latest', label: 'gemini-flash-lite-latest（Google Gemini 默认·极速低成本）' },
  { value: 'gemini-2.5-flash', label: 'gemini-2.5-flash（Google Gemini 2.5 均衡高精）' },
  { value: 'gemini-2.0-flash-lite', label: 'gemini-2.0-flash-lite（Google Gemini 2.0 轻量）' },
  { value: 'gemini-2.0-flash', label: 'gemini-2.0-flash（Google Gemini 2.0 标准）' },
  { value: 'deepseek-chat', label: 'deepseek-chat（DeepSeek 兼容接口）' },
  { value: 'gpt-4o-mini', label: 'gpt-4o-mini（OpenAI 兼容接口）' },
];

function isPresetTranslateModel(model: string): boolean {
  return TRANSLATE_MODEL_OPTIONS.some((opt) => opt.value === model);
}

const DEFAULT_AI_DAILY_LIMIT = 30;
const DEFAULT_AI_RPM_LIMIT = 5;

const AI_MODEL_OPTIONS = [
  { value: '', label: '留空（启用复用时自动继承翻译模型）' },
  { value: 'deepseek-chat', label: 'deepseek-chat（DeepSeek OpenAI 兼容默认）' },
  { value: 'qwen-plus', label: 'qwen-plus（通义千问均衡推荐）' },
  { value: 'gpt-4o-mini', label: 'gpt-4o-mini（OpenAI 兼容轻量）' },
  { value: 'gpt-4o', label: 'gpt-4o（OpenAI 兼容高精）' },
  { value: 'gemini-2.5-flash', label: 'gemini-2.5-flash（Gemini 兼容接口）' },
];

function isPresetAIModel(model: string): boolean {
  return AI_MODEL_OPTIONS.some((opt) => opt.value === model);
}

function isMaskedSecretInput(val: string): boolean {
  const trimmed = val.trim();
  return trimmed === '********' || trimmed.includes('***');
}

function scrubSecretText(text: string, secret: string): string {
  const s = secret.trim();
  if (!text || !s) return text;
  return text.split(s).join('[REDACTED]');
}

function normalizeRetentionDays(val: unknown, fallback: number): number {
  const num = Number(val);
  if (!Number.isFinite(num) || num < 0) return fallback;
  return Math.floor(num);
}

function clampPolicyInt(val: unknown, fallback: number, min: number, max: number): number {
  if (val === '' || val === null || val === undefined) return fallback;
  if (typeof val === 'string' && val.trim() === '') return fallback;
  const num = Number(val);
  if (!Number.isFinite(num)) return fallback;
  return Math.max(min, Math.min(max, Math.floor(num)));
}

function normalizeSettings(raw: SystemSettings): SystemSettings {
  const rawKey = (raw.translate_api_key || '').trim();
  const translateKeyConfigured = Boolean(raw.translate_api_key_configured || rawKey.length > 0);
  const rawAiKey = (raw.ai_api_key || '').trim();
  const aiKeyConfigured = Boolean(raw.ai_api_key_configured || rawAiKey.length > 0);
  const resolvedAntiRecallMode = resolveAntiRecallMode(raw);
  return {
    ...raw,
    anti_recall_mode: resolvedAntiRecallMode,
    features: raw.features
      ? {
          ...raw.features,
          anti_recall_mode: resolvedAntiRecallMode,
        }
      : raw.features,
    translate_api_url: raw.translate_api_url || '',
    translate_api_key: '',
    translate_api_key_configured: translateKeyConfigured,
    translate_model: (raw.translate_model || '').trim() || DEFAULT_TRANSLATE_MODEL,
    ai_api_url: (raw.ai_api_url || '').trim(),
    ai_api_key: '',
    ai_api_key_configured: aiKeyConfigured,
    ai_api_key_clear: false,
    ai_model: (raw.ai_model || '').trim(),
    ai_fallback_to_translate: raw.ai_fallback_to_translate !== false,
    ai_daily_limit: clampPolicyInt(raw.ai_daily_limit, DEFAULT_AI_DAILY_LIMIT, 1, 10000),
    ai_rpm_limit: clampPolicyInt(raw.ai_rpm_limit, DEFAULT_AI_RPM_LIMIT, 1, 120),
    group_message_retention_days:
      typeof raw.group_message_retention_days === 'number'
        ? normalizeRetentionDays(raw.group_message_retention_days, 3)
        : 3,
    private_message_retention_days:
      typeof raw.private_message_retention_days === 'number'
        ? normalizeRetentionDays(raw.private_message_retention_days, 30)
        : 30,
    story_daily_limit: clampPolicyInt(raw.story_daily_limit, 5, 1, 50),
    story_max_video_sec: clampPolicyInt(raw.story_max_video_sec, 30, 5, 120),
    story_archive_retention_days: clampPolicyInt(raw.story_archive_retention_days, 30, 1, 365),
    story_default_noforwards: raw.story_default_noforwards !== false,
    sms_enabled: Boolean(raw.sms_enabled),
    sms_gateway_url: raw.sms_gateway_url || '',
    sms_status_url: raw.sms_status_url || '',
    sms_call_url: raw.sms_call_url || '',
    sms_userid: raw.sms_userid || '',
    sms_account: raw.sms_account || '',
    sms_password: '',
    sms_password_configured: Boolean(raw.sms_password_configured),
    sms_template: raw.sms_template || '',
    sms_extno: raw.sms_extno || '',
    invite_greeting_template: raw.invite_greeting_template || DEFAULT_INVITE_GREETING,
    login_logo_tgs_url: raw.login_logo_tgs_url || '',
    media_cdn_urls: Array.isArray(raw.media_cdn_urls)
      ? raw.media_cdn_urls.map((u) => String(u || '').trim().replace(/\/+$/, '')).filter(Boolean)
      : [],
    media_cdn_direct_oss_enabled: Boolean(raw.media_cdn_direct_oss_enabled),
    direct_oss_upload_enabled: raw.direct_oss_upload_enabled !== false,
    oss_upload_endpoint: String(raw.oss_upload_endpoint || '').trim().replace(/\/+$/, ''),
  };
}

function parseCdnUrlsText(rawText: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const line of rawText.split(/[\n,]+/)) {
    const clean = line.trim().replace(/\/+$/, '');
    if (!clean) continue;
    if (!/^https?:\/\//i.test(clean)) continue;
    if (!seen.has(clean)) {
      seen.add(clean);
      out.push(clean);
    }
  }
  return out;
}

interface CdnDomainProbeResult {
  checking?: boolean;
  ok?: boolean;
  status?: number;
  latencyMs?: number;
  corsOk?: boolean;
  error?: string;
}

function formatSmsScene(scene: string): string {
  if (scene === 'register') return '用户注册';
  if (scene === 'login_or_register') return '快捷登录/注册';
  if (scene === 'admin_test' || scene === 'test') return '后台测试';
  if (scene === 'status_report') return '状态报告';
  if (scene === 'mo_reply') return '上行回复';
  return scene || '-';
}

export function PoliciesPage({ client }: { client: AdminApiClient }) {
  const [settings, setSettings] = useState<SystemSettings>({
    registration_mode: 'invite_only',
    anti_recall_policy: 'all_users',
    anti_recall_mode: 'hide_member_revoke',
    broadcast_policy: 'all_users',
    invite_greeting_template: DEFAULT_INVITE_GREETING,
    translate_api_url: '',
    translate_api_key: '',
    translate_api_key_configured: false,
    translate_model: DEFAULT_TRANSLATE_MODEL,
    ai_api_url: '',
    ai_api_key: '',
    ai_api_key_configured: false,
    ai_api_key_clear: false,
    ai_model: '',
    ai_fallback_to_translate: true,
    ai_daily_limit: DEFAULT_AI_DAILY_LIMIT,
    ai_rpm_limit: DEFAULT_AI_RPM_LIMIT,
    group_message_retention_days: 3,
    private_message_retention_days: 30,
    story_daily_limit: 5,
    story_max_video_sec: 30,
    story_archive_retention_days: 30,
    story_default_noforwards: true,
    sms_enabled: false,
    sms_gateway_url: '',
    sms_status_url: '',
    sms_call_url: '',
    sms_userid: '',
    sms_account: '',
    sms_password: '',
    sms_password_configured: false,
    sms_template: '',
    sms_extno: '',
    media_cdn_urls: [],
    media_cdn_direct_oss_enabled: false,
    direct_oss_upload_enabled: true,
    oss_upload_endpoint: '',
  });
  const [storyDailyLimitInput, setStoryDailyLimitInput] = useState('5');
  const [storyMaxVideoSecInput, setStoryMaxVideoSecInput] = useState('30');
  const [storyArchiveRetentionDaysInput, setStoryArchiveRetentionDaysInput] = useState('30');
  const [smsPasswordInput, setSmsPasswordInput] = useState('');
  const [translateApiKeyInput, setTranslateApiKeyInput] = useState('');
  const [showTranslateKey, setShowTranslateKey] = useState(false);
  const [useCustomTranslateModel, setUseCustomTranslateModel] = useState(false);
  const [aiApiKeyInput, setAiApiKeyInput] = useState('');
  const [showAiKey, setShowAiKey] = useState(false);
  const [aiApiKeyClearPending, setAiApiKeyClearPending] = useState(false);
  const [useCustomAiModel, setUseCustomAiModel] = useState(false);
  const [aiDailyLimitInput, setAiDailyLimitInput] = useState(String(DEFAULT_AI_DAILY_LIMIT));
  const [aiRpmLimitInput, setAiRpmLimitInput] = useState(String(DEFAULT_AI_RPM_LIMIT));
  const [invites, setInvites] = useState<InviteCode[]>([]);
  const [admins, setAdmins] = useState<AdminUser[]>([]);
  const [ownerUid, setOwnerUid] = useState('');
  const [customCode, setCustomCode] = useState('');
  const [maxUses, setMaxUses] = useState(999999);
  const [creatingInvite, setCreatingInvite] = useState(false);
  const [settingsLoaded, setSettingsLoaded] = useState(false);
  const [savingSection, setSavingSection] = useState<'policy' | 'retention' | 'stories' | 'sms' | 'translate' | 'ai' | 'media_cdn' | null>(null);
  const [savedMsg, setSavedMsg] = useState('');
  const [retentionSavedMsg, setRetentionSavedMsg] = useState('');
  const [storiesSavedMsg, setStoriesSavedMsg] = useState('');
  const [smsSavedMsg, setSmsSavedMsg] = useState('');
  const [translateSavedMsg, setTranslateSavedMsg] = useState('');
  const [aiSavedMsg, setAiSavedMsg] = useState('');
  const [mediaCdnSavedMsg, setMediaCdnSavedMsg] = useState('');
  const [saveErr, setSaveErr] = useState('');
  const [copiedCode, setCopiedCode] = useState('');
  const feedbackTimersRef = useRef<Record<string, number>>({});

  const scheduleFeedbackClear = (key: string, setter: (v: string) => void, msg: string, ms: number) => {
    const prev = feedbackTimersRef.current[key];
    if (prev !== undefined) {
      window.clearTimeout(prev);
    }
    setter(msg);
    feedbackTimersRef.current[key] = window.setTimeout(() => {
      setter('');
      delete feedbackTimersRef.current[key];
    }, ms);
  };

  // Media CDN & Aliyun OSS acceleration state
  const [mediaCdnUrlsText, setMediaCdnUrlsText] = useState('');
  const [ossStatus, setOssStatus] = useState<MediaOSSStatusResponse | null>(null);
  const [ossLoading, setOssLoading] = useState(false);
  const [ossRetrying, setOssRetrying] = useState(false);
  const [ossRetryMsg, setOssRetryMsg] = useState('');
  const [ossError, setOssError] = useState('');
  const [cdnProbeResults, setCdnProbeResults] = useState<Record<string, CdnDomainProbeResult>>({});

  // AI Translation & Voice-to-Text live test state
  const [translateTestText, setTranslateTestText] = useState(DEFAULT_TRANSLATE_TEST_TEXT);
  const [translateTestLang, setTranslateTestLang] = useState('zh-CN');
  const [translateTesting, setTranslateTesting] = useState(false);
  const [translateTestResult, setTranslateTestResult] = useState<TranslateTestResponse | null>(null);
  const [translateTestError, setTranslateTestError] = useState('');

  // Private AI LLM live connectivity test state
  const [aiTesting, setAiTesting] = useState(false);
  const [aiTestResult, setAiTestResult] = useState<AITestResponse | null>(null);
  const [aiTestError, setAiTestError] = useState('');

  // SMS live balance, test send, and recent logs state
  const [overageLoading, setOverageLoading] = useState(false);
  const [overageResult, setOverageResult] = useState<SmsOverageResponse | null>(null);
  const [overageError, setOverageError] = useState('');
  const [testPhone, setTestPhone] = useState('');
  const [testSending, setTestSending] = useState(false);
  const [testResult, setTestResult] = useState<SmsTestResponse | null>(null);
  const [testError, setTestError] = useState('');
  const [smsLogs, setSmsLogs] = useState<SmsLogItem[]>([]);
  const [logsLoading, setLogsLoading] = useState(false);

  // Login page animated .tgs logo hot-swap state
  const loginLogoInputRef = useRef<HTMLInputElement | null>(null);
  const [loginLogoBusy, setLoginLogoBusy] = useState(false);
  const [loginLogoMsg, setLoginLogoMsg] = useState('');
  const [loginLogoErr, setLoginLogoErr] = useState('');
  const [resetLogoConfirmOpen, setResetLogoConfirmOpen] = useState(false);

  const handleUploadLoginLogo = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = '';
    if (!file) return;
    if (!file.name.toLowerCase().endsWith('.tgs')) {
      setLoginLogoErr('请选择标准 .tgs 动态矢量文件（Lottie gzip 格式）');
      return;
    }
    if (file.size > 1024 * 1024) {
      setLoginLogoErr('动态 Logo 文件不能超过 1 MB');
      return;
    }
    setLoginLogoBusy(true);
    setLoginLogoErr('');
    setLoginLogoMsg('');
    try {
      const res = await client.uploadLoginLogo(file);
      if (res.settings) {
        setSettings(normalizeSettings(res.settings));
      } else {
        setSettings((prev) => ({ ...prev, login_logo_tgs_url: res.login_logo_tgs_url }));
      }
      scheduleFeedbackClear('loginLogo', setLoginLogoMsg, '动态 Logo 已上传并实时推送，四端登录页刷新后立即生效', 4000);
    } catch (err) {
      setLoginLogoErr(err instanceof Error ? err.message : '上传动态 Logo 失败');
    } finally {
      setLoginLogoBusy(false);
    }
  };

  const confirmResetLoginLogo = async () => {
    setLoginLogoBusy(true);
    setLoginLogoErr('');
    setLoginLogoMsg('');
    try {
      const res = await client.resetLoginLogo();
      setResetLogoConfirmOpen(false);
      if (res.settings) {
        setSettings(normalizeSettings(res.settings));
      } else {
        setSettings((prev) => ({ ...prev, login_logo_tgs_url: '' }));
      }
      scheduleFeedbackClear('loginLogo', setLoginLogoMsg, '已恢复内置「凌空掠影」默认动态 Logo', 4000);
    } catch (err) {
      setResetLogoConfirmOpen(false);
      setLoginLogoErr(err instanceof Error ? err.message : '恢复默认 Logo 失败');
    } finally {
      setLoginLogoBusy(false);
    }
  };

  const smsLogsReqSeqRef = useRef(0);
  const ossReqSeqRef = useRef(0);
  const reqSeqRef = useRef(0);

  const loadSmsLogs = async () => {
    const seq = ++smsLogsReqSeqRef.current;
    setLogsLoading(true);
    try {
      const res = await client.listSmsLogs();
      if (seq !== smsLogsReqSeqRef.current) return;
      setSmsLogs(res.logs || []);
    } catch {
      // Keep current logs silently if endpoint is not yet reachable
    } finally {
      if (seq !== smsLogsReqSeqRef.current) return;
      setLogsLoading(false);
    }
  };

  const loadOssStatus = async () => {
    const seq = ++ossReqSeqRef.current;
    setOssLoading(true);
    setOssError('');
    try {
      const status = await client.getMediaOSSStatus();
      if (seq !== ossReqSeqRef.current) return;
      setOssStatus(status);
    } catch (err) {
      if (seq !== ossReqSeqRef.current) return;
      setOssError(err instanceof Error ? err.message : '获取 OSS 状态失败');
    } finally {
      if (seq !== ossReqSeqRef.current) return;
      setOssLoading(false);
    }
  };

  const handleRetryOssSync = async () => {
    setOssRetrying(true);
    setOssRetryMsg('');
    setOssError('');
    try {
      const res = await client.retryMediaOSSSync(100);
      setOssRetryMsg(
        `补传任务已执行：本次扫描 ${res.queued} 条，成功同步 ${res.synced} 条，剩余未同步 ${res.remaining} 条`,
      );
      await loadOssStatus();
    } catch (err) {
      setOssError(err instanceof Error ? err.message : '补传未同步媒体失败');
    } finally {
      setOssRetrying(false);
    }
  };

  const probeCdnDomain = async (domainUrl: string) => {
    const clean = domainUrl.trim().replace(/\/+$/, '');
    if (!clean) return;
    setCdnProbeResults((prev) => ({ ...prev, [clean]: { checking: true } }));
    const started = performance.now();
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), 8000);
    try {
      const resp = await fetch(`${clean}/api/v1/health`, {
        method: 'GET',
        mode: 'cors',
        cache: 'no-store',
        signal: controller.signal,
      });
      const latencyMs = Math.round(performance.now() - started);
      setCdnProbeResults((prev) => ({
        ...prev,
        [clean]: {
          checking: false,
          ok: resp.ok,
          status: resp.status,
          latencyMs,
          corsOk: true,
          error: resp.ok ? undefined : `HTTP ${resp.status}`,
        },
      }));
    } catch (err) {
      const latencyMs = Math.round(performance.now() - started);
      const isAbort = err instanceof Error && err.name === 'AbortError';
      setCdnProbeResults((prev) => ({
        ...prev,
        [clean]: {
          checking: false,
          ok: false,
          latencyMs,
          corsOk: false,
          error: isAbort ? '连接超时 (>8s)' : '网络不可达或 CORS 响应头缺失',
        },
      }));
    } finally {
      window.clearTimeout(timer);
    }
  };

  const probeAllCdnDomains = async () => {
    const urls = parseCdnUrlsText(mediaCdnUrlsText);
    await Promise.all(urls.map((u) => probeCdnDomain(u)));
  };

  const load = async () => {
    const seq = ++reqSeqRef.current;
    setSaveErr('');
    try {
      const [s, inv, uRes, logsRes, ossRes] = await Promise.all([
        client.getSettings(),
        client.listInvites(),
        client.searchUsersCRM(
          { q: '', role: 'admin,super_admin', status: 'active', remark_only: false, include_member_remarks: false },
          1,
          200,
        ),
        client.listSmsLogs().catch(() => ({ logs: [] as SmsLogItem[] })),
        client.getMediaOSSStatus().catch(() => null),
      ]);
      if (seq !== reqSeqRef.current) return;
      const normalized = normalizeSettings(s.settings);
      setSettings(normalized);
      setStoryDailyLimitInput(String(normalized.story_daily_limit ?? 5));
      setStoryMaxVideoSecInput(String(normalized.story_max_video_sec ?? 30));
      setStoryArchiveRetentionDaysInput(String(normalized.story_archive_retention_days ?? 30));
      setSettingsLoaded(true);
      const initialCdnList =
        normalized.media_cdn_urls && normalized.media_cdn_urls.length > 0
          ? normalized.media_cdn_urls
          : ossRes?.media_cdn_urls || [];
      setMediaCdnUrlsText(initialCdnList.join('\n'));
      if (ossRes) {
        setOssStatus(ossRes);
      }
      setSmsPasswordInput('');
      setTranslateApiKeyInput('');
      setUseCustomTranslateModel(
        Boolean(normalized.translate_model && !isPresetTranslateModel(normalized.translate_model)),
      );
      setAiApiKeyInput('');
      setAiApiKeyClearPending(false);
      setAiDailyLimitInput(String(normalized.ai_daily_limit ?? DEFAULT_AI_DAILY_LIMIT));
      setAiRpmLimitInput(String(normalized.ai_rpm_limit ?? DEFAULT_AI_RPM_LIMIT));
      setUseCustomAiModel(Boolean(normalized.ai_model && !isPresetAIModel(normalized.ai_model)));
      setInvites(inv.invites || []);
      setSmsLogs(logsRes.logs || []);
      const adminList = (uRes.users || []).filter(
        (u) => (u.role === 'admin' || u.role === 'super_admin') && u.status === 'active',
      );
      setAdmins(adminList);
      if (!ownerUid && adminList.length > 0) {
        setOwnerUid(adminList[0].uid);
      }
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setSaveErr(`加载失败：${err instanceof Error ? err.message : '加载安全策略与邀请码配置失败，请稍后重试'}`);
    }
  };

  useEffect(() => {
    setSettingsLoaded(false);
    void load();
    return () => {
      reqSeqRef.current += 1;
      smsLogsReqSeqRef.current += 1;
      ossReqSeqRef.current += 1;
      Object.values(feedbackTimersRef.current).forEach((t) => window.clearTimeout(t));
      feedbackTimersRef.current = {};
    };
  }, [client]);

  const persistSettings = async (
    section: 'policy' | 'retention' | 'stories' | 'sms' | 'translate' | 'ai' | 'media_cdn',
    successText: string,
  ) => {
    if (!settingsLoaded) {
      setSaveErr('配置尚未加载完成，请稍候再保存');
      return;
    }
    setSavingSection(section);
    setSaveErr('');
    try {
      let payload: Partial<Omit<SystemSettings, 'features'>> & { features?: Partial<FeatureFlags> };
      const parsedCdnUrls = parseCdnUrlsText(mediaCdnUrlsText);

      if (section === 'policy') {
        const effectiveAntiRecallMode = resolveAntiRecallMode(settings);
        const normalizedAntiRecallPolicy =
          effectiveAntiRecallMode === 'allow_normal'
            ? 'disabled'
            : !settings.anti_recall_policy || settings.anti_recall_policy === 'disabled'
              ? 'all_users'
              : settings.anti_recall_policy;
        // Patch only policy-section fields so unrelated feature flags or concurrent edits are never overwritten.
        // When switching to allow_normal (or keep_with_notice), also sync features.allow_message_recall=true
        // so recall never stays stuck at false after high-security preset / category toggle.
        payload = {
          registration_mode: settings.registration_mode,
          broadcast_policy: settings.broadcast_policy,
          anti_recall_mode: effectiveAntiRecallMode,
          anti_recall_policy: normalizedAntiRecallPolicy,
          invite_greeting_template: settings.invite_greeting_template,
          ...(effectiveAntiRecallMode === 'allow_normal' || effectiveAntiRecallMode === 'keep_with_notice'
            ? {
                features: settings.features
                  ? {
                      ...settings.features,
                      anti_recall_mode: effectiveAntiRecallMode,
                      allow_message_recall: true,
                    }
                  : {
                      anti_recall_mode: effectiveAntiRecallMode,
                      allow_message_recall: true,
                    },
              }
            : {}),
        };
      } else if (section === 'retention') {
        payload = {
          group_message_retention_days: normalizeRetentionDays(settings.group_message_retention_days, 3),
          private_message_retention_days: normalizeRetentionDays(settings.private_message_retention_days, 30),
        };
      } else if (section === 'stories') {
        payload = {
          story_daily_limit: clampPolicyInt(storyDailyLimitInput, 5, 1, 50),
          story_max_video_sec: clampPolicyInt(storyMaxVideoSecInput, 30, 5, 120),
          story_archive_retention_days: clampPolicyInt(storyArchiveRetentionDaysInput, 30, 1, 365),
          story_default_noforwards: settings.story_default_noforwards !== false,
        };
      } else if (section === 'sms') {
        const trimmedPassword = smsPasswordInput.trim();
        payload = {
          sms_enabled: Boolean(settings.sms_enabled),
          sms_gateway_url: (settings.sms_gateway_url || '').trim(),
          sms_status_url: (settings.sms_status_url || '').trim(),
          sms_call_url: (settings.sms_call_url || '').trim(),
          sms_userid: (settings.sms_userid || '').trim(),
          sms_account: (settings.sms_account || '').trim(),
          sms_template: (settings.sms_template || '').trim(),
          sms_extno: (settings.sms_extno || '').trim(),
          ...(trimmedPassword ? { sms_password: trimmedPassword } : {}),
        };
      } else if (section === 'translate') {
        const trimmedTranslateKey = translateApiKeyInput.trim();
        payload = {
          translate_api_url: (settings.translate_api_url || '').trim(),
          translate_model: (settings.translate_model || '').trim() || DEFAULT_TRANSLATE_MODEL,
          ...(trimmedTranslateKey ? { translate_api_key: trimmedTranslateKey } : {}),
        };
      } else if (section === 'ai') {
        const trimmedAiKey = aiApiKeyInput.trim();
        const hasNewAiKey = trimmedAiKey.length > 0 && !isMaskedSecretInput(trimmedAiKey);
        const nextDailyLimit = clampPolicyInt(aiDailyLimitInput, DEFAULT_AI_DAILY_LIMIT, 1, 10000);
        const nextRpmLimit = clampPolicyInt(aiRpmLimitInput, DEFAULT_AI_RPM_LIMIT, 1, 120);
        payload = {
          ai_api_url: (settings.ai_api_url || '').trim(),
          ai_model: (settings.ai_model || '').trim(),
          ai_fallback_to_translate: settings.ai_fallback_to_translate !== false,
          ai_daily_limit: nextDailyLimit,
          ai_rpm_limit: nextRpmLimit,
          ...(hasNewAiKey
            ? { ai_api_key: trimmedAiKey }
            : aiApiKeyClearPending
              ? { ai_api_key_clear: true }
              : {}),
        };
      } else {
        payload = {
          media_cdn_urls: parsedCdnUrls,
          media_cdn_direct_oss_enabled: Boolean(settings.media_cdn_direct_oss_enabled),
          direct_oss_upload_enabled: settings.direct_oss_upload_enabled !== false,
          oss_upload_endpoint: String(settings.oss_upload_endpoint || '').trim().replace(/\/+$/, ''),
        };
      }

      const res = await client.updateSettings(payload);
      const normalized = normalizeSettings(res.settings);
      setSettings(normalized);
      setStoryDailyLimitInput(String(normalized.story_daily_limit ?? 5));
      setStoryMaxVideoSecInput(String(normalized.story_max_video_sec ?? 30));
      setStoryArchiveRetentionDaysInput(String(normalized.story_archive_retention_days ?? 30));
      setAiDailyLimitInput(String(normalized.ai_daily_limit ?? DEFAULT_AI_DAILY_LIMIT));
      setAiRpmLimitInput(String(normalized.ai_rpm_limit ?? DEFAULT_AI_RPM_LIMIT));
      if (section === 'media_cdn') {
        setMediaCdnUrlsText((normalized.media_cdn_urls || parsedCdnUrls).join('\n'));
      }
      if (section === 'sms') {
        setSmsPasswordInput('');
      }
      if (section === 'translate') {
        setTranslateApiKeyInput('');
        setUseCustomTranslateModel(
          Boolean(normalized.translate_model && !isPresetTranslateModel(normalized.translate_model)),
        );
      }
      if (section === 'ai') {
        setAiApiKeyInput('');
        setAiApiKeyClearPending(false);
        setUseCustomAiModel(Boolean(normalized.ai_model && !isPresetAIModel(normalized.ai_model)));
      }

      if (section === 'policy') {
        scheduleFeedbackClear('policy', setSavedMsg, successText, 3000);
      } else if (section === 'retention') {
        scheduleFeedbackClear('retention', setRetentionSavedMsg, successText, 3000);
      } else if (section === 'stories') {
        scheduleFeedbackClear('stories', setStoriesSavedMsg, successText, 3500);
      } else if (section === 'translate') {
        scheduleFeedbackClear('translate', setTranslateSavedMsg, successText, 3500);
      } else if (section === 'ai') {
        scheduleFeedbackClear('ai', setAiSavedMsg, successText, 3500);
      } else if (section === 'media_cdn') {
        scheduleFeedbackClear('media_cdn', setMediaCdnSavedMsg, successText, 4000);
        void loadOssStatus();
      } else {
        scheduleFeedbackClear('sms', setSmsSavedMsg, successText, 3000);
      }
    } catch (err) {
      setSaveErr(`保存失败：${err instanceof Error ? err.message : '请重试'}`);
    } finally {
      setSavingSection(null);
    }
  };

  const handleTestTranslateEngine = async () => {
    const sample = translateTestText.trim() || DEFAULT_TRANSLATE_TEST_TEXT;
    setTranslateTesting(true);
    setTranslateTestError('');
    setTranslateTestResult(null);
    try {
      const payload: {
        text: string;
        target_lang: string;
        translate_api_url?: string;
        translate_api_key?: string;
        translate_model?: string;
      } = {
        text: sample,
        target_lang: translateTestLang,
        translate_api_url: (settings.translate_api_url || '').trim(),
        translate_model: (settings.translate_model || '').trim() || DEFAULT_TRANSLATE_MODEL,
      };
      const trimmedKey = translateApiKeyInput.trim();
      if (trimmedKey) {
        payload.translate_api_key = trimmedKey;
      }
      const res = await client.testTranslateEngine(payload);
      setTranslateTestResult(res);
      if (res.ok === false || res.error) {
        setTranslateTestError(res.error || res.message || '翻译引擎测试未通过');
      }
    } catch (err) {
      setTranslateTestError(err instanceof Error ? err.message : '翻译引擎测试请求失败');
    } finally {
      setTranslateTesting(false);
    }
  };

  const handleTestAIEngine = async () => {
    const trimmedKey = aiApiKeyInput.trim();
    const hasNewAiKey = trimmedKey.length > 0 && !isMaskedSecretInput(trimmedKey);
    setAiTesting(true);
    setAiTestError('');
    setAiTestResult(null);
    const startedAt = performance.now();
    try {
      const payload: {
        ai_api_url?: string;
        ai_api_key?: string;
        ai_model?: string;
        ai_fallback_to_translate?: boolean;
      } = {
        ai_api_url: (settings.ai_api_url || '').trim(),
        ai_model: (settings.ai_model || '').trim(),
        ai_fallback_to_translate: settings.ai_fallback_to_translate !== false,
      };
      if (hasNewAiKey) {
        payload.ai_api_key = trimmedKey;
      }
      const res = await client.testAIEngine(payload);
      const measuredLatency =
        typeof res.latency_ms === 'number' ? res.latency_ms : Math.round(performance.now() - startedAt);
      const sanitized: AITestResponse = {
        ...res,
        latency_ms: measuredLatency,
        reply: res.reply ? scrubSecretText(res.reply, trimmedKey) : res.reply,
        output: res.output ? scrubSecretText(res.output, trimmedKey) : res.output,
        text: res.text ? scrubSecretText(res.text, trimmedKey) : res.text,
        detail: res.detail ? scrubSecretText(res.detail, trimmedKey) : res.detail,
        warning: res.warning ? scrubSecretText(res.warning, trimmedKey) : res.warning,
        message: res.message ? scrubSecretText(res.message, trimmedKey) : res.message,
        error: res.error ? scrubSecretText(res.error, trimmedKey) : res.error,
      };
      setAiTestResult(sanitized);
      if (sanitized.ok === false || sanitized.error) {
        setAiTestError(sanitized.error || sanitized.detail || sanitized.message || '私服 AI 连通性测试未通过');
      }
    } catch (err) {
      const rawErr = err instanceof Error ? err.message : '私服 AI 连通性测试请求失败';
      setAiTestError(scrubSecretText(rawErr, trimmedKey));
    } finally {
      setAiTesting(false);
    }
  };

  const handleQueryOverage = async () => {
    setOverageLoading(true);
    setOverageError('');
    try {
      const res = await client.getSmsOverage();
      setOverageResult(res);
      if (!res.ok) {
        setOverageError(res.message || '余额查询返回失败状态');
      }
    } catch (err) {
      setOverageResult(null);
      setOverageError(err instanceof Error ? err.message : '查询短信余额失败');
    } finally {
      setOverageLoading(false);
    }
  };

  const handleSendTestSms = async () => {
    const phone = testPhone.trim();
    if (!phone) {
      setTestError('请先输入测试接收手机号');
      return;
    }
    setTestSending(true);
    setTestError('');
    setTestResult(null);
    try {
      const res = await client.sendTestSms(phone);
      setTestResult(res);
      if (!res.ok) {
        setTestError(res.message || '测试短信发送失败');
      }
      await loadSmsLogs();
    } catch (err) {
      setTestError(err instanceof Error ? err.message : '发送测试验证码失败');
    } finally {
      setTestSending(false);
    }
  };

  const genInvite = async () => {
    if (creatingInvite) return;
    if (!Number.isFinite(maxUses) || maxUses < 1) {
      setSaveErr('邀请码最大使用次数必须为大于等于 1 的整数');
      return;
    }
    setCreatingInvite(true);
    setSaveErr('');
    try {
      await client.createInvite(Math.floor(maxUses), ownerUid || undefined, customCode.trim() || undefined);
      setCustomCode('');
      await load();
    } catch (err) {
      setSaveErr(`生成邀请码失败：${err instanceof Error ? err.message : '请稍后重试'}`);
    } finally {
      setCreatingInvite(false);
    }
  };

  const copyCode = async (code: string) => {
    const ok = await copyTextToClipboard(code);
    if (ok) {
      setCopiedCode(code);
      setTimeout(() => setCopiedCode(''), 1800);
    }
  };

  const greetingPreview = (settings.invite_greeting_template || DEFAULT_INVITE_GREETING)
    .replaceAll('{nickname}', '王经理')
    .replaceAll('{username}', 'zhangsan')
    .replaceAll('{code}', invites[0]?.code || '457219');

  const rawSmsTemplate = (settings.sms_template || '').trim() || DEFAULT_SMS_TEMPLATE_EXAMPLE;
  const smsTemplatePreview = rawSmsTemplate.includes('{code}')
    ? rawSmsTemplate.replaceAll('{code}', '482915')
    : rawSmsTemplate.includes('%')
      ? rawSmsTemplate.replace('%', '482915')
      : `${rawSmsTemplate}482915`;

  const groupDays = settings.group_message_retention_days ?? 3;
  const privateDays = settings.private_message_retention_days ?? 30;
  const activeTranslateUrl = (settings.translate_api_url || '').trim();
  const activeTranslateModel = (settings.translate_model || '').trim() || DEFAULT_TRANSLATE_MODEL;
  const isGeminiConfigured =
    activeTranslateUrl.toLowerCase().includes('googleapis.com') ||
    activeTranslateUrl.toLowerCase().includes('gemini') ||
    activeTranslateModel.toLowerCase().startsWith('gemini');
  const translateOutputText =
    translateTestResult?.translated ||
    translateTestResult?.translated_text ||
    translateTestResult?.translation ||
    translateTestResult?.text ||
    '';
  const translateEngineLabel =
    translateTestResult?.provider || translateTestResult?.engine || '';
  const isTranslateTestFallbackOrWarn = Boolean(
    translateTestError ||
      translateTestResult?.ok === false ||
      translateTestResult?.fallback_used ||
      translateTestResult?.fallback ||
      translateTestResult?.warning ||
      (translateEngineLabel.toLowerCase() === 'builtin' && activeTranslateUrl.length > 0),
  );
  const translateDetailText =
    translateTestError ||
    translateTestResult?.detail ||
    translateTestResult?.warning ||
    translateTestResult?.message ||
    '';

  const activeAiUrl = (settings.ai_api_url || '').trim();
  const activeAiModel = (settings.ai_model || '').trim();
  const aiFallbackEnabled = settings.ai_fallback_to_translate !== false;
  const aiEngineLabel = aiTestResult?.provider || aiTestResult?.engine || '';
  const aiOutputText = aiTestResult?.reply || aiTestResult?.output || aiTestResult?.text || '';
  const isAiTestWarnOrErr = Boolean(aiTestError || aiTestResult?.ok === false || aiTestResult?.error);
  const aiDetailText =
    aiTestError ||
    aiTestResult?.detail ||
    aiTestResult?.warning ||
    aiTestResult?.message ||
    '';

  return (
    <div className="space-y-6">
      <h2 className="text-xl font-bold text-white">全局安全策略、消息留存与短信注册中心</h2>

      {saveErr && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{saveErr}</span>
        </div>
      )}

      {/* General Security & Registration Policy */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-white">
          <Shield className="w-4 h-4 text-emerald-400" />
          权限与合规策略
        </div>
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">用户注册模式</label>
            <select
              value={settings.registration_mode}
              onChange={(e) => setSettings({ ...settings, registration_mode: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="sms_open">短信验证码注册（邀请码选填，推荐）</option>
              <option value="sms_and_invite">短信验证码 + 管理员邀请码双重注册</option>
              <option value="invite_only">仅管理员邀请码注册</option>
              <option value="open">开放注册（填邀请码仍自动加管理员）</option>
              <option value="admin_only">关闭自助注册（仅管理员开号）</option>
            </select>
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">快捷群发台权限</label>
            <select
              value={settings.broadcast_policy}
              onChange={(e) => setSettings({ ...settings, broadcast_policy: e.target.value })}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            >
              <option value="all_users">全员可用</option>
              <option value="admins_only">仅管理员可用</option>
            </select>
          </div>
        </div>

        {/* 3-Mode Anti-Recall Radio Group (Round 10 / Problem 7) */}
        <div className="rounded-xl bg-slate-950/75 border border-slate-800/90 p-4 space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <div className="text-xs font-semibold text-white flex items-center gap-2">
                <span>消息防撤回模式（anti_recall_mode）</span>
                <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30">
                  {ANTI_RECALL_MODE_OPTIONS.find((opt) => opt.value === resolveAntiRecallMode(settings))?.title}
                </span>
              </div>
              <p className="text-[11px] text-slate-400 mt-0.5">
                保存后通过 <code className="text-sky-400">config.updated</code> 与 MTProto 秒级热推送至 Web / Windows / Android / iOS 全四端。
              </p>
            </div>
          </div>

          <div
            role="radiogroup"
            aria-label="消息防撤回模式"
            className="grid grid-cols-1 md:grid-cols-3 gap-2.5"
          >
            {ANTI_RECALL_MODE_OPTIONS.map((opt) => {
              const currentMode = resolveAntiRecallMode(settings);
              const checked = currentMode === opt.value;
              return (
                <label
                  key={opt.value}
                  data-anti-recall-mode={opt.value}
                  className={`flex items-start gap-2.5 p-3 rounded-xl border transition cursor-pointer ${
                    checked
                      ? 'bg-emerald-500/12 border-emerald-400/60 text-white shadow-sm shadow-emerald-950/40'
                      : 'bg-slate-900/75 border-slate-800 text-slate-300 hover:border-slate-700'
                  }`}
                >
                  <input
                    type="radio"
                    name="policies_anti_recall_mode"
                    value={opt.value}
                    checked={checked}
                    onChange={() =>
                      setSettings((prev) => {
                        const nextPolicy =
                          opt.value === 'allow_normal'
                            ? 'disabled'
                            : !prev.anti_recall_policy || prev.anti_recall_policy === 'disabled'
                              ? 'all_users'
                              : prev.anti_recall_policy;
                        return {
                          ...prev,
                          anti_recall_mode: opt.value,
                          anti_recall_policy: nextPolicy,
                          features: prev.features
                            ? {
                                ...prev.features,
                                anti_recall_mode: opt.value,
                                ...(opt.value === 'allow_normal' || opt.value === 'keep_with_notice'
                                  ? { allow_message_recall: true }
                                  : {}),
                              }
                            : prev.features,
                        };
                      })
                    }
                    className="mt-0.5 accent-emerald-500 shrink-0"
                  />
                  <div className="min-w-0">
                    <div className="flex items-center gap-1.5 flex-wrap">
                      <span className="text-xs font-semibold text-white">{opt.title}</span>
                      {opt.badge && (
                        <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/20 text-emerald-300 border border-emerald-500/35">
                          {opt.badge}
                        </span>
                      )}
                    </div>
                    <code className="text-[10px] text-slate-500 block mt-0.5">{opt.value}</code>
                    <p className="text-[11px] text-slate-400 mt-1 leading-relaxed">{opt.desc}</p>
                  </div>
                </label>
              );
            })}
          </div>

          {resolveAntiRecallMode(settings) === 'keep_with_notice' && (
            <div className="pt-2 border-t border-slate-800/80 max-w-md">
              <label className="block text-xs text-slate-400 mb-1.5">
                留痕防撤回原文可见范围（anti_recall_policy）
              </label>
              <select
                value={settings.anti_recall_policy === 'admins_only' ? 'admins_only' : 'all_users'}
                onChange={(e) => setSettings({ ...settings, anti_recall_policy: e.target.value })}
                className="w-full px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm text-white"
              >
                <option value="all_users">全员可见撤回原文（强留存）</option>
                <option value="admins_only">仅管理员与后台可见原文</option>
              </select>
            </div>
          )}
        </div>
        <div>
          <label className="block text-xs text-slate-400 mb-1.5">
            邀请码注册成功自动打招呼文案（支持 {'{nickname}'}、{'{username}'}、{'{code}'}）
          </label>
          <input
            type="text"
            value={settings.invite_greeting_template || ''}
            onChange={(e) =>
              setSettings({ ...settings, invite_greeting_template: e.target.value })
            }
            placeholder={DEFAULT_INVITE_GREETING}
            className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
          />
          <div className="mt-1.5 text-xs text-slate-400">
            实时预览：<span className="text-emerald-300">{greetingPreview}</span>
          </div>
        </div>
        <div className="flex items-center gap-3">
          <button
            type="button"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings('policy', '全局安全策略与自动打招呼文案已保存并实时生效！')
            }
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'policy' ? '保存中…' : '保存策略'}
          </button>
          {savedMsg && <span className="text-xs text-emerald-400">{savedMsg}</span>}
        </div>
      </div>

      {/* Message Auto-Retention & Scheduled Deletion Policy Card */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <Clock className="w-4 h-4 text-amber-400" />
            消息自动留存与定时删除策略
          </div>
          <span className="text-xs text-amber-300/90 bg-amber-500/10 border border-amber-500/20 px-2.5 py-1 rounded-full">
            当前生效：群聊 {groupDays === 0 ? '永久保存' : `${groupDays} 天`} · 私聊{' '}
            {privateDays === 0 ? '永久保存' : `${privateDays} 天`}
          </span>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-2 gap-5">
          {/* Group retention */}
          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-3">
            <div className="flex items-center justify-between gap-2">
              <label
                htmlFor="group-retention-days"
                className="text-xs font-semibold text-slate-200"
              >
                群聊消息默认自动保存天数
              </label>
              <span className="text-[11px] text-slate-500">默认 3 天 · 0 = 永久保存</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="group-retention-days"
                type="number"
                min={0}
                max={3650}
                value={groupDays}
                onChange={(e) =>
                  setSettings({
                    ...settings,
                    group_message_retention_days: Math.max(0, Math.floor(Number(e.target.value) || 0)),
                  })
                }
                className="w-28 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">
                {groupDays === 0 ? '天（永久保存，不自动删除）' : '天后自动清理过期群聊消息'}
              </span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {GROUP_RETENTION_PRESETS.map((preset) => {
                const active = groupDays === preset.days;
                return (
                  <button
                    key={preset.days}
                    type="button"
                    onClick={() =>
                      setSettings({ ...settings, group_message_retention_days: preset.days })
                    }
                    className={`px-2.5 py-1 rounded-lg text-xs border transition cursor-pointer ${
                      active
                        ? 'bg-amber-500/20 border-amber-500/40 text-amber-300 font-semibold'
                        : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                    }`}
                  >
                    {preset.label}
                  </button>
                );
              })}
            </div>
          </div>

          {/* Private chat retention */}
          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-3">
            <div className="flex items-center justify-between gap-2">
              <label
                htmlFor="private-retention-days"
                className="text-xs font-semibold text-slate-200"
              >
                私聊消息默认自动保存天数
              </label>
              <span className="text-[11px] text-slate-500">默认 30 天 · 0 = 永久保存</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="private-retention-days"
                type="number"
                min={0}
                max={3650}
                value={privateDays}
                onChange={(e) =>
                  setSettings({
                    ...settings,
                    private_message_retention_days: Math.max(0, Math.floor(Number(e.target.value) || 0)),
                  })
                }
                className="w-28 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">
                {privateDays === 0 ? '天（永久保存，不自动删除）' : '天后自动清理过期私聊消息'}
              </span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {PRIVATE_RETENTION_PRESETS.map((preset) => {
                const active = privateDays === preset.days;
                return (
                  <button
                    key={preset.days}
                    type="button"
                    onClick={() =>
                      setSettings({ ...settings, private_message_retention_days: preset.days })
                    }
                    className={`px-2.5 py-1 rounded-lg text-xs border transition cursor-pointer ${
                      active
                        ? 'bg-sky-500/20 border-sky-500/40 text-sky-300 font-semibold'
                        : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                    }`}
                  >
                    {preset.label}
                  </button>
                );
              })}
            </div>
          </div>
        </div>

        <div className="px-3.5 py-2.5 rounded-xl bg-slate-950/70 border border-slate-800/80 text-xs text-slate-400 leading-relaxed">
          说明：个人「收藏夹 (Saved Messages)」自聊消息自动豁免，永久保留不参与自动删除；修改保存天数并保存后，服务端后台清理器将在{' '}
          <span className="text-amber-300 font-medium">60 秒内</span> 自动按新策略执行并向在线客户端同步删除事件。
        </div>

        <div className="flex items-center gap-3">
          <button
            type="button"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings(
                'retention',
                '消息自动留存策略已保存，服务端将在 60 秒内自动生效！',
              )
            }
            className="px-4 py-2 rounded-xl bg-amber-600 hover:bg-amber-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'retention' ? '保存中…' : '保存留存策略'}
          </button>
          {retentionSavedMsg && (
            <span className="text-xs text-emerald-400">{retentionSavedMsg}</span>
          )}
        </div>
      </div>

      {/* Stories Quota, Video Duration & Auto-Cleanup Retention Policy Card (D6/D8) */}
      <div
        data-testid="policies-stories-quota-card"
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <Film className="w-4 h-4 text-emerald-400" />
            动态（Stories）发布配额与归档自动清理策略
          </div>
          <span className="text-xs text-emerald-300/90 bg-emerald-500/10 border border-emerald-500/20 px-2.5 py-1 rounded-full">
            当前生效：每日 {settings.story_daily_limit ?? 5} 条 · 视频上限 {settings.story_max_video_sec ?? 30} 秒 · 保留 {settings.story_archive_retention_days ?? 30} 天
          </span>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <label htmlFor="policy-story-daily-limit" className="text-xs font-semibold text-slate-200">
                每日发布上限
              </label>
              <span className="text-[11px] text-slate-500">默认 5 条 · 1–50</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="policy-story-daily-limit"
                type="number"
                min={1}
                max={50}
                value={storyDailyLimitInput}
                onChange={(e) => setStoryDailyLimitInput(e.target.value)}
                onBlur={() => {
                  const clamped = clampPolicyInt(storyDailyLimitInput, 5, 1, 50);
                  setStoryDailyLimitInput(String(clamped));
                  setSettings((prev) => ({ ...prev, story_daily_limit: clamped }));
                }}
                className="w-24 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">条 / 人 / 天</span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {[3, 5, 10, 20].map((v) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => {
                    setStoryDailyLimitInput(String(v));
                    setSettings({ ...settings, story_daily_limit: v });
                  }}
                  className={`px-2 py-0.5 rounded-lg text-[11px] border cursor-pointer ${
                    clampPolicyInt(storyDailyLimitInput, 5, 1, 50) === v
                      ? 'bg-emerald-500/20 border-emerald-500/40 text-emerald-300 font-semibold'
                      : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                  }`}
                >
                  {v}条{v === 5 ? '(默认)' : ''}
                </button>
              ))}
            </div>
          </div>

          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <label htmlFor="policy-story-max-video-sec" className="text-xs font-semibold text-slate-200">
                单条视频最大时长
              </label>
              <span className="text-[11px] text-slate-500">默认 30 秒 · 5–120</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="policy-story-max-video-sec"
                type="number"
                min={5}
                max={120}
                value={storyMaxVideoSecInput}
                onChange={(e) => setStoryMaxVideoSecInput(e.target.value)}
                onBlur={() => {
                  const clamped = clampPolicyInt(storyMaxVideoSecInput, 30, 5, 120);
                  setStoryMaxVideoSecInput(String(clamped));
                  setSettings((prev) => ({ ...prev, story_max_video_sec: clamped }));
                }}
                className="w-24 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">秒（四端拍摄与服务端联动校验）</span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {[15, 30, 60, 120].map((v) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => {
                    setStoryMaxVideoSecInput(String(v));
                    setSettings({ ...settings, story_max_video_sec: v });
                  }}
                  className={`px-2 py-0.5 rounded-lg text-[11px] border cursor-pointer ${
                    clampPolicyInt(storyMaxVideoSecInput, 30, 5, 120) === v
                      ? 'bg-sky-500/20 border-sky-500/40 text-sky-300 font-semibold'
                      : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                  }`}
                >
                  {v}秒{v === 30 ? '(默认)' : ''}
                </button>
              ))}
            </div>
          </div>

          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <label htmlFor="policy-story-archive-days" className="text-xs font-semibold text-slate-200">
                过期未置顶动态自动清理保留天数
              </label>
              <span className="text-[11px] text-slate-500">默认 30 天 · 1–365</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="policy-story-archive-days"
                type="number"
                min={1}
                max={365}
                value={storyArchiveRetentionDaysInput}
                onChange={(e) => setStoryArchiveRetentionDaysInput(e.target.value)}
                onBlur={() => {
                  const clamped = clampPolicyInt(storyArchiveRetentionDaysInput, 30, 1, 365);
                  setStoryArchiveRetentionDaysInput(String(clamped));
                  setSettings((prev) => ({ ...prev, story_archive_retention_days: clamped }));
                }}
                className="w-24 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">天后自动清理并回收 OSS 媒体</span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {[7, 15, 30, 90].map((v) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => {
                    setStoryArchiveRetentionDaysInput(String(v));
                    setSettings({ ...settings, story_archive_retention_days: v });
                  }}
                  className={`px-2 py-0.5 rounded-lg text-[11px] border cursor-pointer ${
                    clampPolicyInt(storyArchiveRetentionDaysInput, 30, 1, 365) === v
                      ? 'bg-amber-500/20 border-amber-500/40 text-amber-300 font-semibold'
                      : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                  }`}
                >
                  {v}天{v === 30 ? '(默认)' : ''}
                </button>
              ))}
            </div>
          </div>
        </div>

        <div className="flex flex-wrap items-center justify-between gap-3 p-3.5 rounded-xl bg-slate-950/70 border border-slate-800/80">
          <div className="space-y-0.5">
            <div className="text-xs font-semibold text-white flex items-center gap-2">
              <span>发布动态默认开启防保存 / 防截屏（story_default_noforwards）</span>
              <span className="px-2 py-0.5 rounded-full text-[10px] bg-indigo-500/15 text-indigo-300 border border-indigo-500/30">
                {settings.story_default_noforwards !== false ? '默认强保护' : '默认允许保存'}
              </span>
            </div>
            <p className="text-[11px] text-slate-400">
              开启后四端发布新动态默认勾选禁止他人保存/截屏/转发；叠加全局防泄密或禁止媒体下载时强制锁死。
              <span className="text-amber-300 font-medium ml-1">提示：已置顶资料页动态不受自动清理影响。</span>
            </p>
          </div>
          <button
            type="button"
            role="switch"
            aria-label="发布动态默认开启防保存/防截屏"
            aria-checked={settings.story_default_noforwards !== false}
            onClick={() =>
              setSettings({
                ...settings,
                story_default_noforwards: settings.story_default_noforwards === false,
              })
            }
            className={`relative inline-flex h-6 w-11 shrink-0 rounded-full transition-colors cursor-pointer ${
              settings.story_default_noforwards !== false ? 'bg-emerald-500' : 'bg-slate-700'
            }`}
          >
            <span
              className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform mt-1 ${
                settings.story_default_noforwards !== false ? 'translate-x-6' : 'translate-x-1'
              }`}
            />
          </button>
        </div>

        <div className="flex items-center gap-3">
          <button
            type="button"
            data-testid="policies-save-stories-btn"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings(
                'stories',
                '动态（Stories）发布配额与自动清理策略已保存并实时同步至全四端！',
              )
            }
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'stories' ? '保存中…' : '保存动态策略'}
          </button>
          {storiesSavedMsg && (
            <span className="text-xs text-emerald-400">{storiesSavedMsg}</span>
          )}
        </div>
      </div>

      {/* SMS Verification Gateway Configuration & Live Balance Monitor Card */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-5">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3.5">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white">
              <Smartphone className="w-4 h-4 text-sky-400" />
              短信验证码网关配置与实时余额监控
              <span
                className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                  settings.sms_enabled
                    ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                    : 'bg-slate-800 text-slate-400'
                }`}
              >
                {settings.sms_enabled ? '短信服务已启用' : '短信服务未启用'}
              </span>
            </div>
            <div className="text-xs text-slate-400 mt-1">
              网关账号与密码仅保存在服务端数据库/环境变量，绝不下发至公开接口或客户端。
            </div>
          </div>

          <label className="inline-flex items-center gap-2.5 text-xs font-medium text-slate-200 cursor-pointer select-none">
            <span>启用短信验证码</span>
            <button
              type="button"
              role="switch"
              aria-checked={Boolean(settings.sms_enabled)}
              onClick={() =>
                setSettings({ ...settings, sms_enabled: !settings.sms_enabled })
              }
              className={`relative inline-flex h-6 w-11 shrink-0 rounded-full transition-colors cursor-pointer ${
                settings.sms_enabled ? 'bg-emerald-500' : 'bg-slate-700'
              }`}
            >
              <span
                className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform mt-1 ${
                  settings.sms_enabled ? 'translate-x-6' : 'translate-x-1'
                }`}
              />
            </button>
          </label>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div className="md:col-span-3 lg:col-span-1">
            <label className="block text-xs text-slate-400 mb-1.5">短信发送/余额网关 URL</label>
            <input
              type="text"
              value={settings.sms_gateway_url || ''}
              onChange={(e) => setSettings({ ...settings, sms_gateway_url: e.target.value })}
              placeholder="http://sms.example.com:8088/v2sms.aspx"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono"
            />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">状态报告查询 URL（可选）</label>
            <input
              type="text"
              value={settings.sms_status_url || ''}
              onChange={(e) => setSettings({ ...settings, sms_status_url: e.target.value })}
              placeholder="http://sms.example.com:8088/v2statusApi.aspx"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono"
            />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">上行回执查询 URL（可选）</label>
            <input
              type="text"
              value={settings.sms_call_url || ''}
              onChange={(e) => setSettings({ ...settings, sms_call_url: e.target.value })}
              placeholder="http://sms.example.com:8088/v2callApi.aspx"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono"
            />
          </div>

          <div>
            <label className="block text-xs text-slate-400 mb-1.5">企业 ID (userid)</label>
            <input
              type="text"
              value={settings.sms_userid || ''}
              onChange={(e) => setSettings({ ...settings, sms_userid: e.target.value })}
              placeholder="请输入企业 ID"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono"
            />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">网关账号 (account)</label>
            <input
              type="text"
              value={settings.sms_account || ''}
              onChange={(e) => setSettings({ ...settings, sms_account: e.target.value })}
              placeholder="请输入短信网关账号"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
          </div>
          <div>
            <label className="flex items-center justify-between text-xs text-slate-400 mb-1.5">
              <span>网关密码 (password)</span>
              {settings.sms_password_configured && (
                <span className="text-[11px] text-emerald-400">已安全配置</span>
              )}
            </label>
            <input
              type="password"
              autoComplete="new-password"
              value={smsPasswordInput}
              onChange={(e) => setSmsPasswordInput(e.target.value)}
              placeholder={
                settings.sms_password_configured ? '已配置（留空不修改）' : '请输入短信网关密码'
              }
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
          </div>

          <div className="md:col-span-2">
            <label className="block text-xs text-slate-400 mb-1.5">
              短信验证码内容模板（支持 <code>%</code> 或 <code>{'{code}'}</code> 占位符）
            </label>
            <input
              type="text"
              value={settings.sms_template || ''}
              onChange={(e) => setSettings({ ...settings, sms_template: e.target.value })}
              placeholder={DEFAULT_SMS_TEMPLATE_EXAMPLE}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
            <div className="mt-1.5 text-xs text-slate-400">
              6 位验证码实时渲染预览：
              <span className="text-sky-300 font-medium">{smsTemplatePreview}</span>
            </div>
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">扩展子号 ExtNo（可选）</label>
            <input
              type="text"
              value={settings.sms_extno || ''}
              onChange={(e) => setSettings({ ...settings, sms_extno: e.target.value })}
              placeholder="留空默认不附加扩展号"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white font-mono"
            />
          </div>
        </div>

        {/* Save SMS Config & Live Overage Query */}
        <div className="flex flex-wrap items-center gap-3">
          <button
            type="button"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings('sms', '短信网关配置已保存（密码留空保持原值）并实时生效！')
            }
            className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'sms' ? '保存中…' : '保存短信配置'}
          </button>

          <button
            type="button"
            disabled={overageLoading}
            onClick={() => void handleQueryOverage()}
            className="px-4 py-2 rounded-xl bg-emerald-600/20 hover:bg-emerald-600/30 border border-emerald-500/35 text-emerald-300 text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Wallet className={`w-4 h-4 ${overageLoading ? 'animate-pulse' : ''}`} />
            {overageLoading ? '查询中…' : '查询短信余额'}
          </button>

          {smsSavedMsg && <span className="text-xs text-emerald-400">{smsSavedMsg}</span>}
        </div>

        {/* Live Overage Display */}
        {(overageResult || overageError) && (
          <div
            className={`p-3.5 rounded-xl border text-xs ${
              overageResult?.ok
                ? 'bg-emerald-500/10 border-emerald-500/30 text-emerald-200'
                : 'bg-rose-500/10 border-rose-500/30 text-rose-200'
            }`}
          >
            {overageResult?.ok ? (
              <div className="flex flex-wrap items-center gap-x-6 gap-y-2">
                <span>
                  计费方式 (Payinfo)：
                  <strong className="text-white ml-1">{overageResult.payinfo || '-'}</strong>
                </span>
                <span>
                  剩余点数 (Overage)：
                  <strong className="text-emerald-300 font-mono text-sm ml-1">
                    {overageResult.overage ?? 0}
                  </strong>
                </span>
                <span>
                  累计发送 (SendTotal)：
                  <strong className="text-sky-300 font-mono text-sm ml-1">
                    {overageResult.send_total ?? 0}
                  </strong>
                </span>
                {overageResult.message && (
                  <span className="text-slate-300">说明：{overageResult.message}</span>
                )}
              </div>
            ) : (
              <div>余额查询失败：{overageError || overageResult?.message || '未知错误'}</div>
            )}
          </div>
        )}

        {/* Test SMS Send Row */}
        <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-3">
          <div className="text-xs font-semibold text-slate-200">通道连通性实测（发送测试验证码）</div>
          <div className="flex flex-wrap items-center gap-2.5">
            <input
              type="tel"
              value={testPhone}
              onChange={(e) => setTestPhone(e.target.value)}
              placeholder="输入 11 位测试手机号（例如 13800138000）"
              className="flex-1 min-w-[220px] px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm text-white font-mono"
            />
            <button
              type="button"
              disabled={testSending}
              onClick={() => void handleSendTestSms()}
              className="px-4 py-2 rounded-xl bg-indigo-600 hover:bg-indigo-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
            >
              <Send className="w-3.5 h-3.5" />
              {testSending ? '发送中…' : '发送测试验证码'}
            </button>
          </div>
          {testResult?.ok && (
            <div className="text-xs text-emerald-300">
              测试验证码已提交成功！
              {testResult.task_id ? ` TaskID: ${testResult.task_id}` : ''}
              {typeof testResult.remain_point === 'number'
                ? ` · 剩余点数: ${testResult.remain_point}`
                : ''}
              {testResult.message ? ` · ${testResult.message}` : ''}
            </div>
          )}
          {testError && <div className="text-xs text-rose-300">发送失败：{testError}</div>}
        </div>

        {/* Recent SMS Send Logs Table */}
        <div className="rounded-xl border border-slate-800 overflow-hidden bg-slate-950/60">
          <div className="px-4 py-2.5 border-b border-slate-800 flex items-center justify-between gap-2">
            <span className="text-xs font-semibold text-slate-200">
              近期短信发送记录（脱敏展示）
            </span>
            <button
              type="button"
              disabled={logsLoading}
              onClick={() => void loadSmsLogs()}
              className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 text-xs inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
            >
              <RefreshCw className={`w-3 h-3 ${logsLoading ? 'animate-spin' : ''}`} />
              刷新日志
            </button>
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs">
              <thead className="bg-slate-950 text-slate-400 border-b border-slate-800">
                <tr>
                  <th className="px-3.5 py-2.5">时间</th>
                  <th className="px-3.5 py-2.5">手机号</th>
                  <th className="px-3.5 py-2.5">场景</th>
                  <th className="px-3.5 py-2.5">状态</th>
                  <th className="px-3.5 py-2.5">TaskID</th>
                  <th className="px-3.5 py-2.5">剩余点数</th>
                  <th className="px-3.5 py-2.5">回执信息</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-800/70">
                {smsLogs.map((log) => {
                  const isOk =
                    log.status === 'success' ||
                    log.status === 'Success' ||
                    log.status === 'sent' ||
                    log.status === 'ok' ||
                    log.status === 'report_ok' ||
                    log.status === 'received';
                  return (
                    <tr key={log.id}>
                      <td className="px-3.5 py-2.5 text-slate-400 whitespace-nowrap">
                        {log.created_at ? new Date(log.created_at).toLocaleString('zh-CN') : '-'}
                      </td>
                      <td className="px-3.5 py-2.5 font-mono text-slate-200 whitespace-nowrap">
                        {log.phone_masked}
                      </td>
                      <td className="px-3.5 py-2.5 text-slate-300 whitespace-nowrap">
                        {formatSmsScene(log.scene)}
                      </td>
                      <td className="px-3.5 py-2.5 whitespace-nowrap">
                        <span
                          className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                            isOk
                              ? 'bg-emerald-500/15 text-emerald-300'
                              : 'bg-rose-500/15 text-rose-300'
                          }`}
                        >
                          {log.status}
                        </span>
                      </td>
                      <td className="px-3.5 py-2.5 font-mono text-slate-400 whitespace-nowrap">
                        {log.task_id || '-'}
                      </td>
                      <td className="px-3.5 py-2.5 font-mono text-slate-300 whitespace-nowrap">
                        {typeof log.remain_point === 'number' ? log.remain_point : '-'}
                      </td>
                      <td className="px-3.5 py-2.5 text-slate-400 max-w-xs truncate">
                        {log.message || '-'}
                      </td>
                    </tr>
                  );
                })}
                {smsLogs.length === 0 && (
                  <tr>
                    <td colSpan={7} className="px-4 py-6 text-center text-slate-500">
                      暂无短信发送日志，配置网关后可发送测试验证码验证连通性。
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </div>
      </div>

      {/* AI Auto-Translation & Voice-to-Text Configuration Card */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-5">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3.5">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white">
              <Languages className="w-4 h-4 text-violet-400" />
              AI 自动翻译与语音转文字配置
              <span
                className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                  activeTranslateUrl || settings.translate_api_key_configured
                    ? isGeminiConfigured
                      ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                      : 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                    : 'bg-slate-800 text-slate-400'
                }`}
              >
                {activeTranslateUrl || settings.translate_api_key_configured
                  ? isGeminiConfigured
                    ? 'Google Gemini AI 引擎'
                    : '自定义上游 AI 引擎'
                  : '内置零密钥引擎'}
              </span>
            </div>
            <div className="text-xs text-slate-400 mt-1">
              原生支持 Google Gemini（<code className="text-violet-300">generativelanguage.googleapis.com</code> 或自定义中转 Relay）以及 OpenAI / DeepSeek 兼容接口，用于全端消息实时翻译与语音消息转文字；API Key 仅保存在服务端，绝不下发至客户端。
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              onClick={() => {
                setSettings({
                  ...settings,
                  translate_api_url: DEFAULT_GEMINI_API_URL,
                  translate_model: DEFAULT_TRANSLATE_MODEL,
                });
                setUseCustomTranslateModel(false);
              }}
              className="px-2.5 py-1 rounded-lg bg-violet-500/15 hover:bg-violet-500/25 border border-violet-500/30 text-violet-200 text-[11px] font-medium cursor-pointer"
            >
              填入 Gemini 官方默认
            </button>
            <button
              type="button"
              onClick={() => {
                setSettings({
                  ...settings,
                  translate_api_url: '',
                  translate_model: DEFAULT_TRANSLATE_MODEL,
                });
                setUseCustomTranslateModel(false);
              }}
              className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 text-[11px] font-medium cursor-pointer"
            >
              恢复内置零密钥
            </button>
          </div>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div>
            <label htmlFor="translate-api-url" className="block text-xs text-slate-400 mb-1.5">
              接口地址 / 自定义中转 Relay URL
            </label>
            <input
              id="translate-api-url"
              type="text"
              value={settings.translate_api_url || ''}
              onChange={(e) => setSettings({ ...settings, translate_api_url: e.target.value })}
              placeholder={DEFAULT_GEMINI_API_URL}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-violet-500"
            />
            <div className="mt-1 text-[11px] text-slate-500">
              留空使用内置翻译；填写 <code className="text-slate-400">generativelanguage.googleapis.com</code> 或兼容中转地址自动启用大模型翻译与语音转文字。
            </div>
          </div>

          <div>
            <label htmlFor="translate-model-select" className="block text-xs text-slate-400 mb-1.5">
              AI 模型选择（默认 <code className="text-violet-300">{DEFAULT_TRANSLATE_MODEL}</code>）
            </label>
            <select
              id="translate-model-select"
              value={
                useCustomTranslateModel || !isPresetTranslateModel(activeTranslateModel)
                  ? '__custom__'
                  : activeTranslateModel
              }
              onChange={(e) => {
                const val = e.target.value;
                if (val === '__custom__') {
                  setUseCustomTranslateModel(true);
                } else {
                  setUseCustomTranslateModel(false);
                  setSettings({ ...settings, translate_model: val });
                }
              }}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white focus:outline-none focus:border-violet-500"
            >
              {TRANSLATE_MODEL_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
              <option value="__custom__">自定义模型名称…</option>
            </select>
            {(useCustomTranslateModel || !isPresetTranslateModel(activeTranslateModel)) && (
              <input
                type="text"
                value={settings.translate_model || ''}
                onChange={(e) => setSettings({ ...settings, translate_model: e.target.value })}
                placeholder="例如 gemini-flash-lite-latest"
                className="mt-2 w-full px-3 py-1.5 bg-slate-950 border border-slate-700 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-violet-500"
              />
            )}
          </div>

          <div>
            <label
              htmlFor="translate-api-key"
              className="flex items-center justify-between text-xs text-slate-400 mb-1.5"
            >
              <span>API Key（掩码输入·服务端保密）</span>
              {settings.translate_api_key_configured && (
                <span className="text-[11px] text-emerald-400">已安全配置</span>
              )}
            </label>
            <div className="relative">
              <input
                id="translate-api-key"
                type={showTranslateKey ? 'text' : 'password'}
                autoComplete="new-password"
                value={translateApiKeyInput}
                onChange={(e) => setTranslateApiKeyInput(e.target.value)}
                placeholder={
                  settings.translate_api_key_configured
                    ? '已配置（留空保持原密钥不变）'
                    : '请输入 Gemini / 上游 API Key'
                }
                className="w-full pl-3 pr-9 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-violet-500"
              />
              <button
                type="button"
                onClick={() => setShowTranslateKey((prev) => !prev)}
                title={showTranslateKey ? '隐藏密钥' : '显示密钥'}
                aria-label={showTranslateKey ? '隐藏密钥' : '显示密钥'}
                className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-200 cursor-pointer"
              >
                {showTranslateKey ? <EyeOff className="w-3.5 h-3.5" /> : <Eye className="w-3.5 h-3.5" />}
              </button>
            </div>
            <div className="mt-1 text-[11px] text-slate-500">
              密钥经服务端存储后自动脱敏展示，切勿在公开前端暴露明文密钥。
            </div>
          </div>
        </div>

        {/* Save AI Translate Config */}
        <div className="flex flex-wrap items-center gap-3">
          <button
            type="button"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings(
                'translate',
                'AI 自动翻译与语音转文字配置已保存并实时生效！',
              )
            }
            className="px-4 py-2 rounded-xl bg-violet-600 hover:bg-violet-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'translate' ? '保存中…' : '保存 AI 翻译配置'}
          </button>
          {translateSavedMsg && (
            <span className="text-xs text-emerald-400">{translateSavedMsg}</span>
          )}
        </div>

        {/* Live Translation Engine Verification Panel */}
        <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-xs font-semibold text-slate-200">
              实时连通性检测（测试当前配置 / 已保存翻译引擎）
            </span>
            <span className="text-[11px] text-slate-500">
              调用 <code className="text-slate-400">POST /api/v1/admin/translate/test</code>
            </span>
          </div>
          <div className="flex flex-wrap items-center gap-2.5">
            <input
              type="text"
              value={translateTestText}
              onChange={(e) => setTranslateTestText(e.target.value)}
              placeholder={DEFAULT_TRANSLATE_TEST_TEXT}
              className="flex-1 min-w-[240px] px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-xs text-white"
            />
            <select
              value={translateTestLang}
              onChange={(e) => setTranslateTestLang(e.target.value)}
              aria-label="目标翻译语言"
              className="px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-xs text-white"
            >
              <option value="zh-CN">译为简体中文 (zh-CN)</option>
              <option value="en">译为英语 (en)</option>
              <option value="ja">译为日语 (ja)</option>
              <option value="ko">译为韩语 (ko)</option>
            </select>
            <button
              type="button"
              disabled={translateTesting}
              onClick={() => void handleTestTranslateEngine()}
              className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
            >
              <Sparkles className={`w-3.5 h-3.5 ${translateTesting ? 'animate-spin' : ''}`} />
              {translateTesting ? '测试中…' : '测试翻译引擎'}
            </button>
          </div>

          {(translateTestResult || translateTestError) && (
            <div
              className={`p-3.5 rounded-xl border text-xs space-y-1.5 ${
                isTranslateTestFallbackOrWarn
                  ? 'bg-amber-500/10 border-amber-500/35 text-amber-200'
                  : 'bg-emerald-500/10 border-emerald-500/35 text-emerald-200'
              }`}
            >
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-semibold">
                {isTranslateTestFallbackOrWarn ? (
                  <AlertTriangle className="w-4 h-4 text-amber-400 shrink-0" />
                ) : (
                  <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
                )}
                <span>
                  {isTranslateTestFallbackOrWarn
                    ? '检测提示（已降级或上游异常）'
                    : '翻译引擎检测通过'}
                </span>
                {translateEngineLabel && (
                  <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono">
                    引擎: {translateEngineLabel}
                  </span>
                )}
                {translateTestResult?.model && (
                  <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono">
                    模型: {translateTestResult.model}
                  </span>
                )}
                {typeof translateTestResult?.latency_ms === 'number' && (
                  <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono">
                    耗时: {translateTestResult.latency_ms}ms
                  </span>
                )}
              </div>

              {translateOutputText && (
                <div className="pt-1 text-slate-100">
                  <span className="text-slate-400">译文输出：</span>
                  <span className="font-medium">{translateOutputText}</span>
                </div>
              )}

              {translateDetailText && (
                <div className={isTranslateTestFallbackOrWarn ? 'text-amber-300' : 'text-emerald-300/90'}>
                  {translateDetailText}
                </div>
              )}
            </div>
          )}
        </div>
      </div>

      {/* Private Self-Hosted OpenAI-Compatible AI LLM Configuration Card (Round 29 GAP-17 / D7) */}
      <div
        data-testid="policies-private-ai-card"
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-5"
      >
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3.5">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white flex-wrap">
              <Sparkles className="w-4 h-4 text-cyan-400 shrink-0" />
              <span>私服 AI 大模型配置</span>
              <span
                className={`px-2 py-0.5 rounded-full text-[11px] font-medium whitespace-nowrap shrink-0 ${
                  activeAiUrl || settings.ai_api_key_configured
                    ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                    : aiFallbackEnabled
                      ? 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                      : 'bg-slate-800 text-slate-400'
                }`}
              >
                {activeAiUrl || settings.ai_api_key_configured
                  ? '独立 AI 模型已配置'
                  : aiFallbackEnabled
                    ? '留空复用翻译模型'
                    : '未配置模型'}
              </span>
              <span className="px-2 py-0.5 rounded-full text-[11px] font-medium bg-cyan-500/15 text-cyan-300 border border-cyan-500/30 whitespace-nowrap shrink-0">
                限额 {settings.ai_daily_limit ?? DEFAULT_AI_DAILY_LIMIT} 次/天 · {settings.ai_rpm_limit ?? DEFAULT_AI_RPM_LIMIT} 次/分
              </span>
            </div>
            <div className="text-xs text-slate-400 mt-1 leading-relaxed">
              支持私有部署（vLLM / One-API）或标准 OpenAI 兼容接口（<code className="text-cyan-300">/v1/chat/completions</code> 或 <code className="text-cyan-300">/v1</code> 基础地址），用于全端频道长文 AI 摘要与输入框 AI 写作润色；严格遵循单条文本隐私原则，仅在用户主动点击时发送当条目标文本，绝不上传历史聊天记录。需在「功能总控开关」开启 <code className="text-cyan-300">allow_ai_tools</code> 后生效。
            </div>
          </div>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div>
            <label htmlFor="ai-api-url" className="block text-xs text-slate-400 mb-1.5">
              接口地址 Base URL（<code className="text-cyan-300">ai_api_url</code>）
            </label>
            <input
              id="ai-api-url"
              name="ai_api_url"
              data-testid="ai-api-url-input"
              type="text"
              value={settings.ai_api_url || ''}
              onChange={(e) => setSettings({ ...settings, ai_api_url: e.target.value })}
              placeholder="https://api.deepseek.com/v1 或 /v1/chat/completions"
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-cyan-500"
            />
            <div className="mt-1 text-[11px] text-slate-500 leading-relaxed">
              严格 SSRF 校验：仅允许公网 http(s) 地址，服务端自动阻断内网（10.x / 172.16-31.x / 192.168.x）、环回（127.0.0.1 / localhost / ::1）及云元数据地址。
            </div>
          </div>

          <div>
            <label htmlFor="ai-model-select" className="block text-xs text-slate-400 mb-1.5">
              AI 模型名称（<code className="text-cyan-300">ai_model</code>）
            </label>
            <select
              id="ai-model-select"
              name="ai_model"
              data-testid="ai-model-select"
              value={
                useCustomAiModel || !isPresetAIModel(activeAiModel)
                  ? '__custom__'
                  : activeAiModel
              }
              onChange={(e) => {
                const val = e.target.value;
                if (val === '__custom__') {
                  setUseCustomAiModel(true);
                } else {
                  setUseCustomAiModel(false);
                  setSettings({ ...settings, ai_model: val });
                }
              }}
              className="w-full px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white focus:outline-none focus:border-cyan-500"
            >
              {AI_MODEL_OPTIONS.map((opt) => (
                <option key={opt.value || '__empty__'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
              <option value="__custom__">自定义模型名称…</option>
            </select>
            {(useCustomAiModel || !isPresetAIModel(activeAiModel)) && (
              <input
                id="ai-model-custom"
                data-testid="ai-model-custom-input"
                type="text"
                value={settings.ai_model || ''}
                onChange={(e) => setSettings({ ...settings, ai_model: e.target.value })}
                placeholder="例如 deepseek-chat、qwen-plus、gpt-4o-mini"
                className="mt-2 w-full px-3 py-1.5 bg-slate-950 border border-slate-700 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-cyan-500"
              />
            )}
            <div className="mt-1 text-[11px] text-slate-500">
              常用预设：deepseek-chat / qwen-plus / gpt-4o-mini，或选择自定义填写私有模型 ID。
            </div>
          </div>

          <div>
            <label
              htmlFor="ai-api-key"
              className="flex items-center justify-between gap-2 text-xs text-slate-400 mb-1.5"
            >
              <span>API Key（<code className="text-cyan-300">ai_api_key</code> · 服务端保密）</span>
              {aiApiKeyClearPending ? (
                <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/15 text-amber-300 border border-amber-500/35 whitespace-nowrap shrink-0">
                  待保存清除
                </span>
              ) : (
                settings.ai_api_key_configured && (
                  <span
                    data-testid="ai-api-key-configured-badge"
                    className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 whitespace-nowrap shrink-0"
                  >
                    已安全配置
                  </span>
                )
              )}
            </label>
            <div className="relative">
              <input
                id="ai-api-key"
                name="ai_api_key"
                data-testid="ai-api-key-input"
                type={showAiKey ? 'text' : 'password'}
                autoComplete="new-password"
                value={aiApiKeyInput}
                onChange={(e) => {
                  const val = e.target.value;
                  setAiApiKeyInput(val);
                  if (val.trim().length > 0 && aiApiKeyClearPending) {
                    setAiApiKeyClearPending(false);
                  }
                }}
                placeholder={
                  aiApiKeyClearPending
                    ? '已标记清除（点击保存后生效，输入新密钥可取消）'
                    : settings.ai_api_key_configured
                      ? '已配置（留空保持原密钥不变，绝不回传明文）'
                      : '请输入私服 AI 模型 API Key'
                }
                className="w-full pl-3 pr-9 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white font-mono focus:outline-none focus:border-cyan-500"
              />
              <button
                type="button"
                data-testid="ai-api-key-toggle-btn"
                onClick={() => setShowAiKey((prev) => !prev)}
                title={showAiKey ? '隐藏 AI 密钥' : '显示 AI 密钥'}
                aria-label={showAiKey ? '隐藏 AI 密钥' : '显示 AI 密钥'}
                className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-200 cursor-pointer"
              >
                {showAiKey ? <EyeOff className="w-3.5 h-3.5" /> : <Eye className="w-3.5 h-3.5" />}
              </button>
            </div>
            <div className="mt-1.5 flex items-center justify-between gap-2">
              <span className="text-[11px] text-slate-500">
                服务端脱敏保存，绝不回显或暴露至公开接口。
              </span>
              <button
                type="button"
                data-testid="ai-api-key-clear-btn"
                disabled={!settings.ai_api_key_configured && !aiApiKeyClearPending}
                onClick={() => {
                  setAiApiKeyInput('');
                  setAiApiKeyClearPending((prev) => !prev);
                }}
                className={`px-2 py-0.5 rounded-lg text-[11px] font-medium inline-flex items-center gap-1 whitespace-nowrap shrink-0 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed ${
                  aiApiKeyClearPending
                    ? 'bg-amber-500/20 border border-amber-500/40 text-amber-200'
                    : 'bg-rose-500/15 hover:bg-rose-500/25 border border-rose-500/30 text-rose-300'
                }`}
              >
                <Trash2 className="w-3 h-3" />
                {aiApiKeyClearPending ? '取消清除密钥' : '清除已保存密钥'}
              </button>
            </div>
          </div>
        </div>

        {/* Fallback to Translate Config + Anti-Abuse Quotas */}
        <div className="grid grid-cols-1 lg:grid-cols-3 gap-4">
          <label
            htmlFor="ai-fallback-to-translate"
            className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 flex items-start justify-between gap-3 cursor-pointer"
          >
            <div className="space-y-1 min-w-0">
              <div className="text-xs font-semibold text-white flex items-center gap-2 flex-wrap">
                <span>留空时自动复用翻译模型配置</span>
                <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-sky-500/15 text-sky-300 border border-sky-500/30 whitespace-nowrap shrink-0">
                  {aiFallbackEnabled ? '默认开启' : '独立配置'}
                </span>
              </div>
              <code className="text-[10px] text-slate-500 block">ai_fallback_to_translate</code>
              <p className="text-[11px] text-slate-400 leading-relaxed">
                当上方接口地址或密钥留空时，自动复用翻译模型配置；关闭后仅使用本卡片独立配置。
              </p>
            </div>
            <input
              id="ai-fallback-to-translate"
              name="ai_fallback_to_translate"
              data-testid="ai-fallback-to-translate-toggle"
              type="checkbox"
              checked={aiFallbackEnabled}
              onChange={(e) =>
                setSettings({ ...settings, ai_fallback_to_translate: e.target.checked })
              }
              className="mt-1 h-4 w-4 accent-cyan-500 rounded shrink-0 cursor-pointer"
            />
          </label>

          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <label htmlFor="ai-daily-limit" className="text-xs font-semibold text-slate-200">
                单用户每日调用上限（<code className="text-cyan-300">ai_daily_limit</code>）
              </label>
              <span className="text-[11px] text-slate-500 whitespace-nowrap shrink-0">默认 30 次/天</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="ai-daily-limit"
                name="ai_daily_limit"
                data-testid="ai-daily-limit-input"
                type="number"
                min={1}
                max={10000}
                value={aiDailyLimitInput}
                onChange={(e) => setAiDailyLimitInput(e.target.value)}
                onBlur={() => {
                  const clamped = clampPolicyInt(aiDailyLimitInput, DEFAULT_AI_DAILY_LIMIT, 1, 10000);
                  setAiDailyLimitInput(String(clamped));
                  setSettings((prev) => ({ ...prev, ai_daily_limit: clamped }));
                }}
                className="w-24 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">次 / 人 / 天（防刷配额）</span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {[10, 30, 50, 100].map((v) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => {
                    setAiDailyLimitInput(String(v));
                    setSettings({ ...settings, ai_daily_limit: v });
                  }}
                  className={`px-2 py-0.5 rounded-lg text-[11px] border cursor-pointer ${
                    clampPolicyInt(aiDailyLimitInput, DEFAULT_AI_DAILY_LIMIT, 1, 10000) === v
                      ? 'bg-cyan-500/20 border-cyan-500/40 text-cyan-300 font-semibold'
                      : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                  }`}
                >
                  {v}次{v === DEFAULT_AI_DAILY_LIMIT ? '(默认)' : ''}
                </button>
              ))}
            </div>
          </div>

          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/80 space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <label htmlFor="ai-rpm-limit" className="text-xs font-semibold text-slate-200">
                单用户每分钟频控上限（<code className="text-cyan-300">ai_rpm_limit</code>）
              </label>
              <span className="text-[11px] text-slate-500 whitespace-nowrap shrink-0">默认 5 次/分</span>
            </div>
            <div className="flex items-center gap-2">
              <input
                id="ai-rpm-limit"
                name="ai_rpm_limit"
                data-testid="ai-rpm-limit-input"
                type="number"
                min={1}
                max={120}
                value={aiRpmLimitInput}
                onChange={(e) => setAiRpmLimitInput(e.target.value)}
                onBlur={() => {
                  const clamped = clampPolicyInt(aiRpmLimitInput, DEFAULT_AI_RPM_LIMIT, 1, 120);
                  setAiRpmLimitInput(String(clamped));
                  setSettings((prev) => ({ ...prev, ai_rpm_limit: clamped }));
                }}
                className="w-24 px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white"
              />
              <span className="text-xs text-slate-400">次 / 人 / 分（突发限流）</span>
            </div>
            <div className="flex flex-wrap gap-1.5">
              {[3, 5, 10, 20].map((v) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => {
                    setAiRpmLimitInput(String(v));
                    setSettings({ ...settings, ai_rpm_limit: v });
                  }}
                  className={`px-2 py-0.5 rounded-lg text-[11px] border cursor-pointer ${
                    clampPolicyInt(aiRpmLimitInput, DEFAULT_AI_RPM_LIMIT, 1, 120) === v
                      ? 'bg-cyan-500/20 border-cyan-500/40 text-cyan-300 font-semibold'
                      : 'bg-slate-900 border-slate-800 text-slate-300 hover:bg-slate-800'
                  }`}
                >
                  {v}次/分{v === DEFAULT_AI_RPM_LIMIT ? '(默认)' : ''}
                </button>
              ))}
            </div>
          </div>
        </div>

        {/* Save Private AI Config & One-Click Connectivity Test */}
        <div className="flex flex-wrap items-center gap-3">
          <button
            type="button"
            data-testid="policies-save-ai-btn"
            disabled={!settingsLoaded || savingSection !== null}
            onClick={() =>
              void persistSettings(
                'ai',
                '私服 AI 大模型配置与防刷配额已保存并实时生效！',
              )
            }
            className="px-4 py-2 rounded-xl bg-cyan-600 hover:bg-cyan-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Save className="w-4 h-4" />
            {savingSection === 'ai' ? '保存中…' : '保存私服 AI 配置'}
          </button>

          <button
            type="button"
            data-testid="policies-test-ai-btn"
            disabled={aiTesting}
            onClick={() => void handleTestAIEngine()}
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <Sparkles className={`w-4 h-4 ${aiTesting ? 'animate-spin' : ''}`} />
            {aiTesting ? '检测中…' : '一键连通性测试'}
          </button>

          <span className="text-[11px] text-slate-500">
            调用 <code className="text-slate-400">POST /api/v1/admin/ai/test</code>（同源密钥保护 · 绝不回显密钥）
          </span>

          {aiSavedMsg && <span className="text-xs text-emerald-400">{aiSavedMsg}</span>}
        </div>

        {(aiTestResult || aiTestError) && (
          <div
            data-testid="policies-ai-test-result"
            className={`p-3.5 rounded-xl border text-xs space-y-1.5 ${
              isAiTestWarnOrErr
                ? 'bg-amber-500/10 border-amber-500/35 text-amber-200'
                : 'bg-emerald-500/10 border-emerald-500/35 text-emerald-200'
            }`}
          >
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-semibold">
              {isAiTestWarnOrErr ? (
                <AlertTriangle className="w-4 h-4 text-amber-400 shrink-0" />
              ) : (
                <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
              )}
              <span>{isAiTestWarnOrErr ? '私服 AI 连通性测试未通过' : '私服 AI 连通性测试通过'}</span>
              {aiEngineLabel && (
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono whitespace-nowrap shrink-0">
                  引擎: {aiEngineLabel}
                </span>
              )}
              {aiTestResult?.model && (
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono whitespace-nowrap shrink-0">
                  模型: {aiTestResult.model}
                </span>
              )}
              {(aiTestResult?.fallback_used || aiTestResult?.fallback_to_translate || aiTestResult?.fallback) && (
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-sky-500/20 text-sky-200 whitespace-nowrap shrink-0">
                  复用翻译配置
                </span>
              )}
              {typeof aiTestResult?.latency_ms === 'number' && (
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-black/25 font-mono whitespace-nowrap shrink-0">
                  耗时: {aiTestResult.latency_ms}ms
                </span>
              )}
            </div>

            {aiOutputText && (
              <div className="pt-1 text-slate-100">
                <span className="text-slate-400">模型响应：</span>
                <span className="font-medium">{aiOutputText}</span>
              </div>
            )}

            {aiDetailText && (
              <div className={isAiTestWarnOrErr ? 'text-amber-300' : 'text-emerald-300/90'}>
                {aiDetailText}
              </div>
            )}
          </div>
        )}
      </div>

      {/* Admin-only Invite Codes */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white">
              <Ticket className="w-4 h-4 text-sky-400" />
              管理员专属邀请码管理（仅管理员拥有，普通用户无邀请码）
            </div>
            <div className="text-xs text-slate-400 mt-0.5">
              普通用户凭指定管理员的邀请码注册后，系统会自动双向添加该管理员为好友并立即发送打招呼消息。
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <select
              value={ownerUid}
              onChange={(e) => setOwnerUid(e.target.value)}
              className="px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            >
              {admins.map((a) => (
                <option key={a.uid} value={a.uid}>
                  归属管理员：{a.nickname || a.username} (@{a.username})
                </option>
              ))}
            </select>
            <input
              type="text"
              value={customCode}
              onChange={(e) => setCustomCode(e.target.value)}
              placeholder="留空随机6位数字"
              className="w-36 px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            />
            <input
              type="number"
              min={1}
              max={999999}
              value={maxUses}
              onChange={(e) => setMaxUses(Number(e.target.value))}
              title="最大使用次数"
              className="w-24 px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-lg text-xs text-white"
            />
            <button
              type="button"
              disabled={creatingInvite}
              onClick={() => void genInvite()}
              className="px-3.5 py-1.5 rounded-lg bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
            >
              <Plus className="w-3.5 h-3.5" />
              {creatingInvite ? '生成中…' : '生成管理员邀请码'}
            </button>
          </div>
        </div>
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-3">
          {invites.map((inv) => (
            <div
              key={inv.code}
              className="p-3.5 rounded-xl bg-slate-950 border border-slate-800 flex items-center justify-between gap-2"
            >
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="font-mono text-base font-bold text-emerald-400 tracking-wider">
                    {inv.code}
                  </span>
                  <button
                    onClick={() => void copyCode(inv.code)}
                    title="复制邀请码"
                    className="p-1 rounded bg-slate-800 hover:bg-slate-700 text-slate-300 cursor-pointer"
                  >
                    {copiedCode === inv.code ? (
                      <Check className="w-3 h-3 text-emerald-400" />
                    ) : (
                      <Copy className="w-3 h-3" />
                    )}
                  </button>
                </div>
                <div className="text-xs text-sky-300 mt-0.5 truncate">
                  归属管理员：{inv.owner_nickname || inv.owner_username || inv.created_by}
                </div>
                <div className="text-xs text-slate-500">
                  已邀请 {inv.used_count} / {inv.max_uses >= 999999 ? '不限' : inv.max_uses}
                </div>
              </div>
              <button
                onClick={async () => {
                  setSaveErr('');
                  try {
                    await client.toggleInvite(inv.code, !inv.enabled);
                    await load();
                  } catch (err) {
                    setSaveErr(err instanceof Error ? err.message : '切换邀请码状态失败');
                  }
                }}
                className={`px-2.5 py-1 rounded-lg text-xs font-medium cursor-pointer shrink-0 ${
                  inv.enabled
                    ? 'bg-emerald-500/15 text-emerald-300'
                    : 'bg-rose-500/15 text-rose-300'
                }`}
              >
                {inv.enabled ? '生效中' : '已停用'}
              </button>
            </div>
          ))}
        </div>
      </div>

      {/* Login Page Animated Logo (.tgs Cloud Hot-Swap) */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-start gap-3">
            <div className="w-10 h-10 rounded-xl bg-indigo-500/15 border border-indigo-500/30 flex items-center justify-center shrink-0">
              <Sparkles className="w-5 h-5 text-indigo-400" />
            </div>
            <div>
              <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                <span>登录页动态 Logo（.tgs 热换肤）</span>
                <span
                  className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                    settings.login_logo_tgs_url
                      ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                      : 'bg-slate-800 text-slate-300'
                  }`}
                >
                  {settings.login_logo_tgs_url ? '云端自定义动效生效中' : '内置「凌空掠影」默认动效'}
                </span>
              </div>
              <p className="text-xs text-slate-400 mt-0.5 leading-relaxed">
                支持上传 512×512 标准 Lottie 动态贴纸文件（.tgs，≤ 1 MB）进行全端登录页品牌动效云端热替换，无需重新发版。
              </p>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <input
              ref={loginLogoInputRef}
              type="file"
              accept=".tgs,application/x-tgsticker"
              onChange={handleUploadLoginLogo}
              className="hidden"
            />
            <button
              type="button"
              disabled={loginLogoBusy}
              onClick={() => loginLogoInputRef.current?.click()}
              className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
            >
              <Upload className="w-3.5 h-3.5" />
              {loginLogoBusy ? '处理中...' : '上传新 .tgs 动态 Logo'}
            </button>
            <button
              type="button"
              data-testid="reset-login-logo-btn"
              disabled={loginLogoBusy || !settings.login_logo_tgs_url}
              onClick={() => setResetLogoConfirmOpen(true)}
              className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              <RefreshCw className="w-3.5 h-3.5" />
              恢复内置「凌空掠影」默认
            </button>
          </div>
        </div>

        <div className="p-3.5 rounded-xl bg-slate-950/80 border border-slate-800 flex flex-wrap items-center justify-between gap-3 text-xs">
          <div className="flex items-center gap-3 min-w-0">
            <img
              src="./logo.png"
              alt="发电报"
              className="w-11 h-11 rounded-xl object-cover ring-1 ring-white/15 shrink-0"
            />
            <div className="min-w-0">
              <div className="text-slate-200 font-medium">
                {settings.login_logo_tgs_url ? '当前云端动效资源' : '当前使用：内置 Style 3「凌空掠影 · 纸翼巡航」'}
              </div>
              <div className="text-slate-500 font-mono truncate mt-0.5">
                {settings.login_logo_tgs_url || './fdb-logo.tgs（60fps 矢量巡航动效 · 全端离线内置）'}
              </div>
            </div>
          </div>
          {settings.login_logo_tgs_url && (
            <AuthorizedDownloadButton
              client={client}
              url={settings.login_logo_tgs_url}
              fileName="login-logo.tgs"
              label="下载当前 .tgs"
              onError={(msg) => setLoginLogoErr(msg)}
            />
          )}
        </div>

        {loginLogoMsg && (
          <div className="px-3 py-2 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-xs text-emerald-300 flex items-center gap-1.5">
            <CheckCircle2 className="w-3.5 h-3.5 shrink-0" />
            <span>{loginLogoMsg}</span>
          </div>
        )}
        {loginLogoErr && (
          <div className="px-3 py-2 rounded-xl bg-rose-500/15 border border-rose-500/30 text-xs text-rose-300 flex items-center gap-1.5">
            <AlertCircle className="w-3.5 h-3.5 shrink-0" />
            <span>{loginLogoErr}</span>
          </div>
        )}

        <ConfirmActionModal
          open={resetLogoConfirmOpen}
          testId="reset-login-logo-confirm-modal"
          title="确认恢复内置默认动态 Logo"
          danger={true}
          loading={loginLogoBusy}
          confirmText="确认恢复默认"
          description="确定要清除当前云端自定义 .tgs 动态 Logo，并恢复为内置「凌空掠影」默认动态 Logo 吗？"
          impactSummary="影响范围：全站所有客户端（Web / Windows / Android / iOS）登录页刷新后将同步切回内置默认动效"
          onConfirm={confirmResetLoginLogo}
          onCancel={() => !loginLogoBusy && setResetLogoConfirmOpen(false)}
        />
      </div>

      {/* Media Acceleration & Multi-Domain CDN + Aliyun OSS Card */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-5">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3.5">
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-white">
              <Globe className="w-4 h-4 text-cyan-400" />
              <span>媒体加速与多域名 CDN</span>
              {ossStatus && (
                <span
                  className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                    ossStatus.oss_enabled
                      ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                      : 'bg-slate-800 text-slate-400'
                  }`}
                >
                  {ossStatus.oss_enabled ? '阿里云 OSS 已接入' : 'OSS 未配置（本地直出）'}
                </span>
              )}
            </div>
            <p className="text-xs text-slate-400 mt-1">
              配置有序多域名媒体 CDN（首行为主域名，其余按序作为客户端 60 秒熔断故障切换备选），并监控阿里云 OSS 同步与一键补传。
            </p>
          </div>
          <button
            type="button"
            disabled={ossLoading}
            onClick={() => void loadOssStatus()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${ossLoading ? 'animate-spin' : ''}`} />
            刷新 OSS 状态
          </button>
        </div>

        {/* Ordered multi-CDN editor + Direct OSS toggle */}
        <div className="grid grid-cols-1 lg:grid-cols-2 gap-5">
          <div className="space-y-3">
            <div className="flex items-center justify-between">
              <label htmlFor="media-cdn-urls-input" className="text-xs font-semibold text-slate-200">
                媒体 CDN 域名列表（每行一个，按优先级从上到下排序）
              </label>
              <span className="text-[11px] text-slate-500">
                已解析 {parseCdnUrlsText(mediaCdnUrlsText).length} 个有效域名
              </span>
            </div>
            <textarea
              id="media-cdn-urls-input"
              rows={4}
              value={mediaCdnUrlsText}
              onChange={(e) => setMediaCdnUrlsText(e.target.value)}
              placeholder={'https://cdn1.aiwl2027.com\nhttps://cdn2.aiwl2027.com'}
              className="w-full px-3.5 py-2.5 bg-slate-950 border border-slate-700 rounded-xl text-xs font-mono text-slate-100 placeholder-slate-600 focus:outline-none focus:border-cyan-500"
            />

            <label className="flex items-start gap-2.5 p-3 rounded-xl bg-slate-950/70 border border-slate-800 cursor-pointer select-none">
              <input
                type="checkbox"
                checked={Boolean(settings.media_cdn_direct_oss_enabled)}
                onChange={(e) =>
                  setSettings({
                    ...settings,
                    media_cdn_direct_oss_enabled: e.target.checked,
                  })
                }
                className="mt-0.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
              />
              <div>
                <div className="text-xs font-semibold text-slate-200">
                  启用阿里云 OSS 直出（media_cdn_direct_oss_enabled）
                </div>
                <div className="text-[11px] text-slate-400 mt-0.5">
                  开启后，已同步至 OSS 的媒体优先通过国内 CDN 回源 OSS Bucket 分发，减轻源站带宽压力。
                </div>
              </div>
            </label>

            <label className="flex items-start gap-2.5 p-3 rounded-xl bg-slate-950/70 border border-slate-800 cursor-pointer select-none">
              <input
                type="checkbox"
                checked={settings.direct_oss_upload_enabled !== false}
                onChange={(e) =>
                  setSettings({
                    ...settings,
                    direct_oss_upload_enabled: e.target.checked,
                  })
                }
                className="mt-0.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
              />
              <div>
                <div className="text-xs font-semibold text-slate-200">
                  大文件直传 OSS / 分片加速上传（direct_oss_upload_enabled）
                </div>
                <div className="text-[11px] text-slate-400 mt-0.5">
                  默认开启。四端上传 ≥ 2 MB 视频与大文件时启用 4 并发 × 4 MB 阿里云 OSS V4 预签名直传、同账号 SHA-256 零字节秒传及 ESA HTTP/3 分片自动兜底。
                </div>
              </div>
            </label>

            <div className="space-y-1.5">
              <label htmlFor="oss-upload-endpoint-input" className="text-xs font-semibold text-slate-200 block">
                阿里云 OSS 上传加速端点（可选）
              </label>
              <input
                id="oss-upload-endpoint-input"
                type="url"
                value={settings.oss_upload_endpoint || ''}
                onChange={(e) =>
                  setSettings({
                    ...settings,
                    oss_upload_endpoint: e.target.value,
                  })
                }
                placeholder="https://oss-accelerate.aliyuncs.com"
                className="w-full px-3.5 py-2 bg-slate-950 border border-slate-700 rounded-xl text-xs font-mono text-slate-100 placeholder-slate-600 focus:outline-none focus:border-cyan-500"
              />
              <p className="text-[11px] text-slate-400 leading-relaxed">
                留空默认走香港 OSS；在阿里云控制台开启存储桶传输加速后填入{' '}
                <code className="text-cyan-300 font-mono">https://oss-accelerate.aliyuncs.com</code> 并配置{' '}
                <code className="text-slate-300 font-mono">PUT/HEAD + Expose ETag</code> CORS 即可无需发版全端热切传输加速。
              </p>
            </div>

            <div className="flex flex-wrap items-center gap-3">
              <button
                type="button"
                disabled={!settingsLoaded || savingSection !== null}
                onClick={() =>
                  void persistSettings(
                    'media_cdn',
                    '多域名媒体 CDN 与 OSS 策略已保存，将实时下发至各端！',
                  )
                }
                className="px-4 py-2 rounded-xl bg-cyan-600 hover:bg-cyan-500 text-white text-sm font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
              >
                <Save className="w-4 h-4" />
                {savingSection === 'media_cdn' ? '保存中…' : '保存媒体 CDN 配置'}
              </button>
              {parseCdnUrlsText(mediaCdnUrlsText).length > 0 && (
                <button
                  type="button"
                  onClick={() => void probeAllCdnDomains()}
                  className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer"
                >
                  <Activity className="w-3.5 h-3.5 text-cyan-400" />
                  一键检测全部域名
                </button>
              )}
              {mediaCdnSavedMsg && (
                <span className="text-xs text-emerald-400">{mediaCdnSavedMsg}</span>
              )}
            </div>
          </div>

          {/* Aliyun OSS Sync Monitor & Retry Panel */}
          <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800/90 space-y-3.5">
            <div className="flex items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-xs font-semibold text-slate-200">
                <HardDrive className="w-4 h-4 text-emerald-400" />
                <span>阿里云 OSS 对象存储同步状态</span>
              </div>
              {ossStatus?.bucket && (
                <span className="text-[11px] font-mono text-slate-400 truncate max-w-[220px]">
                  {ossStatus.bucket}
                  {ossStatus.region ? ` · ${ossStatus.region}` : ''}
                </span>
              )}
            </div>

            {ossStatus ? (
              <>
                <div className="grid grid-cols-3 gap-2.5 text-center">
                  <div className="p-2.5 rounded-xl bg-slate-900 border border-slate-800">
                    <div className="text-[11px] text-slate-400">媒体总数</div>
                    <div className="text-lg font-bold font-mono text-white mt-0.5">
                      {ossStatus.total_media}
                    </div>
                  </div>
                  <div className="p-2.5 rounded-xl bg-slate-900 border border-emerald-500/20">
                    <div className="text-[11px] text-emerald-300/80">已同步 OSS</div>
                    <div className="text-lg font-bold font-mono text-emerald-400 mt-0.5">
                      {ossStatus.synced_media}
                    </div>
                  </div>
                  <div className="p-2.5 rounded-xl bg-slate-900 border border-amber-500/20">
                    <div className="text-[11px] text-amber-300/80">待补传 (unsynced)</div>
                    <div className="text-lg font-bold font-mono text-amber-400 mt-0.5">
                      {ossStatus.unsynced_media}
                    </div>
                  </div>
                </div>
                <div className="text-[11px] text-slate-400 space-y-1">
                  <div>
                    Bucket / Region：
                    <span className="font-mono text-slate-300 ml-1">
                      {ossStatus.oss_enabled
                        ? `${ossStatus.bucket || '-'} / ${ossStatus.region || '-'}${ossStatus.prefix ? ` (prefix: ${ossStatus.prefix})` : ''}`
                        : '未启用 OSS（需配置 OSS_ENDPOINT / OSS_BUCKET 等环境变量）'}
                    </span>
                  </div>
                  {ossStatus.media_cdn_base_url && (
                    <div>
                      当前主媒体域：
                      <span className="font-mono text-cyan-300 ml-1">{ossStatus.media_cdn_base_url}</span>
                    </div>
                  )}
                  <div>
                    大文件直传上传：
                    <span className="font-mono text-slate-300 ml-1">
                      {(ossStatus.direct_oss_upload_enabled ?? settings.direct_oss_upload_enabled) !== false
                        ? `已开启${(ossStatus.oss_upload_endpoint || settings.oss_upload_endpoint) ? ` · 传输加速 (${ossStatus.oss_upload_endpoint || settings.oss_upload_endpoint})` : ' · 默认香港 OSS + ESA HTTP/3 自动兜底'}`
                        : '已关闭（回退常规单通道上传）'}
                    </span>
                  </div>
                </div>
              </>
            ) : (
              <div className="text-xs text-slate-500 py-4 text-center">
                {ossLoading ? '正在加载阿里云 OSS 同步状态…' : '暂无 OSS 状态数据，请点击右上角刷新'}
              </div>
            )}

            <div className="flex flex-wrap items-center gap-2.5 pt-1">
              <button
                type="button"
                disabled={ossRetrying || !ossStatus?.oss_enabled}
                onClick={() => void handleRetryOssSync()}
                className="px-3.5 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
              >
                <Upload className={`w-3.5 h-3.5 ${ossRetrying ? 'animate-pulse' : ''}`} />
                {ossRetrying ? '正在补传至 OSS…' : '立即补传未同步媒体至阿里云 OSS'}
              </button>
            </div>

            {ossRetryMsg && (
              <div className="px-3 py-2 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-xs text-emerald-300 flex items-center gap-1.5">
                <CheckCircle2 className="w-3.5 h-3.5 shrink-0" />
                <span>{ossRetryMsg}</span>
              </div>
            )}
            {ossError && (
              <div className="px-3 py-2 rounded-xl bg-rose-500/15 border border-rose-500/30 text-xs text-rose-300 flex items-center gap-1.5">
                <AlertCircle className="w-3.5 h-3.5 shrink-0" />
                <span>{ossError}</span>
              </div>
            )}
          </div>
        </div>

        {/* Per-CDN domain health & CORS test list */}
        {parseCdnUrlsText(mediaCdnUrlsText).length > 0 && (
          <div className="space-y-2">
            <div className="text-xs font-semibold text-slate-300">
              域名健康与 CORS 连通性测试（探测 <span className="font-mono text-cyan-300">/api/v1/health</span>）
            </div>
            <div className="space-y-2">
              {parseCdnUrlsText(mediaCdnUrlsText).map((domain, idx) => {
                const probe = cdnProbeResults[domain];
                return (
                  <div
                    key={domain}
                    className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 rounded-xl bg-slate-950/75 border border-slate-800/90 text-xs"
                  >
                    <div className="flex items-center gap-2 min-w-0">
                      <span className="px-1.5 py-0.5 rounded bg-slate-800 text-[10px] font-mono text-slate-300 shrink-0">
                        #{idx + 1} {idx === 0 ? '主' : '备'}
                      </span>
                      <span className="font-mono text-slate-100 truncate">{domain}</span>
                    </div>
                    <div className="flex items-center gap-2.5">
                      {probe && !probe.checking && (
                        <span
                          className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                            probe.ok && probe.corsOk
                              ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                              : 'bg-rose-500/15 text-rose-300 border border-rose-500/30'
                          }`}
                        >
                          {probe.ok && probe.corsOk
                            ? `健康 · ${probe.latencyMs}ms · CORS OK (HTTP ${probe.status})`
                            : `${probe.error || '异常'}${probe.latencyMs ? ` (${probe.latencyMs}ms)` : ''}`}
                        </span>
                      )}
                      <button
                        type="button"
                        disabled={Boolean(probe?.checking)}
                        onClick={() => void probeCdnDomain(domain)}
                        className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
                      >
                        <Activity className={`w-3 h-3 ${probe?.checking ? 'animate-spin text-cyan-400' : 'text-cyan-400'}`} />
                        {probe?.checking ? '检测中…' : '测速 / CORS'}
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

type StickerFileFormat = 'tgs' | 'webp' | 'png' | 'webm' | 'gif';

interface DraftStickerItem {
  localKey: string;
  id: string;
  emoji: string;
  file_id?: string;
  url: string;
  format: StickerFileFormat;
  file_name?: string;
  size_bytes?: number;
  previewUrl?: string;
  isObjectUrl?: boolean;
}

const SUPPORTED_STICKER_FORMATS: StickerFileFormat[] = ['tgs', 'webp', 'png', 'webm', 'gif'];
const DEFAULT_DRAFT_EMOJIS = ['🎉', '🔥', '❤️', '😂', '👍', '✨', '🥳', '😎', '🤩', '🚀', '💯', '👏'];

function detectStickerFileFormat(nameOrUrl: string, mimeType = ''): StickerFileFormat | null {
  const cleanPath = (nameOrUrl || '').split('?')[0].split('#')[0].trim().toLowerCase();
  const mime = (mimeType || '').trim().toLowerCase();
  if (cleanPath.endsWith('.tgs') || mime.includes('tgsticker') || mime.includes('lottie')) return 'tgs';
  if (cleanPath.endsWith('.webp') || mime === 'image/webp') return 'webp';
  if (cleanPath.endsWith('.png') || mime === 'image/png') return 'png';
  if (cleanPath.endsWith('.webm') || mime === 'video/webm') return 'webm';
  if (cleanPath.endsWith('.gif') || mime === 'image/gif') return 'gif';
  return null;
}

function formatBytesShort(bytes?: number): string {
  if (!bytes || bytes <= 0) return '';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

function StickerItemPreview({
  item,
  client,
  sizeClass = 'w-12 h-12',
}: {
  item: { format?: string; emoji?: string; url?: string; media_url?: string; previewUrl?: string };
  client: AdminApiClient;
  sizeClass?: string;
}) {
  const rawUrl = item.previewUrl || item.url || item.media_url || '';
  const fmt =
    (SUPPORTED_STICKER_FORMATS.includes((item.format || '').toLowerCase() as StickerFileFormat)
      ? ((item.format || '').toLowerCase() as StickerFileFormat)
      : detectStickerFileFormat(rawUrl)) || 'webp';

  if (fmt === 'tgs') {
    return (
      <div
        className={`${sizeClass} rounded-xl bg-gradient-to-br from-amber-500/20 via-slate-900 to-indigo-500/20 border border-amber-500/30 flex flex-col items-center justify-center shrink-0`}
        title="Lottie .tgs 矢量动效贴纸"
      >
        <span className="text-lg leading-none">{item.emoji || '✨'}</span>
        <span className="text-[9px] font-mono font-bold text-amber-300 mt-0.5">TGS</span>
      </div>
    );
  }
  const fallbackEmoji = (
    <div
      className={`${sizeClass} rounded-xl bg-slate-950 border border-slate-800 flex items-center justify-center text-lg shrink-0`}
    >
      {item.emoji || '✨'}
    </div>
  );
  if (fmt === 'webm' && rawUrl) {
    return (
      <div
        className={`${sizeClass} rounded-xl bg-slate-950 border border-sky-500/30 overflow-hidden flex items-center justify-center shrink-0 relative`}
      >
        <AuthorizedMedia
          client={client}
          src={rawUrl}
          kind="video"
          videoControls={false}
          autoPlay={true}
          loop={true}
          muted={true}
          playsInline={true}
          className="w-full h-full object-contain"
          containerClassName="w-full h-full"
          fallback={fallbackEmoji}
        />
      </div>
    );
  }
  if (rawUrl) {
    return (
      <div
        className={`${sizeClass} rounded-xl bg-slate-950 border border-slate-800 overflow-hidden flex items-center justify-center shrink-0`}
      >
        <AuthorizedMedia
          client={client}
          src={rawUrl}
          kind="image"
          alt={item.emoji || 'sticker'}
          className="w-full h-full object-contain"
          fallback={fallbackEmoji}
        />
      </div>
    );
  }
  return fallbackEmoji;
}

export function StickersPage({ client }: { client: AdminApiClient }) {
  const [packs, setPacks] = useState<StickerPack[]>([]);
  const [loading, setLoading] = useState(false);

  // Pack metadata form state
  const [title, setTitle] = useState('');
  const [shortName, setShortName] = useState('');
  const [isCustomEmoji, setIsCustomEmoji] = useState(false);

  // Input mode tab: primary drag-and-drop multi-upload vs secondary manual URL
  const [inputMode, setInputMode] = useState<'upload' | 'url'>('upload');
  const [isDragging, setIsDragging] = useState(false);
  const [uploadingStatus, setUploadingStatus] = useState('');
  const [draftItems, setDraftItems] = useState<DraftStickerItem[]>([]);

  // Secondary manual URL inputs
  const [manualEmoji, setManualEmoji] = useState('🎉');
  const [manualFormat, setManualFormat] = useState<'auto' | StickerFileFormat>('auto');
  const [manualUrl, setManualUrl] = useState('');

  // Feedback & mutation states
  const [submitting, setSubmitting] = useState(false);
  const [deletingPackId, setDeletingPackId] = useState<string | null>(null);
  const [deletePackTarget, setDeletePackTarget] = useState<StickerPack | null>(null);
  const [errorMsg, setErrorMsg] = useState('');
  const [successMsg, setSuccessMsg] = useState('');

  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const objectUrlsRef = useRef<Set<string>>(new Set());
  const successTimerRef = useRef<number | null>(null);

  const showSuccessMsg = (text: string, ms = 4000) => {
    if (successTimerRef.current !== null) {
      window.clearTimeout(successTimerRef.current);
    }
    setSuccessMsg(text);
    successTimerRef.current = window.setTimeout(() => {
      setSuccessMsg('');
      successTimerRef.current = null;
    }, ms);
  };

  const revokeObjectUrl = (url?: string) => {
    if (url && objectUrlsRef.current.has(url)) {
      URL.revokeObjectURL(url);
      objectUrlsRef.current.delete(url);
    }
  };

  useEffect(() => {
    return () => {
      if (successTimerRef.current !== null) {
        window.clearTimeout(successTimerRef.current);
      }
      objectUrlsRef.current.forEach((u) => URL.revokeObjectURL(u));
      objectUrlsRef.current.clear();
    };
  }, []);

  const reqSeqRef = useRef(0);

  const load = async () => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    try {
      const res = await client.listStickers();
      if (seq !== reqSeqRef.current) return;
      setPacks(res.packs || []);
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载贴纸包列表失败');
    } finally {
      if (seq !== reqSeqRef.current) return;
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [client]);

  const handleUploadFiles = async (fileList: FileList | File[]) => {
    const files = Array.from(fileList || []);
    if (files.length === 0) return;

    setErrorMsg('');
    setSuccessMsg('');
    const failedNames: string[] = [];
    const uploadedItems: DraftStickerItem[] = [];
    const baseOffset = draftItems.length;

    for (let i = 0; i < files.length; i += 1) {
      const file = files[i];
      const detectedFmt = detectStickerFileFormat(file.name, file.type);
      if (!detectedFmt) {
        failedNames.push(`${file.name}（不支持的格式，仅支持 .tgs/.webp/.png/.webm/.gif）`);
        continue;
      }
      setUploadingStatus(`正在上传第 ${i + 1} / ${files.length} 个文件：${file.name}`);
      try {
        const uploaded = await client.uploadMedia(file, 'sticker');
        const resolvedUrl = uploaded.url || `/api/v1/media/${encodeURIComponent(uploaded.file_id)}`;
        let previewUrl: string | undefined;
        let isObjectUrl = false;
        if (detectedFmt !== 'tgs') {
          previewUrl = URL.createObjectURL(file);
          objectUrlsRef.current.add(previewUrl);
          isObjectUrl = true;
        }
        const defaultEmoji =
          DEFAULT_DRAFT_EMOJIS[(baseOffset + uploadedItems.length) % DEFAULT_DRAFT_EMOJIS.length];
        uploadedItems.push({
          localKey: `up_${Date.now()}_${i}_${Math.random().toString(36).slice(2, 7)}`,
          id: uploaded.file_id || `st_${Date.now()}_${i}`,
          emoji: defaultEmoji,
          file_id: uploaded.file_id,
          url: resolvedUrl,
          format: detectedFmt,
          file_name: uploaded.file_name || file.name,
          size_bytes: uploaded.size_bytes || file.size,
          previewUrl,
          isObjectUrl,
        });
      } catch (err) {
        failedNames.push(
          `${file.name}（${err instanceof Error ? err.message : '上传失败'}）`,
        );
      }
    }

    setUploadingStatus('');
    if (uploadedItems.length > 0) {
      setDraftItems((prev) => [...prev, ...uploadedItems]);
    }
    if (failedNames.length > 0) {
      setErrorMsg(`部分文件上传失败：${failedNames.join('；')}`);
    }
  };

  const handleDrop = (e: React.DragEvent<HTMLDivElement>) => {
    e.preventDefault();
    e.stopPropagation();
    setIsDragging(false);
    if (uploadingStatus) return;
    if (e.dataTransfer.files && e.dataTransfer.files.length > 0) {
      void handleUploadFiles(e.dataTransfer.files);
    }
  };

  const handleAddManualUrl = () => {
    setErrorMsg('');
    const trimmedUrl = manualUrl.trim();
    if (!trimmedUrl) {
      setErrorMsg('请输入贴纸资源 URL');
      return;
    }
    const detected =
      manualFormat === 'auto'
        ? detectStickerFileFormat(trimmedUrl) || 'webp'
        : manualFormat;
    const fileNameFromUrl = trimmedUrl.split('?')[0].split('/').pop() || `sticker.${detected}`;
    const nextItem: DraftStickerItem = {
      localKey: `url_${Date.now()}_${Math.random().toString(36).slice(2, 7)}`,
      id: `st_${Date.now()}_${draftItems.length + 1}`,
      emoji: manualEmoji.trim() || '✨',
      url: trimmedUrl,
      format: detected,
      file_name: fileNameFromUrl,
    };
    setDraftItems((prev) => [...prev, nextItem]);
    setManualUrl('');
  };

  const updateDraftEmoji = (localKey: string, nextEmoji: string) => {
    setDraftItems((prev) =>
      prev.map((it) => (it.localKey === localKey ? { ...it, emoji: nextEmoji } : it)),
    );
  };

  const removeDraftItem = (localKey: string) => {
    setDraftItems((prev) => {
      const target = prev.find((it) => it.localKey === localKey);
      if (target?.isObjectUrl) revokeObjectUrl(target.previewUrl);
      return prev.filter((it) => it.localKey !== localKey);
    });
  };

  const clearDraftItems = () => {
    draftItems.forEach((it) => {
      if (it.isObjectUrl) revokeObjectUrl(it.previewUrl);
    });
    setDraftItems([]);
  };

  const handlePublishPack = async (e: React.FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    setSuccessMsg('');

    const cleanTitle = title.trim();
    if (!cleanTitle) {
      setErrorMsg('请输入贴纸包标题（例如：团队专属动效包）');
      return;
    }
    if (draftItems.length === 0) {
      setErrorMsg('请先拖拽上传至少 1 枚贴纸文件，或通过手动 URL 添加贴纸');
      return;
    }

    const cleanName = shortName
      .trim()
      .toLowerCase()
      .replace(/[^a-z0-9_]+/g, '_')
      .replace(/^_+|_+$/g, '');

    setSubmitting(true);
    try {
      await client.upsertStickerPack({
        name: cleanName || undefined,
        short_name: cleanName || undefined,
        title: cleanTitle,
        is_public: true,
        is_custom_emoji: isCustomEmoji,
        items: draftItems.map((it) => ({
          id: it.id,
          emoji: it.emoji.trim() || '✨',
          file_id: it.file_id || undefined,
          url: it.url,
          media_url: it.url,
          format: it.format,
          file_name: it.file_name || undefined,
        })),
      });
      clearDraftItems();
      setTitle('');
      setShortName('');
      setIsCustomEmoji(false);
      showSuccessMsg(`贴纸包「${cleanTitle}」已发布成功，并向全站客户端同步！`, 4000);
      await load();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '发布贴纸包失败');
    } finally {
      setSubmitting(false);
    }
  };

  const handleDeletePack = (pack: StickerPack) => {
    if (pack.is_builtin) return;
    setDeletePackTarget(pack);
  };

  const confirmDeletePack = async () => {
    if (!deletePackTarget || deletePackTarget.is_builtin) return;
    const pack = deletePackTarget;
    setDeletingPackId(pack.pack_id);
    setErrorMsg('');
    try {
      await client.deleteStickerPack(pack.pack_id);
      setDeletePackTarget(null);
      showSuccessMsg(`已删除公共贴纸包「${pack.title}」`, 3500);
      await load();
    } catch (err) {
      setDeletePackTarget(null);
      setErrorMsg(err instanceof Error ? err.message : '删除贴纸包失败');
    } finally {
      setDeletingPackId(null);
    }
  };

  const builtinPacks = packs.filter((p) => Boolean(p.is_builtin));
  const customPacks = packs.filter((p) => !p.is_builtin);
  const builtinTotalCount = builtinPacks.reduce(
    (acc, p) => acc + Math.max(p.items?.length || 0, p.count || 0),
    0,
  );
  const customTotalCount = customPacks.reduce(
    (acc, p) => acc + Math.max(p.items?.length || 0, p.count || 0),
    0,
  );

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white flex items-center gap-2">
            <Smile className="w-5 h-5 text-amber-400" />
            全站公共贴纸与动态 Emoji 包管理
          </h2>
          <p className="text-xs text-slate-400 mt-1">
            支持批量上传 .tgs (Lottie)、.webp、.png、.webm、.gif 贴纸，发布后实时同步至 Web / 桌面 / 移动端。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <span className="px-3 py-1 rounded-full bg-amber-500/10 border border-amber-500/25 text-xs text-amber-300">
            官方内置：{builtinPacks.length} 套 · {builtinTotalCount} 枚
          </span>
          <span className="px-3 py-1 rounded-full bg-emerald-500/10 border border-emerald-500/25 text-xs text-emerald-300">
            管理员发布：{customPacks.length} 套 · {customTotalCount} 枚
          </span>
          <button
            type="button"
            disabled={loading}
            onClick={() => void load()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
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
      {successMsg && (
        <div className="px-4 py-3 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-xs flex items-center gap-2">
          <Check className="w-4 h-4 text-emerald-400 shrink-0" />
          <span>{successMsg}</span>
        </div>
      )}

      {/* Pack Creation Form */}
      <form
        onSubmit={handlePublishPack}
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-5"
      >
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-white">
            <Sparkles className="w-4 h-4 text-emerald-400" />
            新建并发布全站公共贴纸包
          </div>

          {/* Pack Type Toggle: Normal Animated Sticker Pack vs Custom Dynamic Emoji Pack */}
          <div className="inline-flex rounded-xl bg-slate-950 border border-slate-800 p-1 text-xs">
            <button
              type="button"
              onClick={() => setIsCustomEmoji(false)}
              className={`px-3 py-1.5 rounded-lg font-medium transition cursor-pointer ${
                !isCustomEmoji
                  ? 'bg-emerald-600 text-white shadow'
                  : 'text-slate-400 hover:text-slate-200'
              }`}
            >
              普通动态贴纸包
            </button>
            <button
              type="button"
              onClick={() => setIsCustomEmoji(true)}
              className={`px-3 py-1.5 rounded-lg font-medium transition cursor-pointer ${
                isCustomEmoji
                  ? 'bg-indigo-600 text-white shadow'
                  : 'text-slate-400 hover:text-slate-200'
              }`}
            >
              自定义动态 Emoji 包
            </button>
          </div>
        </div>

        {/* Metadata row */}
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">
              贴纸包标题（title，必填）
            </label>
            <input
              type="text"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder="例如：团队专属动效包 / 节日祝福表情"
              className="w-full px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
            />
          </div>
          <div>
            <label className="block text-xs text-slate-400 mb-1.5">
              短名称（name，可选，英文/数字/下划线）
            </label>
            <input
              type="text"
              value={shortName}
              onChange={(e) => setShortName(e.target.value)}
              placeholder="例如：team_custom_pack（留空自动生成）"
              className="w-full px-3.5 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm font-mono text-white"
            />
          </div>
        </div>

        {/* Source mode tabs: Drag & Drop Upload (Primary) vs Manual URL (Secondary) */}
        <div className="space-y-3">
          <div className="flex items-center gap-2 border-b border-slate-800/80 pb-2">
            <button
              type="button"
              onClick={() => setInputMode('upload')}
              className={`px-3 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer transition ${
                inputMode === 'upload'
                  ? 'bg-sky-500/20 border border-sky-500/40 text-sky-300'
                  : 'text-slate-400 hover:text-slate-200'
              }`}
            >
              <Upload className="w-3.5 h-3.5" />
              拖拽 / 批量上传文件（推荐）
            </button>
            <button
              type="button"
              onClick={() => setInputMode('url')}
              className={`px-3 py-1.5 rounded-lg text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer transition ${
                inputMode === 'url'
                  ? 'bg-sky-500/20 border border-sky-500/40 text-sky-300'
                  : 'text-slate-400 hover:text-slate-200'
              }`}
            >
              <Link2 className="w-3.5 h-3.5" />
              手动输入贴纸 URL
            </button>
          </div>

          {inputMode === 'upload' ? (
            <div
              onDragOver={(e) => {
                e.preventDefault();
                e.stopPropagation();
                setIsDragging(true);
              }}
              onDragLeave={(e) => {
                e.preventDefault();
                e.stopPropagation();
                setIsDragging(false);
              }}
              onDrop={handleDrop}
              onClick={() => !uploadingStatus && fileInputRef.current?.click()}
              className={`rounded-2xl border-2 border-dashed p-6 text-center transition cursor-pointer ${
                isDragging
                  ? 'border-emerald-400 bg-emerald-500/10'
                  : 'border-slate-700/80 bg-slate-950/60 hover:border-sky-500/60 hover:bg-slate-950'
              }`}
            >
              <input
                ref={fileInputRef}
                type="file"
                multiple
                accept=".tgs,.webp,.png,.webm,.gif,image/webp,image/png,image/gif,video/webm,application/x-tgsticker"
                className="hidden"
                onChange={(e) => {
                  if (e.target.files && e.target.files.length > 0) {
                    void handleUploadFiles(e.target.files);
                    e.target.value = '';
                  }
                }}
              />
              <Upload
                className={`w-8 h-8 mx-auto mb-2 ${
                  isDragging ? 'text-emerald-400' : 'text-sky-400'
                }`}
              />
              {uploadingStatus ? (
                <div className="text-sm font-medium text-sky-300 animate-pulse">
                  {uploadingStatus}
                </div>
              ) : (
                <>
                  <div className="text-sm font-semibold text-white">
                    拖拽贴纸文件到此区域，或点击选择多个文件批量上传
                  </div>
                  <div className="text-xs text-slate-400 mt-1">
                    支持格式：<span className="font-mono text-amber-300">.tgs</span>（Lottie 矢量动态贴纸）、
                    <span className="font-mono text-sky-300">.webm</span>（视频贴纸）、
                    <span className="font-mono text-emerald-300">.webp</span> /{' '}
                    <span className="font-mono text-emerald-300">.png</span> /{' '}
                    <span className="font-mono text-emerald-300">.gif</span>
                  </div>
                </>
              )}
            </div>
          ) : (
            <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800 flex flex-wrap items-center gap-2.5">
              <input
                type="text"
                value={manualEmoji}
                onChange={(e) => setManualEmoji(e.target.value)}
                title="对应 Emoji"
                className="w-16 px-2.5 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm text-center text-white"
              />
              <select
                value={manualFormat}
                onChange={(e) => setManualFormat(e.target.value as 'auto' | StickerFileFormat)}
                className="px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-xs text-white"
              >
                <option value="auto">格式：自动识别</option>
                <option value="tgs">TGS (Lottie)</option>
                <option value="webp">WEBP</option>
                <option value="png">PNG</option>
                <option value="webm">WEBM (视频)</option>
                <option value="gif">GIF (动图)</option>
              </select>
              <input
                type="text"
                value={manualUrl}
                onChange={(e) => setManualUrl(e.target.value)}
                placeholder="贴纸资源 URL（例如 /api/v1/media/f_xxx 或 https://...）"
                className="flex-1 min-w-[240px] px-3.5 py-2 bg-slate-900 border border-slate-700 rounded-xl text-xs font-mono text-white"
              />
              <button
                type="button"
                onClick={handleAddManualUrl}
                className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1 cursor-pointer"
              >
                <Plus className="w-3.5 h-3.5" />
                添加到列表
              </button>
            </div>
          )}
        </div>

        {/* Uploaded / Staged Sticker Items Preview & Emoji Mapping Grid */}
        {draftItems.length > 0 && (
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <div className="text-xs font-semibold text-slate-200">
                待发布贴纸预览与 Emoji 映射（已就绪 {draftItems.length} 枚）
              </div>
              <button
                type="button"
                onClick={clearDraftItems}
                className="text-xs text-slate-400 hover:text-rose-300 cursor-pointer"
              >
                清空全部
              </button>
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-3">
              {draftItems.map((item, idx) => (
                <div
                  key={item.localKey}
                  className="p-3 rounded-xl bg-slate-950 border border-slate-800 flex items-center gap-3"
                >
                  <StickerItemPreview item={item} client={client} sizeClass="w-12 h-12" />
                  <div className="min-w-0 flex-1 space-y-1.5">
                    <div className="flex items-center gap-1.5">
                      <span className="px-1.5 py-0.5 rounded bg-slate-800 text-[10px] font-mono uppercase text-sky-300">
                        {item.format}
                      </span>
                      <span className="text-xs text-slate-300 truncate" title={item.file_name || item.url}>
                        {item.file_name || `#${idx + 1}`}
                      </span>
                    </div>
                    <div className="flex items-center gap-2">
                      <label className="text-[11px] text-slate-500 shrink-0">Emoji:</label>
                      <input
                        type="text"
                        value={item.emoji}
                        onChange={(e) => updateDraftEmoji(item.localKey, e.target.value)}
                        className="w-14 px-2 py-0.5 bg-slate-900 border border-slate-700 rounded-lg text-sm text-center text-white"
                      />
                      {item.size_bytes ? (
                        <span className="text-[10px] text-slate-500 font-mono">
                          {formatBytesShort(item.size_bytes)}
                        </span>
                      ) : null}
                    </div>
                  </div>
                  <button
                    type="button"
                    title="移除该贴纸"
                    onClick={() => removeDraftItem(item.localKey)}
                    className="p-1.5 rounded-lg bg-slate-900 hover:bg-rose-500/20 text-slate-400 hover:text-rose-300 cursor-pointer shrink-0"
                  >
                    <X className="w-3.5 h-3.5" />
                  </button>
                </div>
              ))}
            </div>
          </div>
        )}

        <div className="flex flex-wrap items-center justify-between gap-3 pt-2 border-t border-slate-800/80">
          <div className="text-xs text-slate-400">
            类型：
            <span className={isCustomEmoji ? 'text-indigo-300 font-medium' : 'text-emerald-300 font-medium'}>
              {isCustomEmoji ? '自定义动态 Emoji 包（全站公共）' : '普通动态贴纸包（全站公共）'}
            </span>
          </div>
          <button
            type="submit"
            disabled={submitting || Boolean(uploadingStatus)}
            className="px-5 py-2.5 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold inline-flex items-center gap-2 cursor-pointer disabled:opacity-50"
          >
            <Upload className="w-4 h-4" />
            {submitting
              ? '正在发布…'
              : `发布全员同步贴纸包${draftItems.length > 0 ? `（${draftItems.length} 枚）` : ''}`}
          </button>
        </div>
      </form>

      {/* Section 1: Admin-uploaded Custom DB Public Packs */}
      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-white flex items-center gap-2">
            <ImageIcon className="w-4 h-4 text-emerald-400" />
            管理员发布的公共贴纸包（{customPacks.length} 套 · 共 {customTotalCount} 枚）
          </h3>
        </div>
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
          {customPacks.map((p) => {
            const items: StickerItem[] = p.items || [];
            const itemCount = items.length || p.count || 0;
            const packShort = p.name || p.short_name;
            return (
              <div
                key={p.pack_id}
                className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 space-y-3"
              >
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-semibold text-white truncate">{p.title}</span>
                      <span
                        className={`px-2 py-0.5 rounded-full text-[10px] font-medium ${
                          p.is_custom_emoji
                            ? 'bg-indigo-500/15 text-indigo-300 border border-indigo-500/30'
                            : 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                        }`}
                      >
                        {p.is_custom_emoji ? '自定义动态 Emoji' : '公共贴纸包'}
                      </span>
                    </div>
                    <div className="text-xs text-slate-400 mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5">
                      <span className="font-mono text-slate-300">
                        {packShort ? `${packShort} · ` : ''}
                        {p.pack_id}
                      </span>
                      <span>· 共 {itemCount} 枚贴纸</span>
                      <span>· {p.is_public ? '全站可见' : '私有'}</span>
                    </div>
                  </div>
                  <button
                    type="button"
                    disabled={deletingPackId === p.pack_id}
                    onClick={() => void handleDeletePack(p)}
                    title="删除该自定义贴纸包"
                    className="p-2 rounded-lg bg-slate-800 hover:bg-rose-500/20 text-rose-400 cursor-pointer disabled:opacity-50 shrink-0"
                  >
                    <Trash2 className="w-4 h-4" />
                  </button>
                </div>

                {items.length > 0 && (
                  <div className="flex flex-wrap items-center gap-2 pt-1">
                    {items.slice(0, 8).map((it, idx) => (
                      <div key={it.id || `${p.pack_id}_${idx}`} className="relative group">
                        <StickerItemPreview item={it} client={client} sizeClass="w-10 h-10" />
                      </div>
                    ))}
                    {items.length > 8 && (
                      <span className="px-2 py-1 rounded-lg bg-slate-950 border border-slate-800 text-[11px] text-slate-400 font-mono">
                        +{items.length - 8}
                      </span>
                    )}
                  </div>
                )}
              </div>
            );
          })}
          {customPacks.length === 0 && (
            <div className="md:col-span-2 p-6 text-center text-slate-500 bg-slate-900/50 border border-slate-800 rounded-2xl text-xs">
              尚未发布管理员自定义公共贴纸包，可在上方拖拽上传 .tgs / .webp / .png / .webm / .gif 贴纸并一键全员同步。
            </div>
          )}
        </div>
      </div>

      {/* Section 2: Built-in Official Packs (Read-Only) */}
      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-white flex items-center gap-2">
            <Film className="w-4 h-4 text-amber-400" />
            官方内置贴纸包（只读 · {builtinPacks.length} 套 · 共 {builtinTotalCount} 枚）
          </h3>
        </div>
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
          {builtinPacks.map((p) => {
            const items: StickerItem[] = p.items || [];
            const itemCount = items.length || p.count || 0;
            const packShort = p.name || p.short_name;
            return (
              <div
                key={p.pack_id}
                className="bg-slate-900/70 border border-slate-800/90 rounded-2xl p-4 space-y-2.5"
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <div className="font-semibold text-white text-sm truncate">{p.title}</div>
                    <div className="text-[11px] text-slate-400 font-mono mt-0.5 truncate">
                      {packShort || p.pack_id} · 共 {itemCount} 枚
                    </div>
                  </div>
                  <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full bg-amber-500/15 border border-amber-500/30 text-amber-300 text-[10px] font-medium shrink-0">
                    <Lock className="w-2.5 h-2.5" />
                    官方内置 · 只读
                  </span>
                </div>
                <div className="flex flex-wrap items-center gap-1.5">
                  {p.is_custom_emoji && (
                    <span className="px-2 py-0.5 rounded-md bg-indigo-500/15 text-indigo-300 text-[10px]">
                      动态 Emoji
                    </span>
                  )}
                  {items.slice(0, 12).map((it, idx) => (
                    <span
                      key={it.id || `${p.pack_id}_e_${idx}`}
                      className="w-7 h-7 rounded-lg bg-slate-950 border border-slate-800 inline-flex items-center justify-center text-sm"
                      title={it.file_name || it.id}
                    >
                      {it.emoji || '✨'}
                    </span>
                  ))}
                  {items.length > 12 && (
                    <span className="px-1.5 py-0.5 rounded-md bg-slate-950 border border-slate-800 text-[10px] text-slate-400 font-mono">
                      +{items.length - 12}
                    </span>
                  )}
                </div>
              </div>
            );
          })}
          {builtinPacks.length === 0 && (
            <div className="md:col-span-2 lg:col-span-3 p-6 text-center text-slate-500 bg-slate-900/40 border border-slate-800 rounded-2xl text-xs">
              服务端内置官方贴纸包加载中或尚未在当前服务端版本公开返回（客户端仍自动提供本地内置动效贴纸）。
            </div>
          )}
        </div>
      </div>

      <ConfirmActionModal
        open={Boolean(deletePackTarget)}
        testId="delete-sticker-pack-confirm-modal"
        title="确认删除公共贴纸包"
        danger={true}
        loading={Boolean(deletePackTarget && deletingPackId === deletePackTarget.pack_id)}
        confirmText="确认删除贴纸包"
        description={
          deletePackTarget ? (
            <div>
              确定要永久删除公共贴纸包「<span className="text-white font-semibold">{deletePackTarget.title}</span>」（
              <code className="text-xs text-slate-400">{deletePackTarget.pack_id}</code>）吗？
            </div>
          ) : null
        }
        impactSummary={
          deletePackTarget
            ? `影响范围：全站所有客户端将停止拉取该贴纸包（共 ${
                deletePackTarget.items?.length || deletePackTarget.count || 0
              } 枚贴纸），操作不可恢复`
            : undefined
        }
        onConfirm={confirmDeletePack}
        onCancel={() => {
          if (!deletingPackId) setDeletePackTarget(null);
        }}
      />
    </div>
  );
}

export function ReleasesPage({ client }: { client: AdminApiClient }) {
  const [releases, setReleases] = useState<AppRelease[]>([]);
  const [platformFilter, setPlatformFilter] = useState<string>('all');
  const [notice, setNotice] = useState('');
  const [errorMsg, setErrorMsg] = useState('');
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [form, setForm] = useState({
    platform: 'windows',
    version_name: '',
    version_code: 0,
    download_url: '',
    fallback_url: '',
    sha256: '',
    changelog: '',
    force_update: false,
  });

  const parseSemverCode = (rawVersion?: string): number | null => {
    const clean = (rawVersion || '').trim().replace(/^v/i, '');
    const parts = clean.split('.').map((n) => Number.parseInt(n, 10));
    if (parts.length === 3 && parts.every((n) => Number.isFinite(n) && n >= 0)) {
      return parts[0] * 10000 + parts[1] * 100 + parts[2];
    }
    return null;
  };

  const suggestNextVersion = (list: AppRelease[], platform: string, typedVersionName?: string) => {
    const targetPlatform = platform.toLowerCase();
    const samePlatform = list
      .filter((r) => (r.platform || '').toLowerCase() === targetPlatform)
      .sort((a, b) => (b.version_code || 0) - (a.version_code || 0));
    const latest = samePlatform[0];
    const latestCode = latest?.version_code || 0;

    let defaultName = targetPlatform === 'web' ? '4.6.3' : '4.0.1';
    let defaultCode = targetPlatform === 'web' ? 40603 : 40001;

    if (latest?.version_name) {
      const clean = latest.version_name.trim().replace(/^v/i, '');
      const parts = clean.split('.').map((n) => Number.parseInt(n, 10));
      if (parts.length === 3 && parts.every((n) => Number.isFinite(n) && n >= 0)) {
        const nextPatch = parts[2] + 1;
        defaultName = `${parts[0]}.${parts[1]}.${nextPatch}`;
        defaultCode = Math.max(latestCode + 1, parts[0] * 10000 + parts[1] * 100 + nextPatch);
      } else {
        defaultName = latest.version_name;
        defaultCode = latestCode > 0 ? latestCode + 1 : defaultCode;
      }
    }

    const typedCode = parseSemverCode(typedVersionName);
    if (typedCode !== null) {
      return {
        versionName: (typedVersionName || '').trim() || defaultName,
        versionCode: latestCode > 0 && typedCode <= latestCode ? latestCode + 1 : typedCode,
      };
    }

    return { versionName: defaultName, versionCode: defaultCode };
  };

  const reqSeqRef = useRef(0);

  const load = async () => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setErrorMsg('');
    try {
      const res = await client.listReleases();
      if (seq !== reqSeqRef.current) return;
      const list = res.releases || [];
      setReleases(list);
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载版本发布记录失败，请稍后重试');
    } finally {
      if (seq !== reqSeqRef.current) return;
      setLoading(false);
    }
  };
  useEffect(() => {
    void load();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [client]);

  const suggested = suggestNextVersion(releases, form.platform, form.version_name);
  const filteredReleases =
    platformFilter === 'all'
      ? releases
      : releases.filter((r) => (r.platform || '').toLowerCase() === platformFilter);

  const platformFilterOptions = [
    { key: 'all', label: '全部平台' },
    { key: 'windows', label: 'Windows' },
    { key: 'web', label: 'Web' },
    { key: 'android', label: 'Android' },
    { key: 'ios', label: 'iOS' },
    { key: 'macos', label: 'macOS' },
    { key: 'linux', label: 'Linux' },
  ];

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (submitting) return;
    const versionName = form.version_name.trim();
    if (!versionName) {
      setErrorMsg('请输入要发布的版本号（例如 ' + suggested.versionName + '）');
      return;
    }
    setSubmitting(true);
    setErrorMsg('');
    setNotice('');
    try {
      const resolvedSuggestion = suggestNextVersion(releases, form.platform, versionName);
      const payload = {
        ...form,
        version_name: versionName,
        version_code: form.version_code > 0 ? form.version_code : resolvedSuggestion.versionCode,
      };
      await client.createRelease(payload);
      setNotice(`已发布 ${payload.platform} v${payload.version_name} (${payload.version_code})，并向全网在线客户端实时推送底部「更新 发电报」提示条！`);
      setForm((prev) => ({
        ...prev,
        version_name: '',
        version_code: 0,
        download_url: '',
        fallback_url: '',
        sha256: '',
        changelog: '',
        force_update: false,
      }));
      await load();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '发布新版本失败，请检查参数后重试');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-xl font-bold text-white flex items-center gap-2">
          <Rocket className="w-5 h-5 text-emerald-400" />
          客户端 OTA 热更新发布台
        </h2>
        <div className="flex items-center gap-2">
          <span className="text-xs text-emerald-300/90 bg-emerald-500/10 border border-emerald-500/20 px-3 py-1 rounded-full">
            发布后自动通过 WebSocket 秒级推送到所有在线端左侧底部「更新 发电报」横条
          </span>
          <button
            type="button"
            disabled={loading}
            onClick={() => void load()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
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
      {notice && (
        <div className="px-4 py-2.5 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-sm">
          {notice}
        </div>
      )}
      <form onSubmit={submit} className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 grid grid-cols-1 md:grid-cols-3 gap-3.5">
        <select
          value={form.platform}
          onChange={(e) => setForm({ ...form, platform: e.target.value, version_code: 0 })}
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        >
          <option value="windows">Windows x64 (.exe)</option>
          <option value="web">Web 网页端 (一键热重载)</option>
          <option value="macos">macOS (.dmg)</option>
          <option value="linux">Linux (.AppImage)</option>
          <option value="android">Android (.apk)</option>
          <option value="ios">iOS (.ipa)</option>
        </select>
        <input
          required
          value={form.version_name}
          onChange={(e) => setForm({ ...form, version_name: e.target.value })}
          placeholder={`版本号（建议 ${suggested.versionName}）`}
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          type="number"
          value={form.version_code || ''}
          onChange={(e) => setForm({ ...form, version_code: Number(e.target.value) || 0 })}
          placeholder={`version_code（按当前平台建议 ${suggested.versionCode}）`}
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          required={form.platform !== 'web'}
          value={form.download_url}
          onChange={(e) => setForm({ ...form, download_url: e.target.value })}
          placeholder={`主下载地址（如 /downloads/FaDianBao-Setup-${suggested.versionName}.exe 或 /）`}
          className="md:col-span-2 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.sha256}
          onChange={(e) => setForm({ ...form, sha256: e.target.value })}
          placeholder="SHA-256 校验值"
          className="px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.fallback_url}
          onChange={(e) => setForm({ ...form, fallback_url: e.target.value })}
          placeholder="备用镜像下载地址（如 OSS / 加速直链，可选）"
          className="md:col-span-3 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <input
          value={form.changelog}
          onChange={(e) => setForm({ ...form, changelog: e.target.value })}
          placeholder="更新日志说明"
          className="md:col-span-2 px-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-sm text-white"
        />
        <div className="flex items-center justify-between gap-2">
          <label className="inline-flex items-center gap-1.5 text-xs text-slate-300">
            <input
              type="checkbox"
              checked={form.force_update}
              onChange={(e) => setForm({ ...form, force_update: e.target.checked })}
            />
            强制更新
          </label>
          <button
            type="submit"
            disabled={submitting}
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-sm font-semibold cursor-pointer disabled:opacity-50"
          >
            {submitting ? '发布中…' : '发布并推送更新'}
          </button>
        </div>
      </form>

      <div className="flex flex-wrap items-center gap-1.5">
        {platformFilterOptions.map((opt) => {
          const count =
            opt.key === 'all'
              ? releases.length
              : releases.filter((r) => (r.platform || '').toLowerCase() === opt.key).length;
          return (
            <button
              key={opt.key}
              type="button"
              onClick={() => setPlatformFilter(opt.key)}
              className={`px-3 py-1.5 rounded-xl text-xs font-medium border transition cursor-pointer ${
                platformFilter === opt.key
                  ? 'bg-sky-500/20 text-sky-300 border-sky-500/40'
                  : 'bg-slate-900 text-slate-400 border-slate-800 hover:text-slate-200'
              }`}
            >
              {opt.label} ({count})
            </button>
          );
        })}
      </div>

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm min-w-[680px]">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">平台</th>
                <th className="px-4 py-3">版本</th>
                <th className="px-4 py-3">下载地址</th>
                <th className="px-4 py-3">强制</th>
                <th className="px-4 py-3">发布时间</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {filteredReleases.map((r) => (
                <tr key={r.id}>
                  <td className="px-4 py-3 uppercase text-xs font-semibold text-sky-400">{r.platform}</td>
                  <td className="px-4 py-3 text-white font-semibold whitespace-nowrap">
                    v{r.version_name} ({r.version_code})
                  </td>
                  <td className="px-4 py-3 font-mono text-xs text-slate-400 max-w-xs truncate">{r.download_url}</td>
                  <td className="px-4 py-3 text-xs">{r.force_update ? '是' : '否'}</td>
                  <td className="px-4 py-3 text-xs text-slate-400 whitespace-nowrap">{new Date(r.published_at).toLocaleString('zh-CN')}</td>
                </tr>
              ))}
              {filteredReleases.length === 0 && (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500 text-sm">
                    {releases.length === 0
                      ? '暂无私有节点版本记录，可在此直接发布客户端热更新清单。'
                      : '当前筛选平台下暂无历史版本记录。'}
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
}

const AUDIT_LOG_ACTION_OPTIONS: { value: string; label: string }[] = [
  { value: '', label: '全部操作动作' },
  { value: 'update_settings', label: '修改系统策略/开关 (update_settings)' },
  { value: 'delete_story', label: '强制下架动态 (delete_story)' },
  { value: 'create_user', label: '创建用户 (create_user)' },
  { value: 'update_user', label: '更新用户资料 (update_user)' },
  { value: 'delete_user', label: '永久删除用户 (delete_user)' },
  { value: 'kick_user', label: '强制踢下线 (kick_user)' },
  { value: 'batch_freeze', label: '批量冻结 (batch_freeze)' },
  { value: 'batch_mute', label: '批量禁言 (batch_mute)' },
  { value: 'batch_kick', label: '批量下线 (batch_kick)' },
  { value: 'batch_clear_history', label: '批量清屏 (batch_clear_history)' },
  { value: 'update_group', label: '修改群组 (update_group)' },
  { value: 'delete_group', label: '解散群组 (delete_group)' },
  { value: 'send_announcement', label: '下发系统公告 (send_announcement)' },
  { value: 'send_official_notification', label: '发送 777000 官方通知' },
  { value: 'delete_sticker_pack', label: '删除贴纸包 (delete_sticker_pack)' },
  { value: 'reset_login_logo', label: '重置登录 Logo (reset_login_logo)' },
  { value: 'publish_release', label: '发布客户端版本 (publish_release)' },
];

export function RoutesAndLogsPage({ client }: { client: AdminApiClient }) {
  const PAGE_SIZE = 30;
  const [routes, setRoutes] = useState<Record<string, unknown> | null>(null);
  const [logs, setLogs] = useState<AdminAuditLog[]>([]);
  const [logsTotal, setLogsTotal] = useState(0);
  const [logPage, setLogPage] = useState(1);
  const [logQueryInput, setLogQueryInput] = useState('');
  const [appliedLogQuery, setAppliedLogQuery] = useState('');
  const [actionFilter, setActionFilter] = useState('');
  const [loadingRoutes, setLoadingRoutes] = useState(true);
  const [loadingLogs, setLoadingLogs] = useState(true);
  const [errorMsg, setErrorMsg] = useState('');

  const routesReqSeqRef = useRef(0);
  const logsReqSeqRef = useRef(0);

  const loadRoutes = async () => {
    const seq = ++routesReqSeqRef.current;
    setLoadingRoutes(true);
    setErrorMsg('');
    try {
      const r = await client.getClusterRoutes();
      if (seq !== routesReqSeqRef.current) return;
      setRoutes(r && typeof r === 'object' ? r : null);
    } catch (err) {
      if (seq !== routesReqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载高可用线路失败，请稍后重试');
    } finally {
      if (seq !== routesReqSeqRef.current) return;
      setLoadingRoutes(false);
    }
  };

  const loadLogs = async (page = logPage, q = appliedLogQuery, action = actionFilter) => {
    const seq = ++logsReqSeqRef.current;
    setLoadingLogs(true);
    setErrorMsg('');
    try {
      const offset = (page - 1) * PAGE_SIZE;
      const res = await client.listAuditLogs({
        limit: PAGE_SIZE,
        offset,
        q,
        action,
      });
      if (seq !== logsReqSeqRef.current) return;
      setLogs(res.logs || []);
      setLogsTotal(res.total);
    } catch (err) {
      if (seq !== logsReqSeqRef.current) return;
      setErrorMsg(err instanceof Error ? err.message : '加载管理员操作日志失败，请稍后重试');
    } finally {
      if (seq !== logsReqSeqRef.current) return;
      setLoadingLogs(false);
    }
  };

  useEffect(() => {
    void loadRoutes();
    return () => {
      routesReqSeqRef.current += 1;
    };
  }, [client]);

  useEffect(() => {
    void loadLogs(logPage, appliedLogQuery, actionFilter);
    return () => {
      logsReqSeqRef.current += 1;
    };
  }, [client, logPage, appliedLogQuery, actionFilter]);

  const applyLogSearch = () => {
    setLogPage(1);
    setAppliedLogQuery(logQueryInput.trim());
  };

  const totalLogPages = Math.max(1, Math.ceil(logsTotal / PAGE_SIZE));

  return (
    <div className="space-y-6">
      {errorMsg && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-3">
        <div className="flex items-center justify-between gap-2">
          <h2 className="text-base font-bold text-white flex items-center gap-2">
            <Network className="w-4 h-4 text-emerald-400" />
            抗 DDoS 边缘路由清单 (`/api/v1/cluster/routes`)
          </h2>
          <button
            type="button"
            disabled={loadingRoutes}
            onClick={() => void loadRoutes()}
            className="px-3 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${loadingRoutes ? 'animate-spin' : ''}`} />
            刷新
          </button>
        </div>
        {loadingRoutes && !routes ? (
          <div className="p-6 rounded-xl bg-slate-950 border border-slate-800 text-xs text-slate-400 text-center">
            正在加载集群边缘路由清单…
          </div>
        ) : !routes || Object.keys(routes).length === 0 ? (
          <div className="p-6 rounded-xl bg-slate-950 border border-slate-800 text-xs text-slate-500 text-center">
            暂无可展示的边缘路由清单，请点击右上角刷新重试。
          </div>
        ) : (
          <pre className="p-4 rounded-xl bg-slate-950 border border-slate-800 text-xs font-mono text-emerald-300 overflow-x-auto">
            {JSON.stringify(routes, null, 2)}
          </pre>
        )}
      </div>

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <div className="px-5 py-4 border-b border-slate-800 flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2 text-base font-bold text-white">
            <ScrollText className="w-4 h-4 text-sky-400" />
            管理员操作审计日志
            <span className="text-xs font-normal text-slate-400">
              （共 {logsTotal} 条 · 第 {logPage}/{totalLogPages} 页）
            </span>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <select
              value={actionFilter}
              onChange={(e) => {
                setActionFilter(e.target.value);
                setLogPage(1);
              }}
              aria-label="按动作筛选"
              className="px-3 py-1.5 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-200 focus:outline-none focus:border-sky-500"
            >
              {AUDIT_LOG_ACTION_OPTIONS.map((opt) => (
                <option key={opt.value || 'all'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
            <div className="relative w-60">
              <Search className="w-3.5 h-3.5 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
              <input
                value={logQueryInput}
                onChange={(e) => setLogQueryInput(e.target.value)}
                onKeyDown={(e) => !isImeEvent(e) && e.key === 'Enter' && applyLogSearch()}
                placeholder="搜索操作人 / 目标 / 详情 / IP..."
                className="w-full pl-8 pr-7 py-1.5 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white focus:outline-none focus:border-sky-500"
              />
              {logQueryInput && (
                <button
                  type="button"
                  aria-label="清空日志搜索"
                  onClick={() => {
                    setLogQueryInput('');
                    setAppliedLogQuery('');
                    setLogPage(1);
                  }}
                  className="absolute right-2 top-1/2 -translate-y-1/2 p-0.5 text-slate-500 hover:text-white cursor-pointer"
                >
                  <X className="w-3.5 h-3.5" />
                </button>
              )}
            </div>
            <button
              type="button"
              disabled={loadingLogs}
              onClick={applyLogSearch}
              className="px-3 py-1.5 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold cursor-pointer disabled:opacity-50"
            >
              查询
            </button>
            <button
              type="button"
              disabled={loadingLogs}
              onClick={() => void loadLogs(logPage, appliedLogQuery, actionFilter)}
              className="px-2.5 py-1.5 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs inline-flex items-center gap-1 cursor-pointer disabled:opacity-50"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${loadingLogs ? 'animate-spin' : ''}`} />
            </button>
          </div>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full text-left text-sm min-w-[760px]">
            <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
              <tr>
                <th className="px-4 py-3">操作人</th>
                <th className="px-4 py-3">动作</th>
                <th className="px-4 py-3">目标对象</th>
                <th className="px-4 py-3">来源 IP</th>
                <th className="px-4 py-3">时间</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-800/70">
              {logs.map((l) => {
                const actorName = l.actor_nickname || l.admin_username || l.admin_uid;
                const actorHandle = l.actor_username || l.admin_username;
                const targetDisplay = l.target_nickname || l.target_name || '';
                return (
                  <tr key={l.id} className="hover:bg-slate-800/30">
                    <td className="px-4 py-3">
                      <div className="text-white font-medium text-xs">{actorName}</div>
                      {actorHandle && (
                        <div className="text-[11px] text-sky-400/90 font-mono">@{actorHandle}</div>
                      )}
                    </td>
                    <td className="px-4 py-3 font-mono text-xs text-emerald-400">{l.action}</td>
                    <td className="px-4 py-3 text-xs">
                      {targetDisplay ? (
                        <div>
                          <div className="text-slate-100 font-medium">
                            {targetDisplay}
                            {l.target_username ? (
                              <span className="text-sky-400/80 ml-1 font-normal">@{l.target_username}</span>
                            ) : null}
                          </div>
                          <div className="font-mono text-[11px] text-slate-500">
                            {l.target_type}:{l.target_id}
                          </div>
                        </div>
                      ) : (
                        <span className="font-mono text-slate-300">
                          {l.target_type}:{l.target_id || '—'}
                        </span>
                      )}
                    </td>
                    <td className="px-4 py-3 font-mono text-xs text-slate-400">{l.ip_addr}</td>
                    <td className="px-4 py-3 text-xs text-slate-400 whitespace-nowrap">
                      {new Date(l.created_at).toLocaleString('zh-CN')}
                    </td>
                  </tr>
                );
              })}
              {logs.length === 0 && (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500 text-sm">
                    {loadingLogs ? '正在加载管理员操作日志…' : '暂无符合条件的管理员操作日志'}
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
        <div className="px-4 py-3 border-t border-slate-800 flex flex-wrap items-center justify-between gap-2 text-xs text-slate-400">
          <div>
            共 <span className="text-white font-semibold">{logsTotal}</span> 条记录（每页 {PAGE_SIZE} 条）
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={logPage <= 1 || loadingLogs}
              onClick={() => setLogPage((p) => Math.max(1, p - 1))}
              className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              <ChevronLeft className="w-3.5 h-3.5" />
              上一页
            </button>
            <span className="text-slate-300">
              第 {logPage} / {totalLogPages} 页
            </span>
            <button
              type="button"
              disabled={logPage >= totalLogPages || loadingLogs}
              onClick={() => setLogPage((p) => Math.min(totalLogPages, p + 1))}
              className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              下一页
              <ChevronRight className="w-3.5 h-3.5" />
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
