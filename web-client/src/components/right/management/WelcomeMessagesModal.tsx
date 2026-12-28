import { memo, useEffect, useState } from '../../../lib/teact/teact';
import { getActions } from '../../../global';

import { useFdbFeatureFlags } from '../../../api/fadianbao/featureFlags';
import { dispatchFdbMethod } from '../../../api/fadianbao/methods';

import useLastCallback from '../../../hooks/useLastCallback';

import Button from '../../ui/Button';
import Modal from '../../ui/Modal';
import TextArea from '../../ui/TextArea';

const MAX_WELCOME_MESSAGES = 5;

type WelcomeEntry = {
  msg_seq: number;
  text: string;
};

type OwnProps = {
  isOpen: boolean;
  chatId: string;
  onClose: NoneToVoidFunction;
};

function normalizeWelcomeItem(raw: any, fallbackSeq: number): WelcomeEntry {
  let payload: Record<string, any> = {};
  if (raw?.payload && typeof raw.payload === 'object') {
    payload = raw.payload;
  } else if (typeof raw?.payload_json === 'string' && raw.payload_json.trim()) {
    try {
      payload = JSON.parse(raw.payload_json) || {};
    } catch {
      payload = { text: raw.payload_json };
    }
  }
  const text = String(raw?.text ?? payload?.text ?? raw?.message ?? '').trim();
  const seq = Number(raw?.msg_seq ?? raw?.seq ?? fallbackSeq);
  return {
    msg_seq: Number.isFinite(seq) && seq > 0 ? Math.floor(seq) : fallbackSeq,
    text,
  };
}

const WelcomeMessagesModal = ({ isOpen, chatId, onClose }: OwnProps) => {
  const { showNotification } = getActions();
  const fdbFlags = useFdbFeatureFlags();
  const allowWelcomeMessages = fdbFlags.isAllowed('allow_welcome_messages');

  const [items, setItems] = useState<WelcomeEntry[]>([]);
  const [draftText, setDraftText] = useState('');
  const [isLoading, setIsLoading] = useState(false);
  const [isSaving, setIsSaving] = useState(false);

  useEffect(() => {
    if (isOpen && !allowWelcomeMessages) {
      onClose();
    }
  }, [isOpen, allowWelcomeMessages, onClose]);

  useEffect(() => {
    if (!isOpen || !allowWelcomeMessages || !chatId) return;
    let cancelled = false;
    setIsLoading(true);
    void dispatchFdbMethod('fetchWelcomeMessages', [{ chatId }])
      .then((res: any) => {
        if (cancelled) return;
        const list: any[] = Array.isArray(res?.messages) ? res.messages : [];
        setItems(
          list
            .slice(0, MAX_WELCOME_MESSAGES)
            .map((item, idx) => normalizeWelcomeItem(item, idx + 1))
            .filter((item) => Boolean(item.text)),
        );
      })
      .catch(() => {
        if (!cancelled) setItems([]);
      })
      .finally(() => {
        if (!cancelled) setIsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [isOpen, allowWelcomeMessages, chatId]);

  const handleAddAndSave = useLastCallback(async () => {
    if (!allowWelcomeMessages) {
      onClose();
      return;
    }
    const trimmed = draftText.trim();
    if (!trimmed) return;
    if (items.length >= MAX_WELCOME_MESSAGES) {
      showNotification({ message: `每个群组/频道最多可配置 ${MAX_WELCOME_MESSAGES} 条欢迎消息` });
      return;
    }
    const nextItems: WelcomeEntry[] = [
      ...items,
      { msg_seq: items.length + 1, text: trimmed },
    ].map((entry, idx) => ({ msg_seq: idx + 1, text: entry.text }));

    setIsSaving(true);
    try {
      const res: any = await dispatchFdbMethod('saveWelcomeMessages', [{
        chatId,
        messages: nextItems.map((entry) => ({
          msg_seq: entry.msg_seq,
          text: entry.text,
          payload_json: JSON.stringify({ type: 1, text: entry.text }),
        })),
      }]);
      if (Array.isArray(res?.messages)) {
        setItems(
          res.messages
            .slice(0, MAX_WELCOME_MESSAGES)
            .map((item: any, idx: number) => normalizeWelcomeItem(item, idx + 1))
            .filter((item: WelcomeEntry) => Boolean(item.text)),
        );
      } else {
        setItems(nextItems);
      }
      setDraftText('');
      showNotification({ message: '欢迎消息已保存' });
    } catch (err: any) {
      showNotification({ message: err?.message || '保存欢迎消息失败' });
    } finally {
      setIsSaving(false);
    }
  });

  const handleDeleteOne = useLastCallback(async (seq: number) => {
    if (!allowWelcomeMessages) {
      onClose();
      return;
    }
    setIsSaving(true);
    try {
      const res: any = await dispatchFdbMethod('deleteWelcomeMessage', [{ chatId, seq }]);
      if (Array.isArray(res?.messages)) {
        setItems(
          res.messages
            .slice(0, MAX_WELCOME_MESSAGES)
            .map((item: any, idx: number) => normalizeWelcomeItem(item, idx + 1))
            .filter((item: WelcomeEntry) => Boolean(item.text)),
        );
      } else {
        // Keep true server msg_seq values — NEVER locally renumber to 1..N!
        setItems((prev) => prev.filter((item) => item.msg_seq !== seq));
      }
      showNotification({ message: '已删除该条欢迎消息' });
    } catch (err: any) {
      showNotification({ message: err?.message || '删除欢迎消息失败' });
    } finally {
      setIsSaving(false);
    }
  });

  const handleClearAll = useLastCallback(async () => {
    if (!allowWelcomeMessages) {
      onClose();
      return;
    }
    setIsSaving(true);
    try {
      await dispatchFdbMethod('deleteAllWelcomeMessages', [{ chatId }]);
      setItems([]);
      showNotification({ message: '已清空全部欢迎消息' });
    } catch (err: any) {
      showNotification({ message: err?.message || '清空欢迎消息失败' });
    } finally {
      setIsSaving(false);
    }
  });

  const handleDraftChange = useLastCallback((e: React.ChangeEvent<HTMLTextAreaElement>) => {
    setDraftText(e.currentTarget.value);
  });

  if (!allowWelcomeMessages) return undefined;

  return (
    <Modal
      isOpen={isOpen}
      onClose={onClose}
      title="新成员入群欢迎消息"
      hasCloseButton
      isSlim
    >
      <p style="font-size: 0.875rem; color: var(--color-text-secondary); margin-bottom: 0.75rem;">
        新成员加入群组或频道时将自动收到以下仅本人可见的欢迎消息（最多 {MAX_WELCOME_MESSAGES} 条）。
      </p>

      {isLoading ? (
        <p style="font-size: 0.875rem; color: var(--color-text-secondary);">正在加载欢迎消息...</p>
      ) : items.length === 0 ? (
        <p style="font-size: 0.875rem; color: var(--color-text-secondary);">暂未配置欢迎消息。</p>
      ) : (
        <div style="display: flex; flex-direction: column; gap: 0.5rem; margin-bottom: 0.75rem;">
          {items.map((item, idx) => (
            <div
              key={item.msg_seq}
              style="display: flex; align-items: flex-start; justify-content: space-between; gap: 0.5rem; padding: 0.5rem 0.75rem; border-radius: 0.5rem; background: var(--color-background-compact-menu);"
            >
              <div style="flex: 1; font-size: 0.875rem; word-break: break-word;">
                <strong>#{idx + 1}</strong> {item.text}
              </div>
              <Button
                round
                size="tiny"
                color="translucent"
                iconName="delete"
                disabled={isSaving}
                ariaLabel="删除欢迎消息"
                onClick={() => handleDeleteOne(item.msg_seq)}
              />
            </div>
          ))}
        </div>
      )}

      {items.length < MAX_WELCOME_MESSAGES && (
        <div style="margin-bottom: 0.75rem;">
          <TextArea
            id="welcome-message-input"
            label={`新增欢迎消息 (${items.length}/${MAX_WELCOME_MESSAGES})`}
            value={draftText}
            maxLength={1024}
            onChange={handleDraftChange}
            disabled={isSaving}
          />
        </div>
      )}

      <div className="dialog-buttons" style="display: flex; justify-content: space-between; gap: 0.5rem;">
        {items.length > 0 && (
          <Button
            isText
            color="danger"
            disabled={isSaving}
            onClick={handleClearAll}
          >
            清空全部
          </Button>
        )}
        <div style="display: flex; gap: 0.5rem; margin-left: auto;">
          <Button isText onClick={onClose}>关闭</Button>
          {items.length < MAX_WELCOME_MESSAGES && (
            <Button
              disabled={isSaving || !draftText.trim()}
              isLoading={isSaving}
              onClick={handleAddAndSave}
            >
              添加并保存
            </Button>
          )}
        </div>
      </div>
    </Modal>
  );
};

export default memo(WelcomeMessagesModal);
