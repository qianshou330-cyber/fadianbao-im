import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  Film,
  Search,
  RefreshCw,
  Trash2,
  Eye,
  Heart,
  Pin,
  Shield,
  Clock,
  Globe,
  Users,
  Lock,
  Image as ImageIcon,
  CheckCircle2,
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  X,
  Maximize2,
} from 'lucide-react';
import {
  AdminApiClient,
  AdminStoryItem,
  AdminStoryStatusFilter,
} from '../api';
import { isImeEvent } from '../ime';
import AuthorizedMedia from '../components/AuthorizedMedia';
import ConfirmActionModal from '../components/ConfirmActionModal';

const STATUS_TABS: { key: AdminStoryStatusFilter; label: string }[] = [
  { key: 'all', label: '全部' },
  { key: 'active', label: '活跃中' },
  { key: 'pinned', label: '资料页置顶' },
  { key: 'expired', label: '已过期' },
];

const PAGE_SIZE_OPTIONS = [12, 24, 50];

function formatDateTime(iso?: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN');
}

function formatDurationMs(ms?: number): string {
  if (!ms || ms <= 0) return '';
  const totalSec = Math.max(1, Math.round(ms / 1000));
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${mins}:${String(secs).padStart(2, '0')}`;
}

function privacyMeta(privacy?: string): { label: string; icon: React.ReactNode; tone: string } {
  const key = (privacy || 'everyone').toLowerCase();
  if (key === 'contacts') {
    return {
      label: '仅联系人',
      icon: <Users className="w-3 h-3" />,
      tone: 'bg-sky-500/15 text-sky-300 border-sky-500/30',
    };
  }
  if (key === 'close_friends') {
    return {
      label: '仅密友',
      icon: <Heart className="w-3 h-3" />,
      tone: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30',
    };
  }
  if (key === 'selected' || key === 'selected_contacts' || key === 'private') {
    return {
      label: '指定可见',
      icon: <Lock className="w-3 h-3" />,
      tone: 'bg-violet-500/15 text-violet-300 border-violet-500/30',
    };
  }
  return {
    label: '所有人可见',
    icon: <Globe className="w-3 h-3" />,
    tone: 'bg-slate-800 text-slate-300 border-slate-700',
  };
}

export default function StoriesModerationPage({ client }: { client: AdminApiClient }) {
  const [status, setStatus] = useState<AdminStoryStatusFilter>('all');
  const [queryInput, setQueryInput] = useState('');
  const [appliedQuery, setAppliedQuery] = useState('');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(24);
  const [stories, setStories] = useState<AdminStoryItem[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [errorMsg, setErrorMsg] = useState('');
  const [toast, setToast] = useState('');
  const [takedownTarget, setTakedownTarget] = useState<AdminStoryItem | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [lightboxStory, setLightboxStory] = useState<AdminStoryItem | null>(null);
  const toastTimerRef = useRef<number | null>(null);

  const showToast = useCallback((msg: string) => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    setToast(msg);
    toastTimerRef.current = window.setTimeout(() => {
      setToast('');
      toastTimerRef.current = null;
    }, 4000);
  }, []);

  useEffect(() => () => {
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
  }, []);

  const reqSeqRef = useRef(0);

  const load = useCallback(async () => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setErrorMsg('');
    try {
      const offset = (page - 1) * pageSize;
      const res = await client.listAdminStories({
        q: appliedQuery,
        status,
        limit: pageSize,
        offset,
      });
      if (seq !== reqSeqRef.current) return;
      setStories(res.stories || []);
      setTotal(res.total);
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setStories([]);
      setTotal(0);
      setErrorMsg(err instanceof Error ? err.message : '加载动态列表失败，请稍后重试');
    } finally {
      if (seq !== reqSeqRef.current) return;
      setLoading(false);
    }
  }, [client, appliedQuery, status, page, pageSize]);

  useEffect(() => {
    void load();
    return () => {
      reqSeqRef.current += 1;
    };
  }, [load]);

  const applySearch = () => {
    setPage(1);
    setAppliedQuery(queryInput.trim());
  };

  const clearSearch = () => {
    setQueryInput('');
    setAppliedQuery('');
    setPage(1);
  };

  const handleConfirmTakedown = async () => {
    if (!takedownTarget || deleting) return;
    const target = takedownTarget;
    setDeleting(true);
    setErrorMsg('');
    try {
      await client.deleteAdminStory(target.story_id);
      setTakedownTarget(null);
      if (lightboxStory?.story_id === target.story_id) {
        setLightboxStory(null);
      }
      showToast(
        `已强制下架「${target.nickname || target.username} (@${target.username})」的动态（#${target.story_id}），四端正在实时清除`,
      );
      if (stories.length === 1 && page > 1) {
        setPage((p) => Math.max(1, p - 1));
      } else {
        await load();
      }
    } catch (err) {
      setTakedownTarget(null);
      setErrorMsg(err instanceof Error ? err.message : '强制下架动态失败，请重试');
    } finally {
      setDeleting(false);
    }
  };

  const totalPages = Math.max(1, Math.ceil(total / pageSize));

  return (
    <div className="space-y-5" data-testid="stories-moderation-page">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <Film className="w-5 h-5 text-sky-400" />
            <h2 className="text-xl font-bold text-white">动态审核（全站 Stories 内容监管）</h2>
          </div>
          <p className="text-sm text-slate-400 mt-1">
            管理员无视隐私范围审阅全站活跃、资料页置顶与已过期动态；支持安全令牌预览图文/视频，并一键强制下架实时同步四端清除。
          </p>
        </div>

        <button
          type="button"
          onClick={() => void load()}
          disabled={loading}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-xs font-medium inline-flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
        >
          <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
          刷新列表
        </button>
      </div>

      {toast && (
        <div
          data-testid="stories-toast"
          className="flex items-center gap-2 px-4 py-3 rounded-xl bg-emerald-500/15 border border-emerald-500/30 text-emerald-200 text-sm"
        >
          <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
          <span>{toast}</span>
        </div>
      )}

      {errorMsg && (
        <div className="flex items-center gap-2 px-4 py-3 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-200 text-sm">
          <AlertCircle className="w-4 h-4 text-rose-400 shrink-0" />
          <span>{errorMsg}</span>
        </div>
      )}

      {/* Filter Bar */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl p-4 flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-1.5" data-testid="stories-status-tabs">
          {STATUS_TABS.map((t) => (
            <button
              key={t.key}
              type="button"
              data-story-status={t.key}
              onClick={() => {
                setStatus(t.key);
                setPage(1);
              }}
              className={`px-3.5 py-1.5 rounded-xl text-xs font-medium border transition cursor-pointer ${
                status === t.key
                  ? 'bg-sky-500/20 text-sky-300 border-sky-500/40'
                  : 'bg-slate-950/70 text-slate-400 border-slate-800 hover:text-slate-200'
              }`}
            >
              {t.label}
            </button>
          ))}
        </div>

        <div className="flex flex-wrap items-center gap-2 flex-1 max-w-md justify-end">
          <div className="relative flex-1 min-w-[210px]">
            <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
            <input
              type="text"
              data-testid="stories-search-input"
              value={queryInput}
              onChange={(e) => setQueryInput(e.target.value)}
              onKeyDown={(e) => {
                if (!isImeEvent(e) && e.key === 'Enter') {
                  applySearch();
                }
              }}
              placeholder="搜索发布人昵称 / @用户名 / 动态文案..."
              className="w-full pl-9 pr-8 py-2 bg-slate-950 border border-slate-800 rounded-xl text-xs text-white placeholder-slate-500 focus:outline-none focus:border-sky-500"
            />
            {queryInput && (
              <button
                type="button"
                aria-label="清空搜索"
                onClick={clearSearch}
                className="absolute right-2 top-1/2 -translate-y-1/2 p-1 text-slate-500 hover:text-white cursor-pointer"
              >
                <X className="w-3.5 h-3.5" />
              </button>
            )}
          </div>
          <button
            type="button"
            data-testid="stories-search-btn"
            onClick={applySearch}
            disabled={loading}
            className="px-3.5 py-2 rounded-xl bg-sky-600 hover:bg-sky-500 text-white text-xs font-semibold cursor-pointer disabled:opacity-50"
          >
            搜索
          </button>
          <span className="text-xs text-slate-400 whitespace-nowrap" data-testid="stories-total-count">
            共 <strong className="text-white">{total}</strong> 条
          </span>
        </div>
      </div>

      {/* Stories Card Grid */}
      {loading && stories.length === 0 ? (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {Array.from({ length: 6 }).map((_, idx) => (
            <div
              key={`story-sk-${idx}`}
              className="h-96 rounded-2xl bg-slate-900/60 border border-slate-800 animate-pulse"
            />
          ))}
        </div>
      ) : stories.length === 0 ? (
        <div className="bg-slate-900/70 border border-slate-800 rounded-2xl p-14 text-center space-y-2">
          <Film className="w-10 h-10 text-slate-600 mx-auto" />
          <div className="text-sm font-semibold text-slate-300">暂无符合条件的动态内容</div>
          <p className="text-xs text-slate-500">
            {appliedQuery || status !== 'all'
              ? '请尝试切换状态筛选或清空搜索关键词后重试。'
              : '当用户在 Web / Windows / Android / iOS 发布新动态后，将在此实时展示。'}
          </p>
        </div>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {stories.map((story) => {
            const isVideo = (story.media_type || '').toLowerCase() === 'video';
            const mediaSrc = story.media_url || story.media_file_id || story.thumb_url || '';
            const posterSrc = story.poster_url || story.thumb_url || '';
            const privacy = privacyMeta(story.privacy);
            const durationText = isVideo ? formatDurationMs(story.duration_ms) : '';
            const displayName = story.nickname || story.username || story.user_uid;
            const initials = (displayName || '?').slice(0, 1).toUpperCase();

            return (
              <article
                key={story.story_id}
                data-story-id={story.story_id}
                className="bg-slate-900/85 border border-slate-800 rounded-2xl overflow-hidden flex flex-col shadow-sm hover:border-slate-700/90 transition"
              >
                {/* Publisher Header */}
                <div className="px-4 py-3 border-b border-slate-800/80 flex items-center justify-between gap-2.5">
                  <div className="flex items-center gap-2.5 min-w-0">
                    <div className="w-9 h-9 rounded-full overflow-hidden bg-slate-800 border border-slate-700 shrink-0 flex items-center justify-center text-xs font-bold text-sky-300">
                      {story.avatar_url ? (
                        <AuthorizedMedia
                          client={client}
                          src={story.avatar_url}
                          kind="avatar"
                          alt={displayName}
                          className="w-full h-full object-cover"
                          fallback={<span>{initials}</span>}
                        />
                      ) : (
                        <span>{initials}</span>
                      )}
                    </div>
                    <div className="min-w-0">
                      <div className="text-sm font-semibold text-white truncate">{displayName}</div>
                      <div className="text-[11px] text-slate-400 truncate">
                        {story.username ? `@${story.username}` : story.user_uid}
                        <span className="text-slate-600 mx-1">·</span>
                        <code className="text-[10px] text-slate-500">#{story.story_id}</code>
                      </div>
                    </div>
                  </div>

                  <span
                    className={`px-2 py-0.5 rounded-full text-[10px] font-semibold border shrink-0 ${
                      story.is_expired
                        ? 'bg-slate-800 text-slate-400 border-slate-700'
                        : 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30'
                    }`}
                  >
                    {story.is_expired ? '已过期' : '活跃中'}
                  </span>
                </div>

                {/* Media Preview */}
                <div className="relative h-60 bg-slate-950 flex items-center justify-center overflow-hidden group">
                  {mediaSrc ? (
                    <AuthorizedMedia
                      client={client}
                      src={mediaSrc}
                      posterSrc={posterSrc}
                      kind={isVideo ? 'video' : 'image'}
                      alt={story.caption || `${displayName} 的动态`}
                      className="w-full h-full object-contain bg-black"
                      containerClassName="w-full h-full"
                      videoControls={true}
                      showDownload={true}
                      downloadFileName={`story_${story.story_id}.${isVideo ? 'mp4' : 'jpg'}`}
                      onClick={!isVideo ? () => setLightboxStory(story) : undefined}
                    />
                  ) : (
                    <div className="text-xs text-slate-500 flex flex-col items-center gap-1.5">
                      <ImageIcon className="w-6 h-6 text-slate-600" />
                      <span>无媒体预览</span>
                    </div>
                  )}

                  {/* Top-left media type + duration pill */}
                  <div className="absolute top-2.5 left-2.5 flex items-center gap-1.5 pointer-events-none">
                    <span className="px-2 py-0.5 rounded-md bg-black/70 border border-white/15 text-[10px] font-semibold text-white inline-flex items-center gap-1">
                      {isVideo ? <Film className="w-3 h-3 text-sky-400" /> : <ImageIcon className="w-3 h-3 text-emerald-400" />}
                      {isVideo ? '视频' : '图片'}
                      {durationText ? ` ${durationText}` : ''}
                    </span>
                  </div>

                  {/* Top-right enlarge button for photos */}
                  {!isVideo && mediaSrc && (
                    <button
                      type="button"
                      onClick={() => setLightboxStory(story)}
                      title="放大查看原图"
                      className="absolute top-2.5 right-2.5 p-1.5 rounded-lg bg-black/65 hover:bg-black/85 border border-white/15 text-slate-200 hover:text-white opacity-0 group-hover:opacity-100 transition cursor-pointer"
                    >
                      <Maximize2 className="w-3.5 h-3.5" />
                    </button>
                  )}
                </div>

                {/* Body: Badges, Caption, Metrics, Action */}
                <div className="p-4 flex-1 flex flex-col justify-between gap-3">
                  <div className="space-y-2.5">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span
                        className={`px-2 py-0.5 rounded-full text-[10px] font-medium border inline-flex items-center gap-1 ${privacy.tone}`}
                      >
                        {privacy.icon}
                        {privacy.label}
                      </span>
                      {story.is_pinned && (
                        <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-amber-500/15 text-amber-300 border border-amber-500/30 inline-flex items-center gap-1">
                          <Pin className="w-3 h-3" />
                          资料页置顶
                        </span>
                      )}
                      {story.noforwards && (
                        <span className="px-2 py-0.5 rounded-full text-[10px] font-medium bg-indigo-500/15 text-indigo-300 border border-indigo-500/30 inline-flex items-center gap-1">
                          <Shield className="w-3 h-3" />
                          防保存
                        </span>
                      )}
                    </div>

                    <p className="text-xs text-slate-200 leading-relaxed break-words line-clamp-3 min-h-[2.25rem]">
                      {story.caption && story.caption.trim() ? (
                        story.caption
                      ) : (
                        <span className="text-slate-500 italic">（无文字说明）</span>
                      )}
                    </p>
                  </div>

                  <div className="space-y-2.5 pt-2 border-t border-slate-800/80">
                    <div className="flex items-center justify-between text-[11px] text-slate-400">
                      <div className="flex items-center gap-3">
                        <span className="inline-flex items-center gap-1" title="浏览人数">
                          <Eye className="w-3.5 h-3.5 text-sky-400" />
                          {story.views_count ?? 0}
                        </span>
                        <span className="inline-flex items-center gap-1" title="点赞/回应数">
                          <Heart className="w-3.5 h-3.5 text-rose-400" />
                          {story.reactions_count ?? 0}
                        </span>
                      </div>
                      <button
                        type="button"
                        data-testid="story-takedown-btn"
                        onClick={() => setTakedownTarget(story)}
                        className="px-2.5 py-1.5 rounded-lg bg-rose-500/15 hover:bg-rose-600 border border-rose-500/35 text-rose-300 hover:text-white text-xs font-semibold inline-flex items-center gap-1 transition cursor-pointer"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                        强制下架
                      </button>
                    </div>

                    <div className="text-[11px] text-slate-500 space-y-0.5">
                      <div className="flex items-center gap-1.5">
                        <Clock className="w-3 h-3 shrink-0" />
                        <span>发布：{formatDateTime(story.created_at)}</span>
                      </div>
                      <div className="pl-4.5">
                        过期：{formatDateTime(story.expires_at)}
                      </div>
                    </div>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* Pagination Footer */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl px-4 py-3 flex flex-wrap items-center justify-between gap-3 text-xs text-slate-400">
        <div>
          共 <span className="text-white font-semibold">{total}</span> 条动态
          <span className="mx-2 text-slate-600">·</span>
          第 <span className="text-slate-200 font-medium">{page}</span> / {totalPages} 页
        </div>
        <div className="flex items-center gap-2">
          <span>每页</span>
          <select
            value={pageSize}
            onChange={(e) => {
              setPageSize(Number(e.target.value));
              setPage(1);
            }}
            className="px-2 py-1 bg-slate-950 border border-slate-800 rounded-lg text-slate-200 cursor-pointer"
          >
            {PAGE_SIZE_OPTIONS.map((sz) => (
              <option key={sz} value={sz}>
                {sz} 条
              </option>
            ))}
          </select>
          <button
            type="button"
            disabled={page <= 1 || loading}
            onClick={() => setPage((p) => Math.max(1, p - 1))}
            className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
          >
            <ChevronLeft className="w-3.5 h-3.5" />
            上一页
          </button>
          <button
            type="button"
            disabled={page >= totalPages || loading}
            onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
            className="px-2.5 py-1.5 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 inline-flex items-center gap-1 cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
          >
            下一页
            <ChevronRight className="w-3.5 h-3.5" />
          </button>
        </div>
      </div>

      {/* Photo Lightbox Modal */}
      {lightboxStory && (
        <div
          className="fixed inset-0 z-50 bg-black/85 backdrop-blur-xs flex items-center justify-center p-4"
          onClick={() => setLightboxStory(null)}
        >
          <div
            className="relative max-w-4xl w-full max-h-[90vh] bg-[#111318] border border-slate-800 rounded-2xl overflow-hidden flex flex-col"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-4 py-3 border-b border-slate-800 flex items-center justify-between gap-3">
              <div className="text-xs text-slate-300 truncate">
                <strong className="text-white">{lightboxStory.nickname || lightboxStory.username}</strong>
                {lightboxStory.username && <span className="text-slate-400 ml-1">@{lightboxStory.username}</span>}
                <span className="text-slate-500 ml-2">#{lightboxStory.story_id}</span>
              </div>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setTakedownTarget(lightboxStory)}
                  className="px-2.5 py-1 rounded-lg bg-rose-600 hover:bg-rose-500 text-white text-xs font-semibold inline-flex items-center gap-1 cursor-pointer"
                >
                  <Trash2 className="w-3 h-3" />
                  强制下架
                </button>
                <button
                  type="button"
                  onClick={() => setLightboxStory(null)}
                  className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer"
                >
                  <X className="w-4 h-4" />
                </button>
              </div>
            </div>
            <div className="flex-1 bg-black flex items-center justify-center p-3 overflow-auto max-h-[75vh]">
              <AuthorizedMedia
                client={client}
                src={lightboxStory.media_url || lightboxStory.media_file_id || lightboxStory.thumb_url}
                kind="image"
                alt={lightboxStory.caption || '动态大图预览'}
                className="max-w-full max-h-[70vh] object-contain"
                showDownload={true}
                downloadFileName={`story_${lightboxStory.story_id}.jpg`}
              />
            </div>
            {lightboxStory.caption && (
              <div className="px-4 py-3 border-t border-slate-800 text-xs text-slate-200 break-words">
                {lightboxStory.caption}
              </div>
            )}
          </div>
        </div>
      )}

      {/* Unified Takedown Confirmation Modal */}
      <ConfirmActionModal
        open={Boolean(takedownTarget)}
        testId="story-takedown-confirm-modal"
        title="确认强制下架该动态"
        danger={true}
        loading={deleting}
        confirmText="确认强制下架"
        description={
          takedownTarget ? (
            <div>
              即将永久下架用户{' '}
              <span className="text-white font-semibold">
                {takedownTarget.nickname || takedownTarget.username}
                {takedownTarget.username ? ` (@${takedownTarget.username})` : ''}
              </span>{' '}
              发布的动态（<code className="text-xs text-slate-400">#{takedownTarget.story_id}</code>）。
            </div>
          ) : null
        }
        impactSummary="下架后将立即从全端（Web/Windows/Android/iOS）实时清除该动态，且操作计入审计日志"
        details={
          takedownTarget?.caption ? (
            <div className="px-3 py-2 rounded-xl bg-slate-950 border border-slate-800 text-xs text-slate-300 break-words">
              <span className="text-slate-500">动态文案：</span>
              {takedownTarget.caption}
            </div>
          ) : undefined
        }
        onConfirm={handleConfirmTakedown}
        onCancel={() => {
          if (!deleting) setTakedownTarget(null);
        }}
      />
    </div>
  );
}
