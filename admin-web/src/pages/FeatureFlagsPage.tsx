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
  Film,
  Save,
} from 'lucide-react';
import {
  AdminApiClient,
  AntiRecallMode,
  DEFAULT_FEATURE_FLAGS,
  FeatureFlags,
  SystemSettings,
  VoiceCallPolicy,
} from '../api';
import ConfirmActionModal from '../components/ConfirmActionModal';

type FlagKey = Exclude<
  keyof FeatureFlags,
  'voice_call_policy' | 'anti_recall_mode' | 'enable_screenshot_notify'
>;
type CatalogFlagKey = FlagKey | 'enable_screenshot_notify';
type CategoryId = 'media' | 'calls' | 'social' | 'profile' | 'security';

interface FlagMeta {
  key: CatalogFlagKey;
  aliases?: string[];
  label: string;
  desc: string;
  category: CategoryId;
  dangerWhenOn?: boolean;
  defaultBadge?: string;
  globalNonBypass?: boolean;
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
  // 1. Media & Input (18)
  { key: 'allow_send_image', label: '发送图片与相册', desc: '关闭后隐藏附件与拖拽图片上传，全端与后端拒绝图片消息', category: 'media' },
  { key: 'allow_send_original_image', label: '原图无损发送', desc: '关闭后禁止以原图文件形式发送图片，仅保留标准压缩图', category: 'media' },
  { key: 'allow_send_file', label: '发送文档与文件', desc: '关闭后隐藏文件发送按钮，后端拦截文档类上传与投递', category: 'media' },
  { key: 'allow_send_voice', label: '语音消息录制', desc: '关闭后隐藏输入框麦克风录制按钮，拦截语音消息', category: 'media' },
  {
    key: 'allow_voice_transcription',
    label: '语音/视频消息转文字 (AI)',
    desc: '默认关闭，全局生效不豁免（含管理员）；开启后调用 AI 转写语音与圆形短视频消息内容',
    category: 'media',
    defaultBadge: '默认全局关闭',
    globalNonBypass: true,
  },
  { key: 'allow_send_video', label: '发送视频消息', desc: '关闭后禁止上传与发送常规视频文件消息（圆形短视频由下方开关独立管控）', category: 'media' },
  { key: 'allow_video_notes', label: '圆形短视频消息', desc: '独立管控圆形即时短视频消息录制与投递，关闭后不影响常规视频发送', category: 'media' },
  {
    key: 'allow_location_share',
    label: '发送位置与实时定位',
    desc: '默认关闭；开启后允许发送静态位置、实时定位与地点商户卡片，关闭后隐藏位置发送入口并由后端拦截位置消息',
    category: 'media',
    defaultBadge: '默认关闭',
  },
  {
    key: 'allow_contact_share',
    label: '发送联系人名片',
    desc: '默认关闭；开启后允许在会话中分享联系人名片卡片，关闭后隐藏名片发送入口并拦截名片消息，防止私下扩散联系方式',
    category: 'media',
    defaultBadge: '默认关闭',
  },
  {
    key: 'allow_cloud_drafts',
    label: '云端草稿跨端同步',
    desc: '默认开启；自动在 Web / Windows / Android / iOS 多设备间同步未发送的会话草稿，关闭后仅本地保留并拦截云端草稿读写',
    category: 'media',
  },
  { key: 'allow_message_effects', label: '消息全屏动画特效', desc: '控制 6 种全屏发送动画特效（❤️🔥🎉👍👎💩），关闭后隐藏特效面板并拦截发送', category: 'media' },
  { key: 'allow_scheduled_messages', label: '定时发送消息', desc: '控制创建与定时投递消息，关闭后隐藏定时发送入口并拦截服务端定时排期', category: 'media' },
  {
    key: 'allow_repeat_scheduled',
    aliases: ['schedule', 'repeat', '定时', '周期', '静默'],
    label: '周期重复定时消息',
    desc: '默认开启；支持按每日/每周/每两周/每月/每年周期自动续发定时消息及静默定时投递（单人活跃上限 20 个），关闭后仅保留普通单次定时',
    category: 'media',
  },
  { key: 'allow_stickers_and_gif', label: '动态贴纸与表情包', desc: '关闭后隐藏贴纸/表情面板入口并拦截贴纸发送', category: 'media' },
  { key: 'allow_gif_search', label: '内置零墙 GIF 动图搜索', desc: '关闭后禁止搜索与收藏动图，后端拒绝 GIF 搜索与保存', category: 'media' },
  { key: 'allow_message_translate', label: '单条消息一键翻译', desc: '关闭后禁止右键翻译消息，后端返回 403 拒绝翻译请求', category: 'media' },
  {
    key: 'allow_ai_tools',
    aliases: ['ai', 'summarize', 'compose', '摘要', '写作', '润色'],
    label: '私服 AI 摘要与写作工具',
    desc: '默认关闭，全局生效不豁免（含管理员）；需在安全策略页配置私服 OpenAI 兼容模型（或启用留空复用翻译模型）后手动开启，支持长文 AI 摘要与输入框 AI 写作润色',
    category: 'media',
    defaultBadge: '默认全局关闭',
    globalNonBypass: true,
  },
  { key: 'allow_link_preview', label: '网页链接富卡片预览', desc: '关闭后不再抓取并展示外部网页标题/封面预览', category: 'media' },
  { key: 'allow_todo_lists', label: '群内协作待办清单 (TodoList)', desc: '关闭后隐藏附件菜单待办清单入口，后端禁止创建与勾选', category: 'media' },
  { key: 'allow_quick_replies', label: '客服/个人快捷回复短语库', desc: '关闭后禁止新建或调用 /快捷短语模板，后端 403 拦截', category: 'media' },

  // 2. Calls & Presence (9)
  {
    key: 'allow_voice_call',
    aliases: ['voice_call_policy'],
    label: '1v1 加密语音通话',
    desc: '支持三档精准策略（仅管理员可呼叫普通用户提醒上线 / 全员关闭 / 全员开放），切换后实时热生效至全四端',
    category: 'calls',
    defaultBadge: '三档权限策略',
    globalNonBypass: true,
  },
  {
    key: 'allow_video_call',
    label: '1v1 高清视频通话',
    desc: '默认全局隐藏，含管理员；开启后四端实时生效，关闭后全端隐藏视频通话入口并拦截呼叫信令',
    category: 'calls',
    defaultBadge: '默认全局隐藏',
    globalNonBypass: true,
  },
  {
    key: 'allow_group_call',
    label: '多人语音/视频群通话',
    desc: '四端互通 Go Pion SFU 多人音视频群通话（默认关闭，全局生效不豁免含管理员；验收后可一键开启，单房上限 30 语音 / 9 视频屏享）',
    category: 'calls',
    defaultBadge: '默认全局隐藏',
    globalNonBypass: true,
  },
  {
    key: 'allow_group_call_comments',
    aliases: ['group call', 'comment', '弹幕', '群呼评论'],
    label: '群通话实时弹幕评论',
    desc: '默认开启；允许在多人音视频群通话中发送实时飘屏弹幕与表情互动（支持频控防刷与管理员删除），关闭后全端隐藏弹幕入口并拦截发送',
    category: 'calls',
  },
  {
    key: 'allow_screen_share',
    label: '通话屏幕共享',
    desc: '适用 Windows / Android / Web（iOS 单主包免扩展架构自动隐藏）；关闭后隐藏通话中的共享桌面/屏幕按钮',
    category: 'calls',
  },
  {
    key: 'allow_dice_games',
    label: '趣味表情/骰子/老虎机动画',
    desc: '控制 🎲🎯🏀⚽🎳🎰 互动游戏消息，关闭后禁止发送互动随机动画游戏并由后端拦截',
    category: 'calls',
  },
  { key: 'allow_typing_indicator', label: '对方正在输入提示', desc: '关闭后不再上报或推送「正在输入/录音」实时状态', category: 'calls' },
  { key: 'allow_online_presence', label: '在线状态与最后上线时间', desc: '关闭后全站隐藏绿点在线状态与最近活跃时间', category: 'calls' },
  { key: 'allow_read_receipts', label: '消息已读回执与已读名单', desc: '关闭后不再上报双勾已读状态与群消息已读人员列表', category: 'calls' },
  { key: 'allow_reactions', label: '消息快捷表情回应', desc: '关闭后隐藏消息气泡上的表情回应栏并禁止点赞回应', category: 'calls' },

  // 3. Social, Groups & Anti-Poaching (15)
  {
    key: 'allow_mini_apps',
    label: '小程序生态总开关',
    desc: '关闭后四端即时隐藏全部侧边栏/附件栏小程序入口并拦截启动，后端同步拒绝小程序列表与鉴权请求',
    category: 'social',
  },
  { key: 'allow_add_contact', label: '主动搜索与添加好友', desc: '默认开启：普通成员默认可互加好友，管理后台可一键关闭（关闭后仅管理员可添加成员或由邀请码自动加好友）', category: 'social', defaultBadge: '默认开启' },
  { key: 'allow_stranger_dm', label: '非好友 / 群内陌生人私聊', desc: '默认开启；关闭后普通成员禁止私聊非好友，仍可与已有好友及系统管理员客服正常私聊（防挖人可关闭）', category: 'social', defaultBadge: '默认开启' },
  { key: 'allow_view_group_members', label: '普通成员查看群成员列表', desc: '关闭后普通成员无法在群资料页查看群友名单，从根源阻断群内私加挖人', category: 'social' },
  { key: 'allow_group_invite_link', label: '普通成员查看/分享群邀请链接', desc: '关闭后普通成员无法导出或转发群组邀请链接，防私下拉人进群', category: 'social' },
  { key: 'allow_create_group', label: '创建普通群组', desc: '关闭后隐藏新建群聊入口，全端与后端禁止建群', category: 'social' },
  { key: 'allow_create_channel', label: '创建广播频道', desc: '关闭后隐藏新建频道入口，普通用户无法建频道', category: 'social' },
  {
    key: 'allow_channel_comments',
    label: '广播频道评论区与讨论组',
    desc: '默认开启；允许广播频道关联讨论组并开放帖子评论区互动，关闭后隐藏频道评论入口并拦截讨论组绑定与评论拉取',
    category: 'social',
  },
  { key: 'allow_create_poll', label: '群内发起投票', desc: '关闭后隐藏附件菜单中的发起投票入口并拦截投票创建', category: 'social' },
  {
    key: 'allow_poll_extensions',
    aliases: ['poll', '投票', '选项', '时间戳'],
    label: '超级投票增强',
    desc: '默认开启；支持最高 12 个选项、允许成员新增选项、禁改投、打乱顺序、截止前隐藏结果及真实投票时间戳，关闭后回退为基础投票模式',
    category: 'social',
  },
  { key: 'allow_forum_topics', label: '论坛模式与多话题分区', desc: '关闭后禁止新建论坛群或新增讨论话题', category: 'social' },
  { key: 'allow_group_join_requests', label: '入群审核申请队列', desc: '关闭后禁止群主开启加群需审批功能与待审入群申请', category: 'social' },
  {
    key: 'allow_welcome_messages',
    aliases: ['welcome', '欢迎', '新成员', 'ephemeral'],
    label: '入群欢迎消息',
    desc: '默认开启；允许群主/管理员配置最多 5 条新成员专属欢迎消息（仅入群本人可见），关闭后全端隐藏配置入口并停止自动投递',
    category: 'social',
  },
  {
    key: 'allow_member_tags',
    aliases: ['tag', 'rank', '标签', '头衔'],
    label: '群成员自定义标签',
    desc: '默认开启；允许群管理员及群内普通成员设置最长 16 字的专属群标签并在消息气泡展示（受群内自设标签权限与敏感词校验约束），关闭后全端隐藏编辑入口并拦截修改',
    category: 'social',
  },
  { key: 'allow_multi_invites', label: '多链接限时限次群邀请', desc: '关闭后禁止群管理创建额外的限次/限时分渠道邀请链接', category: 'social' },
  { key: 'allow_stories', label: '24 小时动态 (Stories 朋友圈)', desc: '关闭后隐藏顶部动态栏并禁止发布/浏览 24 小时动态', category: 'social' },
  { key: 'allow_shared_folders', label: '共享文件夹一键进多群', desc: '关闭后禁止创建或通过共享文件夹链接批量加入多群', category: 'social' },
  { key: 'allow_channel_stats', label: '频道/大群数据统计看板', desc: '关闭后隐藏群组与频道数据图表统计入口，后端 403 拦截', category: 'social' },

  // 4. Profile, History & Retention Audit (10)
  { key: 'allow_change_profile', label: '修改个人昵称与简介', desc: '关闭后普通用户锁定昵称与简介，防止冒充客服/管理员', category: 'profile' },
  { key: 'allow_change_avatar', label: '更换个人头像', desc: '关闭后禁止上传或更换个人头像，防止违规图片或冒充头像', category: 'profile' },
  { key: 'allow_video_avatar', label: '动态视频头像', desc: '独立管控动态视频头像上传与转码，关闭后不影响静态图片头像更换', category: 'profile' },
  { key: 'allow_change_username', label: '修改用户名 (@username)', desc: '关闭后禁止普通用户自助修改唯一用户名标识', category: 'profile' },
  { key: 'allow_chat_folders', label: '个人聊天分组文件夹', desc: '控制自建与编辑个人聊天分组文件夹，关闭后隐藏分组管理入口并拦截保存', category: 'profile' },
  { key: 'allow_chat_themes', label: '自定义聊天壁纸与主题', desc: '控制自定义上传壁纸与切换聊天主题配色，关闭后锁定系统默认主题与壁纸', category: 'profile' },
  { key: 'allow_pin_messages', label: '置顶 / 取消置顶消息', desc: '关闭后隐藏消息置顶入口，后端拦截置顶与取消置顶操作', category: 'profile' },
  { key: 'allow_clear_history', label: '清空 / 删除聊天历史记录', desc: '合规留痕开关：关闭后禁止普通用户清空聊天记录或删除整个会话', category: 'profile' },
  { key: 'allow_saved_messages', label: '个人收藏夹（自聊存储）', desc: '关闭后禁用「收藏夹 (Saved Messages)」自聊消息存储', category: 'profile' },
  { key: 'allow_global_search', label: '全局搜索消息与公开对象', desc: '关闭后禁止全局检索用户、公开群组与跨会话历史消息', category: 'profile' },

  // 5. Security & Compliance (12)
  { key: 'allow_message_edit', label: '编辑已发送消息', desc: '关闭后隐藏消息右键「编辑」按钮，消息发出后不可修改', category: 'security' },
  {
    key: 'allow_message_recall',
    aliases: ['anti_recall_mode', 'anti_recall_policy'],
    label: '消息防撤回模式',
    desc: '支持三档精准防撤回模式（隐藏普通成员撤回按钮 / 允许撤回但留痕防撤回 / 允许正常撤回），切换后全四端秒级生效',
    category: 'security',
    defaultBadge: '三档防撤回策略',
  },
  { key: 'allow_forward_messages', label: '转发消息到其他会话', desc: '关闭后隐藏单选/多选转发按钮，全端与后端禁止转发', category: 'security' },
  { key: 'allow_media_download', label: '本地保存/导出媒体与文件', desc: '关闭后禁止另存图片/视频/文件，安卓端自动启用防截屏 FLAG_SECURE', category: 'security' },
  {
    key: 'enable_screenshot_notify',
    label: '移动端私聊截屏提醒',
    desc: '普通用户在移动端（iOS / Android）1v1 私聊中截屏时，向对话双方发送不可删除的系统提醒；管理员截屏全程静默豁免，不留痕。',
    category: 'security',
    defaultBadge: '默认开启',
  },
  {
    key: 'allow_qr_login',
    label: '扫码跨设备快捷登录',
    desc: '控制桌面/网页扫码登录授权，关闭后隐藏跨设备扫码登录入口并拒绝扫码 Token 签发',
    category: 'security',
  },
  {
    key: 'allow_custom_proxy',
    label: '自定义代理与 MTProxy 接入',
    desc: '默认关闭，全局生效不豁免（含管理员）；开启后允许客户端手动配置 SOCKS5/HTTP/MTProxy 代理，关闭后隐藏代理入口并锁定私有受控路由',
    category: 'security',
    defaultBadge: '默认全局关闭',
    globalNonBypass: true,
  },
  { key: 'allow_auto_delete', label: '阅后即焚定时自动清理', desc: '关闭后禁止设置会话定时自毁策略', category: 'security' },
  { key: 'allow_user_reports', label: '用户违规举报入口', desc: '关闭后禁止普通用户提交消息/群组举报，后端返回 403', category: 'security' },
  { key: 'allow_user_register', label: '登录页开放「注册新号」', desc: '关闭后客户端与网页登录页立即隐藏注册入口，后端拒绝自助注册', category: 'security' },
  { key: 'global_protect_content', label: '全局内容防转发与零本地缓存', desc: '开启后强制全站禁止转发、另存、截屏，并清空客户端离线缓存', category: 'security', dangerWhenOn: true },
  { key: 'allow_multi_account', label: '单客户端多账号切换', desc: '关闭后隐藏侧边栏「添加账号」入口，每端仅限单账号登录', category: 'security' },
];

export const FEATURE_FLAG_COUNT = FLAG_CATALOG.length;

const CATEGORIES: {
  id: CategoryId;
  title: string;
  subtitle: string;
  icon: React.ReactNode;
}[] = [
  { id: 'media', title: '媒体、协作与输入控制', subtitle: '图片、原图、文件、位置/名片、云草稿、AI 语音转文字、私服 AI 摘要写作、圆形短视频、动画特效、周期定时消息、贴纸、GIF、待办、快捷回复与翻译', icon: <ImageIcon className="w-4 h-4 text-sky-400 shrink-0" /> },
  { id: 'calls', title: '音视频通话、互动与实时状态', subtitle: '1v1 语音三档策略、视频/SFU 群通话、群呼实时弹幕评论、屏幕共享、趣味骰子游戏、在线状态与已读回执', icon: <PhoneCall className="w-4 h-4 text-indigo-400 shrink-0" /> },
  { id: 'social', title: '小程序生态、社交与群防挖人', subtitle: '小程序总开关、加好友、陌生人私聊、群成员可见性与标签、入群欢迎消息、超级投票、群邀请链接、建群/频道、频道评论区与动态', icon: <Users className="w-4 h-4 text-emerald-400 shrink-0" /> },
  { id: 'profile', title: '个人资料、个性化与留痕审计', subtitle: '改昵称、动态视频头像、聊天分组、自定义主题壁纸、置顶消息、清空历史、收藏夹与全局搜索', icon: <UserCog className="w-4 h-4 text-cyan-400 shrink-0" /> },
  { id: 'security', title: '安全合规与权限边界', subtitle: '编辑、防撤回、转发、媒体下载、截屏提醒、扫码登录、自定义代理、举报、注册入口、多账号与全局防泄密', icon: <Lock className="w-4 h-4 text-amber-400 shrink-0" /> },
];

interface PendingPresetConfirm {
  title: string;
  description: string;
  confirmText: string;
  danger: boolean;
  keyTag: string;
  toastLabel: string;
  nextFlags: FeatureFlags;
  nextVoicePolicy?: VoiceCallPolicy;
  nextAntiRecall?: AntiRecallMode;
  nextEnableScreenshotNotify?: boolean;
  changes: { key: string; label: string; from: string; to: string }[];
}

function clampStoryInt(val: unknown, fallback: number, min: number, max: number): number {
  if (val === '' || val === null || val === undefined) return fallback;
  if (typeof val === 'string' && val.trim() === '') return fallback;
  const num = Number(val);
  if (!Number.isFinite(num)) return fallback;
  return Math.max(min, Math.min(max, Math.floor(num)));
}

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
  const [enableScreenshotNotify, setEnableScreenshotNotify] = useState(true);
  const [translateUrl, setTranslateUrl] = useState('');
  const [translateKey, setTranslateKey] = useState('');
  const [translateModel, setTranslateModel] = useState('');
  const [storyDailyLimit, setStoryDailyLimit] = useState('5');
  const [storyMaxVideoSec, setStoryMaxVideoSec] = useState('30');
  const [storyArchiveRetentionDays, setStoryArchiveRetentionDays] = useState('30');
  const [storyDefaultNoforwards, setStoryDefaultNoforwards] = useState(true);
  const [savingStoryPolicy, setSavingStoryPolicy] = useState(false);
  const [activeUserCount, setActiveUserCount] = useState<number | null>(null);
  const [pendingConfirm, setPendingConfirm] = useState<PendingPresetConfirm | null>(null);
  const [query, setQuery] = useState('');
  const [savingKey, setSavingKey] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const savingRef = useRef(false);
  const toastTimerRef = useRef<number | null>(null);
  const [toast, setToast] = useState<{ type: 'ok' | 'err'; text: string } | null>(null);

  const isBusy = loading || savingKey !== null || savingStoryPolicy;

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

  const syncStoryPolicyFromSettings = (s?: SystemSettings | null) => {
    setStoryDailyLimit(String(clampStoryInt(s?.story_daily_limit, 5, 1, 50)));
    setStoryMaxVideoSec(String(clampStoryInt(s?.story_max_video_sec, 30, 5, 120)));
    setStoryArchiveRetentionDays(String(clampStoryInt(s?.story_archive_retention_days, 30, 1, 365)));
    setStoryDefaultNoforwards(s?.story_default_noforwards !== false);
  };

  const applyServerSettings = (s: SystemSettings) => {
    const resolvedPolicy = resolveVoiceCallPolicy(s);
    const resolvedAntiRecall = resolveAntiRecallMode(s);
    const resolvedScreenshotNotify =
      s.enable_screenshot_notify !== undefined
        ? s.enable_screenshot_notify
        : s.features?.enable_screenshot_notify !== false;
    setSettings(s);
    setFlags({
      ...DEFAULT_FEATURE_FLAGS,
      ...(s.features || {}),
      voice_call_policy: resolvedPolicy,
      anti_recall_mode: resolvedAntiRecall,
      enable_screenshot_notify: resolvedScreenshotNotify,
    });
    setVoiceCallPolicy(resolvedPolicy);
    setAntiRecallMode(resolvedAntiRecall);
    setAdminBypass(s.admin_bypass_flags !== false);
    setEnableScreenshotNotify(resolvedScreenshotNotify);
    setTranslateUrl(s.translate_api_url || '');
    setTranslateKey(s.translate_api_key || '');
    setTranslateModel(s.translate_model || '');
    syncStoryPolicyFromSettings(s);
  };

  const load = async () => {
    setLoading(true);
    setLoadError('');
    try {
      const [res, dashRes] = await Promise.all([
        client.getSettings(),
        client.getDashboard().catch(() => null),
      ]);
      applyServerSettings(res.settings);
      if (dashRes?.stats) {
        setActiveUserCount(dashRes.stats.active_users ?? dashRes.stats.total_users ?? null);
      }
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '加载功能总控配置失败，请稍后重试');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [client]);

  // Incremental single-field/single-flag PATCH so concurrent admin tabs never clobber unrelated flags.
  const persistPatch = async (
    patchPayload: Partial<Omit<SystemSettings, 'features'>> & { features?: Partial<FeatureFlags> },
    keyTag: string,
    label: string,
    applyOptimistic: () => void,
  ) => {
    if (savingRef.current || loading) return;
    savingRef.current = true;
    setSavingKey(keyTag);
    applyOptimistic();
    try {
      const res = await client.updateSettings(patchPayload);
      applyServerSettings(res.settings);
      showToast(`${label} — 已实时推送至 Web / EXE / Android / iOS 全部在线客户端`, 'ok');
    } catch (err) {
      showToast(`保存失败：${err instanceof Error ? err.message : '未知错误'}`, 'err');
      await load();
    } finally {
      savingRef.current = false;
      setSavingKey(null);
    }
  };

  // Full-state persist retained exclusively for explicit presets (applyPreset*) and category bulk toggles (toggleCategory).
  const persist = async (
    nextFlags: FeatureFlags,
    nextBypass: boolean,
    keyTag: string,
    label: string,
    translateOverride?: { translate_api_url: string; translate_api_key: string; translate_model: string },
    voicePolicyOverride?: VoiceCallPolicy,
    antiRecallModeOverride?: AntiRecallMode,
    enableScreenshotNotifyOverride?: boolean,
  ) => {
    if (savingRef.current || loading) return;
    savingRef.current = true;
    const effectiveVoicePolicy = voicePolicyOverride ?? voiceCallPolicy;
    const effectiveAntiRecallMode = antiRecallModeOverride ?? antiRecallMode;
    const effectiveScreenshotNotify = enableScreenshotNotifyOverride ?? enableScreenshotNotify;
    // Guarantee allow_message_recall is never left stuck at false when recall is allowed
    // (allow_normal or keep_with_notice require allow_message_recall=true on backend & clients).
    const effectiveAllowMessageRecall =
      effectiveAntiRecallMode === 'allow_normal' || effectiveAntiRecallMode === 'keep_with_notice'
        ? true
        : nextFlags.allow_message_recall;
    const syncedFlags: FeatureFlags = {
      ...nextFlags,
      voice_call_policy: effectiveVoicePolicy,
      allow_voice_call: effectiveVoicePolicy === 'all_users',
      anti_recall_mode: effectiveAntiRecallMode,
      allow_message_recall: effectiveAllowMessageRecall,
      enable_screenshot_notify: effectiveScreenshotNotify,
    };
    setSavingKey(keyTag);
    setFlags(syncedFlags);
    setVoiceCallPolicy(effectiveVoicePolicy);
    setAntiRecallMode(effectiveAntiRecallMode);
    setAdminBypass(nextBypass);
    setEnableScreenshotNotify(effectiveScreenshotNotify);
    try {
      const currentAntiRecallPolicy = settings?.anti_recall_policy;
      // Keep anti_recall_policy aligned with anti_recall_mode:
      // - allow_normal => 'disabled' so recalled messages are genuinely removed
      // - hide_member_revoke / keep_with_notice => never 'disabled' (default 'all_users')
      const normalizedAntiRecallPolicy =
        effectiveAntiRecallMode === 'allow_normal'
          ? 'disabled'
          : !currentAntiRecallPolicy || currentAntiRecallPolicy === 'disabled'
            ? 'all_users'
            : currentAntiRecallPolicy;
      // Send partial PATCH with ONLY FeatureFlagsPage-owned fields so PoliciesPage fields are never overwritten
      const patchPayload: Partial<SystemSettings> = {
        voice_call_policy: effectiveVoicePolicy,
        anti_recall_mode: effectiveAntiRecallMode,
        admin_bypass_flags: nextBypass,
        enable_screenshot_notify: effectiveScreenshotNotify,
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
      applyServerSettings(res.settings);
      showToast(`${label} — 已实时推送至 Web / EXE / Android / iOS 全部在线客户端`, 'ok');
    } catch (err) {
      showToast(`保存失败：${err instanceof Error ? err.message : '未知错误'}`, 'err');
      await load();
    } finally {
      savingRef.current = false;
      setSavingKey(null);
    }
  };

  const saveStoryQuotaPolicy = async () => {
    if (isBusy) return;
    const dailyLimit = clampStoryInt(storyDailyLimit, 5, 1, 50);
    const maxVideoSec = clampStoryInt(storyMaxVideoSec, 30, 5, 120);
    const retentionDays = clampStoryInt(storyArchiveRetentionDays, 30, 1, 365);
    setSavingStoryPolicy(true);
    try {
      const res = await client.updateSettings({
        story_daily_limit: dailyLimit,
        story_max_video_sec: maxVideoSec,
        story_archive_retention_days: retentionDays,
        story_default_noforwards: storyDefaultNoforwards,
      });
      setSettings(res.settings);
      syncStoryPolicyFromSettings(res.settings);
      showToast('动态（Stories）发布配额与存储治理策略已保存并实时同步至全四端', 'ok');
    } catch (err) {
      showToast(`保存动态策略失败：${err instanceof Error ? err.message : '未知错误'}`, 'err');
    } finally {
      setSavingStoryPolicy(false);
    }
  };

  const buildDiffItems = (
    nextFlags: FeatureFlags,
    nextVoicePolicy?: VoiceCallPolicy,
    nextAntiRecall?: AntiRecallMode,
    nextEnableScreenshotNotify?: boolean,
  ): { key: string; label: string; from: string; to: string }[] => {
    const out: { key: string; label: string; from: string; to: string }[] = [];
    const targetVoice = nextVoicePolicy ?? voiceCallPolicy;
    const targetAntiRecall = nextAntiRecall ?? antiRecallMode;
    const targetScreenshotNotify = nextEnableScreenshotNotify ?? enableScreenshotNotify;
    if (targetVoice !== voiceCallPolicy) {
      const fromLabel = VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === voiceCallPolicy)?.shortLabel || voiceCallPolicy;
      const toLabel = VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === targetVoice)?.shortLabel || targetVoice;
      out.push({ key: 'voice_call_policy', label: '1v1 语音通话策略', from: fromLabel, to: toLabel });
    }
    if (targetAntiRecall !== antiRecallMode) {
      const fromLabel = ANTI_RECALL_MODE_OPTIONS.find((o) => o.value === antiRecallMode)?.shortLabel || antiRecallMode;
      const toLabel = ANTI_RECALL_MODE_OPTIONS.find((o) => o.value === targetAntiRecall)?.shortLabel || targetAntiRecall;
      out.push({ key: 'anti_recall_mode', label: '消息防撤回模式', from: fromLabel, to: toLabel });
    }
    for (const meta of FLAG_CATALOG) {
      if (meta.key === 'allow_voice_call' || meta.key === 'allow_message_recall') continue;
      if (meta.key === 'enable_screenshot_notify') {
        if (enableScreenshotNotify !== targetScreenshotNotify) {
          out.push({
            key: meta.key,
            label: meta.label,
            from: enableScreenshotNotify ? '开启' : '关闭',
            to: targetScreenshotNotify ? '开启' : '关闭',
          });
        }
        continue;
      }
      const cur = Boolean(flags[meta.key]);
      const nxt = Boolean(nextFlags[meta.key]);
      if (cur !== nxt) {
        out.push({
          key: meta.key,
          label: meta.label,
          from: cur ? '开启' : '关闭',
          to: nxt ? '开启' : '关闭',
        });
      }
    }
    return out;
  };

  const changeVoiceCallPolicy = (nextPolicy: VoiceCallPolicy) => {
    if (isBusy || nextPolicy === voiceCallPolicy) return;
    const opt = VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === nextPolicy);
    void persistPatch(
      { voice_call_policy: nextPolicy },
      'voice_call_policy',
      `1v1 语音通话策略已切换为「${opt?.shortLabel || nextPolicy}」`,
      () => {
        setVoiceCallPolicy(nextPolicy);
        setFlags((prev) => ({
          ...prev,
          voice_call_policy: nextPolicy,
          allow_voice_call: nextPolicy === 'all_users',
        }));
      },
    );
  };

  const changeAntiRecallMode = (nextMode: AntiRecallMode) => {
    if (isBusy) return;
    const needsRecallRepair =
      (nextMode === 'allow_normal' || nextMode === 'keep_with_notice') && !flags.allow_message_recall;
    if (nextMode === antiRecallMode && !needsRecallRepair) return;
    const opt = ANTI_RECALL_MODE_OPTIONS.find((o) => o.value === nextMode);
    const currentAntiRecallPolicy = settings?.anti_recall_policy;
    const normalizedAntiRecallPolicy =
      nextMode === 'allow_normal'
        ? 'disabled'
        : !currentAntiRecallPolicy || currentAntiRecallPolicy === 'disabled'
          ? 'all_users'
          : currentAntiRecallPolicy;
    void persistPatch(
      {
        anti_recall_mode: nextMode,
        anti_recall_policy: normalizedAntiRecallPolicy,
        features: {
          anti_recall_mode: nextMode,
          allow_message_recall: true,
        },
      },
      'anti_recall_mode',
      `防撤回模式已切换为「${opt?.shortLabel || nextMode}」`,
      () => {
        setAntiRecallMode(nextMode);
        setFlags((prev) => ({
          ...prev,
          allow_message_recall: true,
          anti_recall_mode: nextMode,
        }));
      },
    );
  };

  const toggleFlag = (item: FlagMeta) => {
    if (isBusy) return;
    if (item.key === 'enable_screenshot_notify') {
      const nextVal = !enableScreenshotNotify;
      void persistPatch(
        { enable_screenshot_notify: nextVal },
        'enable_screenshot_notify',
        `${item.label}已${nextVal ? '开启' : '关闭'}`,
        () => {
          setEnableScreenshotNotify(nextVal);
          setFlags((prev) => ({ ...prev, enable_screenshot_notify: nextVal }));
        },
      );
      return;
    }
    const nextVal = !flags[item.key];
    void persistPatch(
      { features: { [item.key]: nextVal } },
      item.key,
      `${item.label}已${nextVal ? '开启' : '关闭'}`,
      () => {
        setFlags((prev) => ({ ...prev, [item.key]: nextVal }));
      },
    );
  };

  const toggleCategory = (catId: CategoryId, enable: boolean) => {
    if (isBusy) return;
    const next: FeatureFlags = { ...flags };
    for (const item of FLAG_CATALOG) {
      if (item.category !== catId) continue;
      if (
        item.key === 'allow_voice_call' ||
        item.key === 'allow_message_recall' ||
        item.key === 'enable_screenshot_notify'
      ) {
        continue;
      }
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
    const nextEnableScreenshotNotify: boolean | undefined =
      catId === 'security' ? enable : undefined;
    const cat = CATEGORIES.find((c) => c.id === catId);
    const changes = buildDiffItems(next, nextVoicePolicy, nextAntiRecall, nextEnableScreenshotNotify);
    setPendingConfirm({
      title: `确认将「${cat?.title || catId}」一键${enable ? '全开' : '全关'}`,
      description: `即将批量修改「${cat?.title || catId}」下的所有功能开关并实时推送至全四端在线客户端。`,
      confirmText: `确认本组${enable ? '全开' : '全关'}`,
      danger: !enable,
      keyTag: `cat_${catId}_${enable}`,
      toastLabel: `${cat?.title || catId}已一键${enable ? '全开' : '全关'}`,
      nextFlags: next,
      nextVoicePolicy,
      nextAntiRecall,
      nextEnableScreenshotNotify,
      changes,
    });
  };

  const applyPresetAllOn = () => {
    if (isBusy) return;
    // Defaults (70 boolean + 2 policies = 72 keys): global non-bypass calls/transcription/custom-proxy/ai_tools=false,
    // location/contact=false, cloud_drafts/channel_comments + 5 R29 IM flags=true, allow_message_recall=true, global_protect_content=false.
    const allOn: FeatureFlags = {
      ...DEFAULT_FEATURE_FLAGS,
      allow_add_contact: true,
      allow_stranger_dm: true,
      allow_voice_transcription: false,
      allow_voice_call: false,
      allow_video_call: false,
      allow_group_call: false,
      allow_mini_apps: true,
      allow_message_effects: true,
      allow_scheduled_messages: true,
      allow_video_avatar: true,
      allow_video_notes: true,
      allow_dice_games: true,
      allow_chat_folders: true,
      allow_chat_themes: true,
      allow_qr_login: true,
      allow_location_share: false,
      allow_contact_share: false,
      allow_custom_proxy: false,
      allow_cloud_drafts: true,
      allow_channel_comments: true,
      allow_welcome_messages: true,
      allow_member_tags: true,
      allow_poll_extensions: true,
      allow_repeat_scheduled: true,
      allow_group_call_comments: true,
      allow_ai_tools: false,
      allow_message_recall: true,
      global_protect_content: false,
      enable_screenshot_notify: true,
    };
    const changes = buildDiffItems(allOn, 'admin_to_member', 'hide_member_revoke', true);
    setPendingConfirm({
      title: '确认应用「恢复标准默认」预设',
      description: `将全站 ${FLAG_CATALOG.length} 项功能开关恢复为标准运营默认配置（保留管理员呼叫与默认防撤回保护；AI 语音转文字、私服 AI 工具、视频/群通话、位置/名片分享与自定义代理保持默认关闭，入群欢迎消息、成员标签、超级投票、周期定时与群呼弹幕保持默认开启），变更立即生效。`,
      confirmText: '确认恢复标准默认',
      danger: false,
      keyTag: 'preset_all',
      toastLabel: '已恢复全功能标准默认模式',
      nextFlags: allOn,
      nextVoicePolicy: 'admin_to_member',
      nextAntiRecall: 'hide_member_revoke',
      nextEnableScreenshotNotify: true,
      changes,
    });
  };

  const applyPresetAntiPoach = () => {
    if (isBusy) return;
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
      allow_video_avatar: false,
      allow_change_username: false,
      allow_global_search: false,
      allow_voice_transcription: false,
      allow_voice_call: false,
      allow_video_call: false,
      allow_group_call: false,
      allow_location_share: false,
      allow_contact_share: false,
      allow_custom_proxy: false,
      allow_cloud_drafts: true,
      allow_channel_comments: true,
      allow_welcome_messages: true,
      allow_member_tags: true,
      allow_poll_extensions: true,
      allow_repeat_scheduled: true,
      allow_group_call_comments: true,
      allow_ai_tools: false,
      allow_message_recall: true,
      global_protect_content: false,
      enable_screenshot_notify: true,
    };
    const changes = buildDiffItems(antiPoach, 'admin_to_member', 'hide_member_revoke', true);
    setPendingConfirm({
      title: '确认切换「商业防挖人运营模式」',
      description: '将统一关闭普通成员加好友、陌生人私聊、查看群成员、分享群邀请链接、发送位置/联系人名片、建群/频道、改资料/动态视频头像、自定义代理、私服 AI 工具及全局搜索等防挖人相关开关（保留云端草稿、频道评论区、欢迎消息与社群协作功能）。',
      confirmText: '确认应用防挖人模式',
      danger: false,
      keyTag: 'preset_antipoach',
      toastLabel: '已切换商业防挖人运营模式',
      nextFlags: antiPoach,
      nextVoicePolicy: 'admin_to_member',
      nextAntiRecall: 'hide_member_revoke',
      nextEnableScreenshotNotify: true,
      changes,
    });
  };

  const applyPresetStrict = () => {
    if (isBusy) return;
    const strict: FeatureFlags = {
      ...DEFAULT_FEATURE_FLAGS,
      allow_send_original_image: false,
      allow_send_file: false,
      allow_voice_transcription: false,
      allow_mini_apps: false,
      allow_qr_login: false,
      allow_voice_call: false,
      allow_video_call: false,
      allow_group_call: false,
      allow_screen_share: false,
      allow_location_share: false,
      allow_contact_share: false,
      allow_custom_proxy: false,
      allow_cloud_drafts: false,
      allow_channel_comments: false,
      allow_welcome_messages: false,
      allow_member_tags: false,
      allow_poll_extensions: false,
      allow_repeat_scheduled: false,
      allow_group_call_comments: false,
      allow_ai_tools: false,
      allow_add_contact: false,
      allow_stranger_dm: false,
      allow_view_group_members: false,
      allow_group_invite_link: false,
      allow_create_group: false,
      allow_create_channel: false,
      allow_change_profile: false,
      allow_change_avatar: false,
      allow_video_avatar: false,
      allow_change_username: false,
      allow_clear_history: false,
      allow_global_search: false,
      allow_message_recall: false,
      allow_forward_messages: false,
      allow_media_download: false,
      allow_user_register: false,
      allow_multi_account: false,
      global_protect_content: true,
      enable_screenshot_notify: true,
    };
    const changes = buildDiffItems(strict, 'disabled', 'hide_member_revoke', true);
    setPendingConfirm({
      title: '确认切换「一键高安全防泄密模式」',
      description: '高危全局管控 preset：将立即开启全站防转发/防截屏/零本地缓存，并关闭转发、下载、通话、位置/名片、云端草稿、频道评论、欢迎消息、成员标签、超级投票、周期定时、群呼弹幕、私服 AI 工具、自定义代理、小程序、扫码登录、AI 转文字、注册、多账号与防挖人相关能力！',
      confirmText: '确认开启高安全防泄密',
      danger: true,
      keyTag: 'preset_strict',
      toastLabel: '已切换一键高安全防泄密模式',
      nextFlags: strict,
      nextVoicePolicy: 'disabled',
      nextAntiRecall: 'hide_member_revoke',
      nextEnableScreenshotNotify: true,
      changes,
    });
  };

  const executePendingConfirm = async () => {
    if (!pendingConfirm) return;
    const target = pendingConfirm;
    setPendingConfirm(null);
    await persist(
      target.nextFlags,
      adminBypass,
      target.keyTag,
      target.toastLabel,
      undefined,
      target.nextVoicePolicy,
      target.nextAntiRecall,
      target.nextEnableScreenshotNotify,
    );
  };

  const enabledCount = useMemo(
    () =>
      FLAG_CATALOG.filter((f) => {
        if (f.key === 'allow_voice_call') return voiceCallPolicy !== 'disabled';
        if (f.key === 'allow_message_recall') return antiRecallMode !== 'hide_member_revoke';
        if (f.key === 'enable_screenshot_notify') return enableScreenshotNotify;
        return f.dangerWhenOn ? !flags[f.key] : flags[f.key];
      }).length,
    [flags, voiceCallPolicy, antiRecallMode, enableScreenshotNotify],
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
            item.key.toLowerCase().includes(q) ||
            (item.aliases || []).some((a) => a.toLowerCase().includes(q))),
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
            恢复标准默认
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
          <div className="flex items-start gap-3 min-w-0">
            <div className="w-10 h-10 rounded-xl bg-sky-500/15 border border-sky-500/30 flex items-center justify-center shrink-0">
              <ShieldCheck className="w-5 h-5 text-sky-400" />
            </div>
            <div className="min-w-0">
              <div className="text-sm font-semibold text-white flex flex-wrap items-center gap-2">
                <span>管理员豁免功能限制</span>
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-slate-800 text-slate-300 whitespace-nowrap shrink-0">
                  {adminBypass ? '已豁免' : '全员同受限制'}
                </span>
              </div>
              <p className="text-xs text-slate-400 mt-0.5">
                开启时，关闭下方任意功能仅限制普通用户，管理员与超级管理员仍可正常使用（语音/视频/群通话、AI 转文字、私服 AI 工具与自定义代理等全局开关除外）；关闭后管理员客户端也同步受限。
              </p>
            </div>
          </div>
          <button
            type="button"
            role="switch"
            aria-checked={adminBypass}
            disabled={isBusy}
            onClick={() => {
              const nextBypass = !adminBypass;
              void persistPatch(
                { admin_bypass_flags: nextBypass },
                'admin_bypass',
                `管理员豁免限制已${nextBypass ? '开启' : '关闭'}`,
                () => setAdminBypass(nextBypass),
              );
            }}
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
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 text-xs text-slate-400">
            <span className="inline-flex items-center gap-1.5 whitespace-nowrap shrink-0">
              <Radio className="w-3.5 h-3.5 text-emerald-400 animate-pulse shrink-0" />
              WS + MTProto 实时推送在线
            </span>
            <span className="text-slate-300 font-medium whitespace-nowrap shrink-0">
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

      {/* Categorized 70 Toggle Cards across 5 Groups */}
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
              <div className="flex flex-wrap items-center gap-2 shrink-0">
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={() => toggleCategory(group.id, true)}
                  className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-sky-600/30 hover:text-sky-200 text-slate-300 text-[11px] font-medium whitespace-nowrap shrink-0 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  本组全开
                </button>
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={() => toggleCategory(group.id, false)}
                  className="px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-rose-600/25 hover:text-rose-200 text-slate-300 text-[11px] font-medium whitespace-nowrap shrink-0 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  本组全关
                </button>
                <span className="text-xs text-slate-400 pl-1 whitespace-nowrap shrink-0">{group.items.length} 项</span>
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
                        <div className="min-w-0">
                          <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                            <PhoneCall className="w-4 h-4 text-indigo-400 shrink-0" />
                            <span>{item.label}（三档权限策略）</span>
                            <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-indigo-500/20 text-indigo-300 border border-indigo-500/35 whitespace-nowrap shrink-0">
                              {VOICE_CALL_POLICY_OPTIONS.find((o) => o.value === voiceCallPolicy)?.shortLabel || voiceCallPolicy}
                            </span>
                            {item.globalNonBypass && (
                              <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/15 text-amber-300 border border-amber-500/35 whitespace-nowrap shrink-0">
                                全局不豁免
                              </span>
                            )}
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
                                  <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 whitespace-nowrap shrink-0">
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
                        <div className="min-w-0">
                          <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                            <Lock className="w-4 h-4 text-amber-400 shrink-0" />
                            <span>{item.label}（三档防撤回策略）</span>
                            <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/20 text-amber-300 border border-amber-500/35 whitespace-nowrap shrink-0">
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
                                    <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 whitespace-nowrap shrink-0">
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

                const checked =
                  item.key === 'enable_screenshot_notify'
                    ? enableScreenshotNotify
                    : Boolean(flags[item.key]);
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
                            <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 whitespace-nowrap shrink-0">
                              {item.defaultBadge}
                            </span>
                          )}
                          {item.globalNonBypass && (
                            <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/15 text-amber-300 border border-amber-500/35 whitespace-nowrap shrink-0">
                              全局不豁免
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

      {/* Stories Quota & Retention Policy Card */}
      <div
        data-testid="stories-quota-policy-card"
        className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 space-y-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-800/80 pb-3">
          <div className="flex items-start gap-2.5 min-w-0">
            <Film className="w-5 h-5 text-emerald-400 mt-0.5 shrink-0" />
            <div className="min-w-0">
              <div className="text-sm font-semibold text-white flex items-center gap-2 flex-wrap">
                <span>动态（Stories）发布配额与防保存策略</span>
                <span className="px-2 py-0.5 rounded-full text-[11px] bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 whitespace-nowrap shrink-0">
                  每日 {storyDailyLimit} 条 · 视频上限 {storyMaxVideoSec}s · 归档留存 {storyArchiveRetentionDays} 天
                </span>
              </div>
              <p className="text-xs text-slate-400 mt-0.5">
                保存后即时写入服务端并同步下发至全四端 <code className="text-sky-400">help.getAppConfig</code> 与发布校验器。
              </p>
            </div>
          </div>
          <button
            type="button"
            data-testid="save-stories-quota-btn"
            disabled={isBusy}
            onClick={() => void saveStoryQuotaPolicy()}
            className="px-4 py-2 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50 whitespace-nowrap shrink-0"
          >
            <Save className="w-3.5 h-3.5" />
            {savingStoryPolicy ? '保存中…' : '保存动态配额策略'}
          </button>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-4 gap-3.5">
          <div className="p-3.5 rounded-xl bg-slate-950/75 border border-slate-800 space-y-2">
            <label htmlFor="ff-story-daily-limit" className="block text-xs font-semibold text-slate-200">
              每日发布上限（条/人/天）
            </label>
            <input
              id="ff-story-daily-limit"
              type="number"
              min={1}
              max={50}
              value={storyDailyLimit}
              onChange={(e) => setStoryDailyLimit(e.target.value)}
              onBlur={() => setStoryDailyLimit(String(clampStoryInt(storyDailyLimit, 5, 1, 50)))}
              className="w-full px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white focus:outline-none focus:border-emerald-500"
            />
            <div className="text-[11px] text-slate-500">默认 5 条/人/天，可调范围 1–50</div>
          </div>

          <div className="p-3.5 rounded-xl bg-slate-950/75 border border-slate-800 space-y-2">
            <label htmlFor="ff-story-max-video-sec" className="block text-xs font-semibold text-slate-200">
              单条视频最大时长（秒）
            </label>
            <input
              id="ff-story-max-video-sec"
              type="number"
              min={5}
              max={120}
              value={storyMaxVideoSec}
              onChange={(e) => setStoryMaxVideoSec(e.target.value)}
              onBlur={() => setStoryMaxVideoSec(String(clampStoryInt(storyMaxVideoSec, 30, 5, 120)))}
              className="w-full px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white focus:outline-none focus:border-emerald-500"
            />
            <div className="text-[11px] text-slate-500">默认 30 秒，可调范围 5–120 秒</div>
          </div>

          <div className="p-3.5 rounded-xl bg-slate-950/75 border border-slate-800 space-y-2">
            <label htmlFor="ff-story-archive-days" className="block text-xs font-semibold text-slate-200">
              过期未置顶动态保留天数
            </label>
            <input
              id="ff-story-archive-days"
              type="number"
              min={1}
              max={365}
              value={storyArchiveRetentionDays}
              onChange={(e) => setStoryArchiveRetentionDays(e.target.value)}
              onBlur={() => setStoryArchiveRetentionDays(String(clampStoryInt(storyArchiveRetentionDays, 30, 1, 365)))}
              className="w-full px-3 py-2 bg-slate-900 border border-slate-700 rounded-xl text-sm font-mono text-white focus:outline-none focus:border-emerald-500"
            />
            <div className="text-[11px] text-amber-300/90">默认 30 天（1–365）；已置顶资料页动态不受自动清理影响</div>
          </div>

          <div className="p-3.5 rounded-xl bg-slate-950/75 border border-slate-800 flex flex-col justify-between gap-2">
            <div className="flex items-start justify-between gap-2">
              <div>
                <div className="text-xs font-semibold text-slate-200">默认开启防保存/防截屏</div>
                <code className="text-[10px] text-slate-500">story_default_noforwards</code>
              </div>
              <button
                type="button"
                role="switch"
                aria-label="发布动态默认开启防保存/防截屏"
                aria-checked={storyDefaultNoforwards}
                onClick={() => setStoryDefaultNoforwards((v) => !v)}
                className={`relative inline-flex h-6 w-11 shrink-0 rounded-full transition-colors cursor-pointer ${
                  storyDefaultNoforwards ? 'bg-emerald-500' : 'bg-slate-700'
                }`}
              >
                <span
                  className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform mt-1 ${
                    storyDefaultNoforwards ? 'translate-x-6' : 'translate-x-1'
                  }`}
                />
              </button>
            </div>
            <div className="text-[11px] text-slate-500 leading-relaxed">
              默认开启：四端发布新动态默认勾选禁止他人保存/截屏/转发。
            </div>
          </div>
        </div>
      </div>

      {/* Translation Engine Summary Card (full editor + live tester lives in 安全策略与邀请码) */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-5 flex flex-wrap items-center justify-between gap-4">
        <div className="flex items-start gap-3 min-w-0">
          <Languages className="w-5 h-5 text-sky-400 mt-0.5 shrink-0" />
          <div className="min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              <h3 className="text-sm font-semibold text-white">消息翻译引擎状态</h3>
              <span
                className={`px-2 py-0.5 rounded-full text-[11px] font-medium whitespace-nowrap shrink-0 ${
                  translateUrl.trim()
                    ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                    : 'bg-slate-800 text-slate-300'
                }`}
              >
                {translateUrl.trim() ? '自定义 AI 上游引擎' : '内置零密钥引擎'}
              </span>
              {(settings?.translate_api_key_configured || translateKey.trim()) && (
                <span className="px-2 py-0.5 rounded-full text-[11px] font-medium bg-sky-500/15 text-sky-300 border border-sky-500/30 whitespace-nowrap shrink-0">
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
            className="px-4 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold inline-flex items-center gap-1.5 cursor-pointer whitespace-nowrap shrink-0"
          >
            <Languages className="w-3.5 h-3.5" />
            前往配置与实时测试
          </button>
        )}
      </div>

      {/* Unified Preset / Bulk Toggle Confirmation Modal (D10) */}
      <ConfirmActionModal
        open={Boolean(pendingConfirm)}
        testId="feature-flags-preset-confirm-modal"
        title={pendingConfirm?.title || '确认批量修改开关'}
        description={pendingConfirm?.description || ''}
        confirmText={pendingConfirm?.confirmText || '确认应用'}
        danger={Boolean(pendingConfirm?.danger)}
        loading={savingKey !== null}
        impactSummary={
          pendingConfirm
            ? `影响范围：${
                adminBypass
                  ? '全站所有普通用户（管理员豁免已开启）'
                  : '全站所有用户（含管理员）'
              }${activeUserCount !== null ? ` · 当前活跃用户约 ${activeUserCount} 人` : ''} · 本次将变更 ${pendingConfirm.changes.length} 项配置`
            : undefined
        }
        details={
          pendingConfirm ? (
            pendingConfirm.changes.length > 0 ? (
              <div className="rounded-xl bg-slate-950 border border-slate-800 p-3 space-y-1.5 max-h-52 overflow-y-auto">
                <div className="text-[11px] font-semibold text-slate-400">
                  即将变更的具体开关（共 {pendingConfirm.changes.length} 项）：
                </div>
                {pendingConfirm.changes.map((ch) => (
                  <div
                    key={ch.key}
                    className="flex items-center justify-between gap-2 text-xs py-1 border-b border-slate-800/70 last:border-0"
                  >
                    <span className="text-slate-200 truncate">{ch.label}</span>
                    <span className="font-mono text-[11px] whitespace-nowrap shrink-0">
                      <span className="text-slate-500">{ch.from}</span>
                      <span className="mx-1 text-slate-600">→</span>
                      <span className={ch.to === '关闭' ? 'text-rose-300 font-semibold' : 'text-emerald-300 font-semibold'}>
                        {ch.to}
                      </span>
                    </span>
                  </div>
                ))}
              </div>
            ) : (
              <div className="rounded-xl bg-slate-950 border border-slate-800 px-3 py-2.5 text-xs text-slate-400">
                当前配置已与该预设完全一致，确认后将重新广播同步给全部在线客户端。
              </div>
            )
          ) : undefined
        }
        onConfirm={executePendingConfirm}
        onCancel={() => setPendingConfirm(null)}
      />
    </div>
  );
}

