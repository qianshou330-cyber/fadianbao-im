import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  ToggleRight,
  Search,
  ShieldCheck,
  Image as ImageIcon,
  PhoneCall,
  Users,
  UserCog,
  Lock,
  CheckCircle2,
  RotateCcw,
  ShieldAlert,
  ShieldBan,
  Sparkles,
  Radio,
  Languages,
  AlertCircle,
} from 'lucide-react';
import {
  AdminApiClient,
  AntiRecallMode,
  DEFAULT_FEATURE_FLAGS,
  FeatureFlags,
  SystemSettings,
  VoiceCallPolicy,
} from '../api';

type FlagKey = Exclude<keyof FeatureFlags, 'voice_call_policy' | 'anti_recall_mode'>;
type CategoryId = 'media' | 'calls' | 'social' | 'profile' | 'security';

interface FlagMeta {
  key: FlagKey;
  label: string;
  desc: string;
  category: CategoryId;
  dangerWhenOn?: boolean;
  defaultBadge?: string;
}

const VOICE_CALL_POLICY_OPTIONS: {
  value: VoiceCallPolicy;
  label: string;
  shortLabel: string;
  desc: string;
  badge?: string;
}[] = [
  {
    value: 'admin_to_member',
    label: '仅管理员可呼叫普通用户（默认 · 提醒上线）',
    shortLabel: '仅管理员可呼（默认）',
    desc: '普通用户端隐藏全部拨号按钮且后端拦截呼出；管理员可随时呼叫任意成员，成员端正常响铃弹窗接听。',
    badge: '默认推荐',
  },
  {
    value: 'disabled',
    label: '全员关闭',
    shortLabel: '全员关闭',
    desc: '包含管理员在内全员隐藏 1v1 语音通话入口，服务端拒绝所有呼叫发起与接听信令。',
  },
  {
    value: 'all_users',
    label: '全员开放',
    shortLabel: '全员开放',
    desc: '所有普通成员与管理员均可相互发起与接听 1v1 加密语音通话，支持 Web / Windows / Android / iOS 四端互通。',
  },
];

const ANTI_RECALL_MODE_OPTIONS: {
  value: AntiRecallMode;
  label: string;
  shortLabel: string;
  desc: string;
  badge?: string;
}[] = [
  {
    value: 'hide_member_revoke',
    label: '隐藏普通成员撤回按钮',
    shortLabel: '隐藏普通成员撤回（默认）',
    desc: '私聊仅本地删（隐藏「同时为对方删除」），群聊隐藏普通成员撤回按钮，管理员保留完整撤回权限。',
    badge: '默认推荐',
  },
  {
    value: 'keep_with_notice',
    label: '允许撤回但留痕防撤回',
    shortLabel: '允许撤回·留痕防撤回',
    desc: '成员可点击撤回，服务端保留原文并按可见策略在客户端展示防撤回提示。',
  },
  {
    value: 'allow_normal',
    label: '允许正常撤回',
    shortLabel: '允许正常撤回',
    desc: '恢复标准双向删除与撤回体验，私聊与群聊成员均可正常撤回已发消息。',
  },
];

function resolveVoiceCallPolicy(settings?: SystemSettings | null): VoiceCallPolicy {
  const raw = (settings?.voice_call_policy || settings?.features?.voice_call_policy || '').toLowerCase();
  if (raw === 'disabled' || raw === 'admin_to_member' || raw === 'all_users') {
    return raw;
  }
  return settings?.features?.allow_voice_call ? 'all_users' : 'admin_to_member';
}

function resolveAntiRecallMode(settings?: SystemSettings | null): AntiRecallMode {
  const raw = (settings?.anti_recall_mode || settings?.features?.anti_recall_mode || '').toLowerCase();
  if (raw === 'hide_member_revoke' || raw === 'keep_with_notice' || raw === 'allow_normal') {
    return raw;
  }
  if ((settings?.anti_recall_policy || '').toLowerCase() === 'disabled') {
    return 'allow_normal';
  }
  return 'hide_member_revoke';
}

const FLAG_CATALOG: FlagMeta[] = [
  // 1. Media & Input (11)
  { key: 'allow_send_image', label: '发送图片与相册', desc: '关闭后隐藏附件与拖拽图片上传，全端与后端拒绝图片消息', category: 'media' },
  { key: 'allow_send_original_image', label: '原图无损发送', desc: '关闭后禁止以原图文件形式发送图片，仅保留标准压缩图', category: 'media' },
  { key: 'allow_send_file', label: '发送文档与文件', desc: '关闭后隐藏文件发送按钮，后端拦截文档类上传与投递', category: 'media' },
  { key: 'allow_send_voice', label: '语音消息录制', desc: '关闭后隐藏输入框麦克风录制按钮，拦截语音消息', category: 'media' },
  { key: 'allow_send_video', label: '视频与圆形短视频', desc: '关闭后禁止发送视频与圆形视频消息', category: 'media' },
  { key: 'allow_stickers_and_gif', label: '动态贴纸与表情包', desc: '关闭后隐藏贴纸/表情面板入口并拦截贴纸发送', category: 'media' },
  { key: 'allow_gif_search', label: '内置零墙 GIF 动图搜索', desc: '关闭后禁止搜索与收藏动图，后端拒绝 GIF 搜索与保存', category: 'media' },
  { key: 'allow_message_translate', label: '单条消息一键翻译', desc: '关闭后禁止右键翻译消息，后端返回 403 拒绝翻译请求', category: 'media' },
  { key: 'allow_link_preview', label: '网页链接富卡片预览', desc: '关闭后不再抓取并展示外部网页标题/封面预览', category: 'media' },
  { key: 'allow_todo_lists', label: '群内协作待办清单 (TodoList)', desc: '关闭后隐藏附件菜单待办清单入口，后端禁止创建与勾选', category: 'media' },
  { key: 'allow_quick_replies', label: '客服/个人快捷回复短语库', desc: '关闭后禁止新建或调用 /快捷短语模板，后端 403 拦截', category: 'media' },

  // 2. Calls & Presence (8)
  {
    key: 'allow_voice_call',
    label: '1v1 加密语音通话',
    desc: '支持三档精准策略（仅管理员可呼叫普通用户提醒上线 / 全员关闭 / 全员开放），切换后实时热生效至全四端',
    category: 'calls',
    defaultBadge: '三档权限策略',
  },
  {
    key: 'allow_video_call',
    label: '1v1 高清视频通话',
    desc: '默认全局隐藏，含管理员；开启后四端实时生效，关闭后全端隐藏视频通话入口并拦截呼叫信令',
    category: 'calls',
    defaultBadge: '默认全局隐藏',
  },
  {
    key: 'allow_group_call',
    label: '多人语音/视频群通话',
    desc: '默认全局隐藏，含管理员；开启后四端实时生效，关闭后全端隐藏群语音房入口并禁止建房入房',
    category: 'calls',
    defaultBadge: '默认全局隐藏',
  },
  { key: 'allow_screen_share', label: '通话屏幕共享', desc: '关闭后隐藏通话中的共享桌面/屏幕按钮', category: 'calls' },
  { key: 'allow_typing_indicator', label: '对方正在输入提示', desc: '关闭后不再上报或推送「正在输入/录音」实时状态', category: 'calls' },
  { key: 'allow_online_presence', label: '在线状态与最后上线时间', desc: '关闭后全站隐藏绿点在线状态与最近活跃时间', category: 'calls' },
  { key: 'allow_read_receipts', label: '消息已读回执与已读名单', desc: '关闭后不再上报双勾已读状态与群消息已读人员列表', category: 'calls' },
  { key: 'allow_reactions', label: '消息快捷表情回应', desc: '关闭后隐藏消息气泡上的表情回应栏并禁止点赞回应', category: 'calls' },

  // 3. Social, Groups & Anti-Poaching (13)
  { key: 'allow_add_contact', label: '主动搜索与添加好友', desc: '默认开启：普通成员默认可互加好友，管理后台可一键关闭（关闭后仅管理员可添加成员或由邀请码自动加好友）', category: 'social', defaultBadge: '默认开启' },
  { key: 'allow_stranger_dm', label: '非好友 / 群内陌生人私聊', desc: '默认关闭（防挖人核心）：普通成员禁止私聊非好友，仍可与已有好友及系统管理员客服正常私聊', category: 'social' },
  { key: 'allow_view_group_members', label: '普通成员查看群成员列表', desc: '关闭后普通成员无法在群资料页查看群友名单，从根源阻断群内私加挖人', category: 'social' },
  { key: 'allow_group_invite_link', label: '普通成员查看/分享群邀请链接', desc: '关闭后普通成员无法导出或转发群组邀请链接，防私下拉人进群', category: 'social' },
  { key: 'allow_create_group', label: '创建普通群组', desc: '关闭后隐藏新建群聊入口，全端与后端禁止建群', category: 'social' },
  { key: 'allow_create_channel', label: '创建广播频道', desc: '关闭后隐藏新建频道入口，普通用户无法建频道', category: 'social' },
  { key: 'allow_create_poll', label: '群内发起投票', desc: '关闭后隐藏附件菜单中的发起投票入口并拦截投票创建', category: 'social' },
  { key: 'allow_forum_topics', label: '论坛模式与多话题分区', desc: '关闭后禁止新建论坛群或新增讨论话题', category: 'social' },
  { key: 'allow_group_join_requests', label: '入群审核申请队列', desc: '关闭后禁止群主开启加群需审批功能与待审入群申请', category: 'social' },
  { key: 'allow_multi_invites', label: '多链接限时限次群邀请', desc: '关闭后禁止群管理创建额外的限次/限时分渠道邀请链接', category: 'social' },
  { key: 'allow_stories', label: '24 小时动态 (Stories 朋友圈)', desc: '关闭后隐藏顶部动态栏并禁止发布/浏览 24 小时动态', category: 'social' },
  { key: 'allow_shared_folders', label: '共享文件夹一键进多群', desc: '关闭后禁止创建或通过共享文件夹链接批量加入多群', category: 'social' },
  { key: 'allow_channel_stats', label: '频道/大群数据统计看板', desc: '关闭后隐藏群组与频道数据图表统计入口，后端 403 拦截', category: 'social' },

  // 4. Profile, History & Retention Audit (7)
  { key: 'allow_change_profile', label: '修改个人昵称与简介', desc: '关闭后普通用户锁定昵称与简介，防止冒充客服/管理员', category: 'profile' },
  { key: 'allow_change_avatar', label: '更换个人头像', desc: '关闭后禁止上传或更换个人头像，防止违规图片或冒充头像', category: 'profile' },
  { key: 'allow_change_username', label: '修改用户名 (@username)', desc: '关闭后禁止普通用户自助修改唯一用户名标识', category: 'profile' },
  { key: 'allow_pin_messages', label: '置顶 / 取消置顶消息', desc: '关闭后隐藏消息置顶入口，后端拦截置顶与取消置顶操作', category: 'profile' },
  { key: 'allow_clear_history', label: '清空 / 删除聊天历史记录', desc: '合规留痕开关：关闭后禁止普通用户清空聊天记录或删除整个会话', category: 'profile' },
  { key: 'allow_saved_messages', label: '个人收藏夹（自聊存储）', desc: '关闭后禁用「收藏夹 (Saved Messages)」自聊消息存储', category: 'profile' },
  { key: 'allow_global_search', label: '全局搜索消息与公开对象', desc: '关闭后禁止全局检索用户、公开群组与跨会话历史消息', category: 'profile' },

  // 5. Security & Compliance (9)
  { key: 'allow_message_edit', label: '编辑已发送消息', desc: '关闭后隐藏消息右键「编辑」按钮，消息发出后不可修改', category: 'security' },
  {
    key: 'allow_message_recall',
    label: '消息防撤回模式',
    desc: '支持三档精准防撤回模式（隐藏普通成员撤回按钮 / 允许撤回但留痕防撤回 / 允许正常撤回），切换后全四端秒级生效',
    category: 'security',
    defaultBadge: '三档防撤回策略',
  },
  { key: 'allow_forward_messages', label: '转发消息到其他会话', desc: '关闭后隐藏单选/多选转发按钮，全端与后端禁止转发', category: 'security' },
  { key: 'allow_media_download', label: '本地保存/导出媒体与文件', desc: '关闭后禁止另存图片/视频/文件，安卓端自动启用防截屏 FLAG_SECURE', category: 'security' },
  { key: 'allow_auto_delete', label: '阅后即焚定时自动清理', desc: '关闭后禁止设置会话定时自毁策略', category: 'security' },
  { key: 'allow_user_reports', label: '用户违规举报入口', desc: '关闭后禁止普通用户提交消息/群组举报，后端返回 403', category: 'security' },
  { key: 'allow_user_register', label: '登录页开放「注册新号」', desc: '关闭后客户端与网页登录页立即隐藏注册入口，后端拒绝自助注册', category: 'security' },
  { key: 'global_protect_content', label: '全局内容防转发与零本地缓存', desc: '开启后强制全站禁止转发、另存、截屏，并清空客户端离线缓存', category: 'security', dangerWhenOn: true },
  { key: 'allow_multi_account', label: '单客户端多账号切换', desc: '关闭后隐藏侧边栏「添加账号」入口，每端仅限单账号登录', category: 'security' },
];

const CATEGORIES: {
  id: CategoryId;
  title: string;
  subtitle: string;
  icon: React.ReactNode;
}[] = [
  { id: 'media', title: '媒体、协作与输入控制', subtitle: '图片、原图、文件、语音、视频、贴纸、GIF 搜索、待办清单、快捷回复与翻译', icon: <ImageIcon className="w-4 h-4 text-sky-400" /> },
  { id: 'calls', title: '音视频通话与实时状态', subtitle: '1v1 语音通话三档策略、视频/群通话、屏幕共享、在线状态与已读回执', icon: <PhoneCall className="w-4 h-4 text-indigo-400" /> },
  { id: 'social', title: '社交关系与群防挖人', subtitle: '加好友、陌生人私聊、群成员可见性、群邀请链接、建群/频道与动态', icon: <Users className="w-4 h-4 text-emerald-400" /> },
  { id: 'profile', title: '个人资料与留痕审计', subtitle: '改昵称、改头像、改用户名、置顶消息、清空历史、收藏夹与全局搜索', icon: <UserCog className="w-4 h-4 text-cyan-400" /> },
  { id: 'security', title: '安全合规与权限边界', subtitle: '编辑、撤回、转发、媒体下载、举报、注册入口、多账号与全局防泄密', icon: <Lock className="w-4 h-4 text-amber-400" /> },
];

export default function FeatureFlagsPage({
  client,
  onJumpToPolicies,
}: {
  client: AdminApiClient;
  onJumpToPolicies?: () => void;
}) {
  const [settings, setSettings] = useState<SystemSettings | null>(null);
  const [flags, setFlags] = useState<FeatureFlags>({ ...DEFAULT_FEATURE_FLAGS });
  const [voiceCallPolicy, setVoiceCallPolicy] = useState<VoiceCallPolicy>('admin_to_member');
  const [antiRecallMode, setAntiRecallMode] = useState<AntiRecallMode>('hide_member_revoke');
  const [adminBypass, setAdminBypass] = useState(true);
  const [translateUrl, setTranslateUrl] = useState('');
  const [translateKey, setTranslateKey] = useState('');
  const [translateModel, setTranslateModel] = useState('');
  const [query, setQuery] = useState('');
  const [savingKey, setSavingKey] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const savingRef = useRef(false);
  const toastTimerRef = useRef<number | null>(null);
  const [toast, setToast] = useState<{ type: 'ok' | 'err'; text: string } | null>(null);

  const isBusy = loading || savingKey !== null;

  const showToast = (text: string, type: 'ok' | 'err' = 'ok') => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast({ type, text });
    toastTimerRef.current = window.setTimeout(() => {
      setToast(null);
      toastTimerRef.current = null;
    }, type === 'err' ? 5000 : 3000);
  };

  useEffect(() => () => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
  }, []);

  const load = async () => {
    setLoading(true);
    setLoadError('');
    try {
      const res = await client.getSettings();
      const resolvedPolicy = resolveVoiceCallPolicy(res.settings);
      const resolvedAntiRecall = resolveAntiRecallMode(res.settings);
      setSettings(res.settings);
      setFlags({
        ...DEFAULT_FEATURE_FLAGS,
        ...(res.settings.features || {}),
        voice_call_policy: resolvedPolicy,
        anti_recall_mode: resolvedAntiRecall,
      });
      setVoiceCallPolicy(resolvedPolicy);
      setAntiRecallMode(resolvedAntiRecall);
      setAdminBypass(res.settings.admin_bypass_flags !== false);
      setTranslateUrl(res.settings.translate_api_url || '');
      setTranslateKey(res.settings.translate_api_key || '');
      setTranslateModel(res.settings.translate_model || '');
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '加载功能总控配置失败，请稍后重试');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  const persist = async (
    nextFlags: FeatureFlags,
    nextBypass: boolean,
    keyTag: string,
    label: string,
    translateOverride?: { translate_api_url: string; translate_api_key: string; translate_model: string },
    voicePolicyOverride?: VoiceCallPolicy,
    antiRecallModeOverride?: AntiRecallMode,
  ) => {
    if (savingRef.current || loading) return;
    savingRef.current = true;
    const effectiveVoicePolicy = voicePolicyOverride ?? voiceCallPolicy;
    const effectiveAntiRecallMode = antiRecallModeOverride ?? antiRecallMode;
    const syncedFlags: FeatureFlags = {
      ...nextFlags,
      voice_call_policy: effectiveVoicePolicy,
      allow_voice_call: effectiveVoicePolicy === 'all_users',
      anti_recall_mode: effectiveAntiRecallMode,
    };
    setSavingKey(keyTag);
    setFlags(syncedFlags);
    setVoiceCallPolicy(effectiveVoicePolicy);
    setAntiRecallMode(effectiveAntiRecallMode);
    setAdminBypass(nextBypass);
    try {
      const currentAntiRecallPolicy = settings?.anti_recall_policy;
      // Normalize anti_recall_policy when anti-recall protection is active so backend does not ignore it
      const normalizedAntiRecallPolicy =
        (effectiveAntiRecallMode === 'keep_with_notice' || effectiveAntiRecallMode === 'hide_member_revoke') &&
        (!currentAntiRecallPolicy || currentAntiRecallPolicy === 'disabled')
          ? 'all_users'
          : currentAntiRecallPolicy;
      // Send partial PATCH with ONLY FeatureFlagsPage-owned fields so PoliciesPage fields are never overwritten
      const patchPayload: Partial<SystemSettings> = {
        voice_call_policy: effectiveVoicePolicy,
        anti_recall_mode: effectiveAntiRecallMode,
        admin_bypass_flags: nextBypass,
        features: syncedFlags,
      };
      if (normalizedAntiRecallPolicy) {
        patchPayload.anti_recall_policy = normalizedAntiRecallPolicy;
      }
      if (translateOverride) {
        patchPayload.translate_api_url = translateOverride.translate_api_url;
        patchPayload.translate_api_key = translateOverride.translate_api_key;
        patchPayload.translate_model = translateOverride.translate_model;
      }
      const res = await client.updateSettings(patchPayload);
      const returnedPolicy = resolveVoiceCallPolicy(res.settings);
      const returnedAntiRecall = resolveAntiRecallMode(res.settings);
      setSettings(res.settings);
      setFlags({
        ...DEFAULT_FEATURE_FLAGS,
        ...(res.settings.features || {}),
        voice_call_policy: returnedPolicy,
        anti_recall_mode: returnedAntiRecall,
      });
      setVoiceCallPolicy(returnedPolicy);
      setAntiRecallMode(returnedAntiRecall);
      setAdminBypass(res.settings.admin_bypass_flags !== false);
      setTranslateUrl(res.settings.translate_api_url || '');
      setTranslateKey(res.settings.translate_api_key || '');
      setTranslateModel(res.settings.translate_model || '');
      showToast(`${label} — 已实时推送至 Web / EXE / Android / iOS 全部在线客户端`, 'ok');
    } catch (err) {
      showToast(`保存失败：${err instanceof Error ? err.message : '未知错误'}`, 'err');
      await load();
    } finally {
      savingRef.current = false;
      setSavingKey(null);
    }
  };

  const changeVoiceCallPolicy = (nextPolicy: VoiceCallPolicy) => {
    if (isBusy || nextPolicy === voiceCallPolicy) return;
    const opt = VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === nextPolicy);
    void persist(
      flags,
      adminBypass,
      'voice_call_policy',
      `1v1 语音通话策略已切换为「${opt?.shortLabel || nextPolicy}」`,
      undefined,
      nextPolicy,
    );
  };

  const changeAntiRecallMode = (nextMode: AntiRecallMode) => {
    if (isBusy || nextMode === antiRecallMode) return;
    const opt = ANTI_RECALL_MODE_OPTIONS.find((o) => o.value === nextMode);
    const nextFlags: FeatureFlags = {
      ...flags,
      allow_message_recall: true,
      anti_recall_mode: nextMode,
    };
    void persist(
      nextFlags,
      adminBypass,
      'anti_recall_mode',
      `防撤回模式已切换为「${opt?.shortLabel || nextMode}」`,
      undefined,
      undefined,
      nextMode,
    );
  };

  const toggleFlag = (item: FlagMeta) => {
    if (isBusy) return;
    const nextVal = !flags[item.key];
    const next = { ...flags, [item.key]: nextVal };
    void persist(next, adminBypass, item.key, `${item.label}已${nextVal ? '开启' : '关闭'}`);
  };

  const toggleCategory = (catId: CategoryId, enable: boolean) => {
    const next: FeatureFlags = { ...flags };
    for (const item of FLAG_CATALOG) {
      if (item.category !== catId) continue;
      if (item.key === 'allow_voice_call' || item.key === 'allow_message_recall') continue;
      if (item.dangerWhenOn) {
        next[item.key] = !enable;
      } else {
        next[item.key] = enable;
      }
    }
    if (catId === 'security') {
      next.allow_message_recall = enable;
    }
    const nextVoicePolicy: VoiceCallPolicy | undefined =
      catId === 'calls' ? (enable ? 'all_users' : 'disabled') : undefined;
    const nextAntiRecall: AntiRecallMode | undefined =
      catId === 'security' ? (enable ? 'allow_normal' : 'hide_member_revoke') : undefined;
    const cat = CATEGORIES.find((c) => c.id === catId);
    void persist(
      next,
      adminBypass,
      `cat_${catId}_${enable}`,
      `${cat?.title || catId}已一键${enable ? '全开' : '全关'}`,
      undefined,
      nextVoicePolicy,
      nextAntiRecall,
    );
  };

  const applyPresetAllOn = () => {
    const allOn: FeatureFlags = {
      ...DEFAULT_FEATURE_FLAGS,
      allow_add_contact: true,
      allow_stranger_dm: true,
      global_protect_content: false,
    };
    void persist(allOn, adminBypass, 'preset_all', '已恢复全功能标准全开模式', undefined, 'admin_to_member', 'hide_member_revoke');
  };

  const applyPresetAntiPoach = () => {
    const antiPoach: FeatureFlags = {
      ...DEFAULT_FEATURE_FLAGS,
      allow_add_contact: false,
      allow_stranger_dm: false,
      allow_view_group_members: false,
      allow_group_invite_link: false,
      allow_create_group: false,
      allow_create_channel: false,
      allow_change_profile: false,
      allow_change_avatar: false,
      allow_change_username: false,
      allow_global_search: false,
      global_protect_content: false,
    };
    void persist(antiPoach, adminBypass, 'preset_antipoach', '已切换商业防挖人运营模式', undefined, 'admin_to_member', 'hide_member_revoke');
  };

  const applyPresetStrict = () => {
    const strict: FeatureFlags = {
      ...DEFAULT_FEATURE_FLAGS,
      allow_send_original_image: false,
      allow_send_file: false,
      allow_voice_call: false,
      allow_video_call: false,
      allow_group_call: false,
      allow_screen_share: false,
      allow_add_contact: false,
      allow_stranger_dm: false,
      allow_view_group_members: false,
      allow_group_invite_link: false,
      allow_create_group: false,
      allow_create_channel: false,
      allow_change_profile: false,
      allow_change_avatar: false,
      allow_change_username: false,
      allow_clear_history: false,
      allow_global_search: false,
      allow_message_recall: false,
      allow_forward_messages: false,
      allow_media_download: false,
      allow_user_register: false,
      allow_multi_account: false,
      global_protect_content: true,
    };
    void persist(strict, adminBypass, 'preset_strict', '已切换一键高安全防泄密模式', undefined, 'disabled', 'hide_member_revoke');
  };

  const enabledCount = useMemo(
    () =>
      FLAG_CATALOG.filter((f) => {
        if (f.key === 'allow_voice_call') return voiceCallPolicy !== 'disabled';
        if (f.key === 'allow_message_recall') return antiRecallMode !== 'hide_member_revoke';
        return f.dangerWhenOn ? !flags[f.key] : flags[f.key];
      }).length,
    [flags, voiceCallPolicy, antiRecallMode],
  );

  const filteredByCategory = useMemo(() => {
    const q = query.trim().toLowerCase();
    return CATEGORIES.map((cat) => ({
      ...cat,
      items: FLAG_CATALOG.filter(
        (item) =>
          item.category === cat.id &&
          (!q ||
            item.label.toLowerCase().includes(q) ||
            item.desc.toLowerCase().includes(q) ||
            item.key.toLowerCase().includes(q)),
      ),
    })).filter((g) => g.items.length > 0);
  }, [query]);

  return (
    <div className="space-y-6">
      {loadError && (
        <div className="px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-xs flex items-center gap-2">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{loadError}</span>
        </div>
      )}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <ToggleRight className="w-5 h-5 text-sky-400" />
            <h2 className="text-xl font-bold text-white">全端功能总控开关（{FLAG_CATALOG.length} 项实时下发）</h2>
          </div>
          <p className="text-sm text-slate-400 mt-1">
            切换任意开关后，通过 WebSocket <code className="text-sky-400">config.updated</code> 与 MTProto{' '}
            <code className="text-sky-400">UpdateConfig</code> 秒级热生效到 Web / Windows EXE / Android / iOS 全端，同时后端双引擎强制拦截。
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            onClick={applyPresetAllOn}
            disabled={isBusy}
            className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
          >
            <RotateCcw className="w-3.5 h-3.5" />
            恢复标准全开
          </button>
          <button
            onClick={applyPresetAntiPoach}
            disabled={isBusy}
            className="px-3.5 py-2 rounded-xl bg-indigo-500/15 hover:bg-indigo-500/25 border border-indigo-500/30 text-indigo-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
          >
            <ShieldBan className="w-3.5 h-3.5" />
            商业防挖人运营模式
          </button>
          <button
            onClick={applyPresetStrict}
            disabled={isBusy}
            className="px-3.5 py-2 rounded-xl bg-amber-500/15 hover:bg-amber-500/25 border border-amber-500/30 text-amber-300 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
          >
            <ShieldAlert className="w-3.5 h-3.5" />
            一键高安全防泄密模式
          </button>
        </div>
      </div>

      {toast && (
        <div
          className={`flex items-center gap-2 px-4 py-3 rounded-xl text-sm border ${
            toast.type === 'err'
              ? 'bg-rose-500/15 border-rose-500/30 text-rose-200'
              : 'bg-sky-500/15 border-sky-500/30 text-sky-200'
          }`}
        >
          {toast.type === 'err' ? (
            <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          ) : (
            <CheckCircle2 className="w-4 h-4 text-sky-400 shrink-0" />
          )}
          <span>{toast.text}</span>
        </div>
      )}

      {/* Master Admin Bypass + Live Search Bar */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-4">
        <div className="lg:col-span-2 bg-slate-900/90 border border-slate-800 rounded-2xl p-4 flex items-center justify-between gap-4">
          <div className="flex items-start gap-3">
            <div className="w-10 h-10 rounded-xl bg-sky-500/15 border border-sky-500/30 flex items-center justify-center shrink-0">
              <ShieldCheck className="w-5 h-5 text-sky-400" />
            </div>
            <div>
              <div className="text-sm font-semibold text-white flex items-center gap-2">
                <span>管理员豁免功能限制</span>
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-slate-800 text-slate-300">
                  {adminBypass ? '已豁免' : '全员同受限制'}
                </span>
              </div>
              <p className="text-xs text-slate-400 mt-0.5">
                开启时，关闭下方任意功能仅限制普通用户，管理员与超级管理员仍可正常使用；关闭后管理员客户端也同步受限。
              </p>
            </div>
          </div>
          <button
            type="button"
            role="switch"
            aria-checked={adminBypass}
            disabled={isBusy}
            onClick={() => void persist(flags, !adminBypass, 'admin_bypass', `管理员豁免限制已${!adminBypass ? '开启' : '关闭'}`)}
            className={`relative inline-flex h-7 w-12 shrink-0 rounded-full transition-colors ${
              adminBypass ? 'bg-sky-500' : 'bg-slate-700'
            } ${isBusy ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
          >
            <span
              className={`inline-block h-5 w-5 transform rounded-full bg-white shadow transition-transform mt-1 ${
                adminBypass ? 'translate-x-6' : 'translate-x-1'
              }`}
            />
          </button>
        </div>

        <div className="bg-slate-900/90 border border-slate-800 rounded-2xl p-4 flex flex-col justify-between gap-2">
          <div className="flex items-center justify-between text-xs text-slate-400">
            <span className="inline-flex items-center gap-1.5">
              <Radio className="w-3.5 h-3.5 text-emerald-400 animate-pulse" />
              WS + MTProto 实时推送在线
            </span>
            <span className="text-slate-300 font-medium">
              标准功能已开 {enabledCount} / {FLAG_CATALOG.length}
            </span>
          </div>
          <div className="relative">
            <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
            <input
              type="text"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="搜索功能名称或英文键名..."
              className="w-full pl-9 pr-3 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-slate-100 placeholder-slate-500 focus:outline-none focus:border-sky-500"
            />
          </div>
        </div>
      </div>

      {/* Categorized 48 Toggle Cards across 5 Groups */}
      <div className="space-y-6">
        {filteredByCategory.map((group) => (
          <section key={group.id} className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3">
              <div className="flex items-center gap-2.5">
                {group.icon}
                <div>
                  <h3 className="text-sm font-semibold text-white">{group.title}</h3>
                  <p className="text-xs text-slate-500">{group.subtitle}</p>
                </div>
              </div>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={() => toggleCategory(group.id, true)}
                  className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-sky-600/30 hover:text-sky-200 text-slate-300 text-[11px] font-medium cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  本组全开
                </button>
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={() => toggleCategory(group.id, false)}
                  className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-rose-600/25 hover:text-rose-200 text-slate-300 text-[11px] font-medium cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  本组全关
                </button>
                <span className="text-xs text-slate-400 pl-1">{group.items.length} 项</span>
              </div>
            </div>

            <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-3.5">
              {group.items.map((item) => {
                if (item.key === 'allow_voice_call') {
                  return (
                    <div
                      key={item.key}
                      data-flag-key="voice_call_policy"
                      className="md:col-span-2 xl:col-span-3 p-4 rounded-xl border bg-indigo-500/5 border-indigo-500/30 space-y-3"
                    >
                      <div className="flex flex-wrap items-start justify-between gap-2">
                        <div>
                          <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                            <PhoneCall className="w-4 h-4 text-indigo-400" />
                            <span>{item.label}（三档权限策略）</span>
                            <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-indigo-500/20 text-indigo-300 border border-indigo-500/35">
                              {VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === voiceCallPolicy)?.shortLabel || voiceCallPolicy}
                            </span>
                          </div>
                          <code className="text-[11px] text-slate-500 block mt-0.5">voice_call_policy</code>
                        </div>
                        <span className="text-[11px] text-slate-400">
                          支持 Web / Windows / Android / iOS 四端语音互通与锁屏提醒上线
                        </span>
                      </div>

                      <div className="grid grid-cols-1 md:grid-cols-3 gap-2.5">
                        {VOICE_CALL_POLICY_OPTIONS.map((opt) => {
                          const selected = voiceCallPolicy === opt.value;
                          return (
                            <button
                              key={opt.value}
                              type="button"
                              disabled={isBusy}
                              data-voice-policy={opt.value}
                              onClick={() => changeVoiceCallPolicy(opt.value)}
                              className={`p-3 rounded-xl border text-left transition ${
                                selected
                                  ? 'bg-sky-500/15 border-sky-400/60 text-white shadow-sm shadow-sky-950/40'
                                  : 'bg-slate-950/75 border-slate-800 text-slate-400 hover:border-slate-700 hover:text-slate-200'
                              } ${isBusy ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                            >
                              <div className="flex items-center justify-between gap-2">
                                <span className="text-xs font-semibold leading-snug">{opt.label}</span>
                                {opt.badge && (
                                  <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 shrink-0">
                                    {opt.badge}
                                  </span>
                                )}
                              </div>
                              <p className="text-[11px] text-slate-400 mt-1.5 leading-relaxed">{opt.desc}</p>
                            </button>
                          );
                        })}
                      </div>
                    </div>
                  );
                }

                if (item.key === 'allow_message_recall') {
                  return (
                    <div
                      key={item.key}
                      data-flag-key="anti_recall_mode"
                      className="md:col-span-2 xl:col-span-3 p-4 rounded-xl border bg-amber-500/5 border-amber-500/30 space-y-3"
                    >
                      <div className="flex flex-wrap items-start justify-between gap-2">
                        <div>
                          <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                            <Lock className="w-4 h-4 text-amber-400" />
                            <span>{item.label}（三档防撤回策略）</span>
                            <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/20 text-amber-300 border border-amber-500/35">
                              {ANTI_RECALL_MODE_OPTIONS.find((o) => o.value === antiRecallMode)?.shortLabel || antiRecallMode}
                            </span>
                          </div>
                          <code className="text-[11px] text-slate-500 block mt-0.5">anti_recall_mode</code>
                        </div>
                        <span className="text-[11px] text-slate-400">
                          默认隐藏普通成员撤回按钮 · 管理员始终保留完整撤回权限
                        </span>
                      </div>

                      <div
                        role="radiogroup"
                        aria-label="消息防撤回模式"
                        className="grid grid-cols-1 md:grid-cols-3 gap-2.5"
                      >
                        {ANTI_RECALL_MODE_OPTIONS.map((opt) => {
                          const selected = antiRecallMode === opt.value;
                          return (
                            <label
                              key={opt.value}
                              data-anti-recall-mode={opt.value}
                              className={`flex items-start gap-2.5 p-3 rounded-xl border text-left transition ${
                                selected
                                  ? 'bg-emerald-500/15 border-emerald-400/60 text-white shadow-sm shadow-emerald-950/40'
                                  : 'bg-slate-950/75 border-slate-800 text-slate-400 hover:border-slate-700 hover:text-slate-200'
                              } ${isBusy ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                            >
                              <input
                                type="radio"
                                name="flags_anti_recall_mode"
                                value={opt.value}
                                checked={selected}
                                disabled={isBusy}
                                onChange={() => changeAntiRecallMode(opt.value)}
                                className="mt-0.5 accent-emerald-500 shrink-0"
                              />
                              <div className="min-w-0">
                                <div className="flex items-center justify-between gap-2 flex-wrap">
                                  <span className="text-xs font-semibold leading-snug text-white">{opt.label}</span>
                                  {opt.badge && (
                                    <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 shrink-0">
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
                    </div>
                  );
                }

                const checked = Boolean(flags[item.key]);
                const activeColor = item.dangerWhenOn ? 'bg-amber-500' : 'bg-sky-500';
                return (
                  <div
                    key={item.key}
                    data-flag-key={item.key}
                    className={`p-4 rounded-xl border transition ${
                      checked
                        ? item.dangerWhenOn
                          ? 'bg-amber-500/10 border-amber-500/30'
                          : 'bg-slate-950/90 border-slate-800'
                        : 'bg-slate-950/50 border-slate-800/60 opacity-85'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div className="min-w-0">
                        <div className="text-sm font-semibold text-white flex items-center gap-1.5 flex-wrap">
                          <span className="truncate">{item.label}</span>
                          {item.defaultBadge && (
                            <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 shrink-0">
                              {item.defaultBadge}
                            </span>
                          )}
                        </div>
                        <code className="text-[11px] text-slate-500 block mt-0.5">{item.key}</code>
                      </div>
                      <button
                        type="button"
                        role="switch"
                        aria-label={item.label}
                        aria-checked={checked}
                        disabled={isBusy}
                        onClick={() => toggleFlag(item)}
                        className={`relative inline-flex h-6 w-11 shrink-0 rounded-full transition-colors ${
                          checked ? activeColor : 'bg-slate-700'
                        } ${isBusy ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'}`}
                      >
                        <span
                          className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform mt-1 ${
                            checked ? 'translate-x-6' : 'translate-x-1'
                          }`}
                        />
                      </button>
                    </div>
                    <p className="text-xs text-slate-400 mt-2 leading-relaxed">{item.desc}</p>
                  </div>
                );
              })}
            </div>
          </section>
        ))}

        {filteredByCategory.length === 0 && (
          <div className="text-center py-12 text-sm text-slate-500 bg-slate-900/60 border border-slate-800 rounded-2xl">
            <Sparkles className="w-6 h-6 mx-auto mb-2 text-slate-600" />
            未找到匹配「{query}」的功能开关
          </div>
        )}
      </div>

      {/* Translation Engine Summary Card (full editor + live tester lives in 安全策略与邀请码) */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 flex flex-wrap items-center justify-between gap-4">
        <div className="flex items-start gap-3 min-w-0">
          <Languages className="w-5 h-5 text-sky-400 mt-0.5 shrink-0" />
          <div className="min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              <h3 className="text-sm font-semibold text-white">消息翻译引擎状态</h3>
              <span
                className={`px-2 py-0.5 rounded-full text-[11px] font-medium ${
                  translateUrl.trim()
                    ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                    : 'bg-slate-800 text-slate-300'
                }`}
              >
                {translateUrl.trim() ? '自定义 AI 上游引擎' : '内置零密钥引擎'}
              </span>
              {(settings?.translate_api_key_configured || translateKey.trim()) && (
                <span className="px-2 py-0.5 rounded-full text-[11px] font-medium bg-sky-500/15 text-sky-300 border border-sky-500/30">
                  API Key 已配置
                </span>
              )}
              {translateModel.trim() && (
                <code className="text-[11px] text-slate-400">{translateModel.trim()}</code>
              )}
            </div>
            <p className="text-xs text-slate-400 mt-1">
              翻译引擎密钥配置、模型选择与实时连通性测试已统一收口至「安全策略与邀请码」页面，避免重复配置冲突。
            </p>
          </div>
        </div>
        {onJumpToPolicies && (
          <button
            type="button"
            onClick={onJumpToPolicies}
            className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer shrink-0"
          >
            <Languages className="w-3.5 h-3.5" />
            前往配置与实时测试
          </button>
        )}
      </div>
    </div>
  );
}
