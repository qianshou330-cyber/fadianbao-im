import React, { useEffect } from 'react';
import { AlertTriangle, ShieldAlert, X } from 'lucide-react';

export interface ConfirmActionModalProps {
  open: boolean;
  title: string;
  description: React.ReactNode;
  impactSummary?: React.ReactNode;
  details?: React.ReactNode;
  confirmText?: string;
  cancelText?: string;
  danger?: boolean;
  loading?: boolean;
  confirmDisabled?: boolean;
  testId?: string;
  confirmTestId?: string;
  onConfirm: () => void | Promise<void>;
  onCancel: () => void;
}

/**
 * Unified lightweight confirmation modal (Round 16 D10):
 * Shows a clear impact summary without requiring manual text typing.
 */
export default function ConfirmActionModal({
  open,
  title,
  description,
  impactSummary,
  details,
  confirmText = '确认执行',
  cancelText = '取消',
  danger = false,
  loading = false,
  confirmDisabled = false,
  testId = 'confirm-action-modal',
  confirmTestId = 'confirm-action-submit',
  onConfirm,
  onCancel,
}: ConfirmActionModalProps) {
  useEffect(() => {
    if (!open) return undefined;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !loading) {
        onCancel();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, loading, onCancel]);

  if (!open) return null;

  return (
    <div
      data-testid={testId}
      role="dialog"
      aria-modal="true"
      aria-labelledby="confirm-action-modal-title"
      className="fixed inset-0 z-50 bg-black/75 backdrop-blur-xs flex items-center justify-center p-4"
      onClick={() => {
        if (!loading) onCancel();
      }}
    >
      <div
        className="w-full max-w-lg bg-[#111318] border border-slate-800 rounded-2xl shadow-2xl overflow-hidden"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-start justify-between gap-3 px-5 pt-5 pb-3 border-b border-slate-800/80">
          <div className="flex items-center gap-2.5 min-w-0">
            <div
              className={`w-9 h-9 rounded-xl flex items-center justify-center shrink-0 border ${
                danger
                  ? 'bg-rose-500/15 border-rose-500/35 text-rose-400'
                  : 'bg-amber-500/15 border-amber-500/35 text-amber-400'
              }`}
            >
              {danger ? (
                <ShieldAlert className="w-4 h-4" />
              ) : (
                <AlertTriangle className="w-4 h-4" />
              )}
            </div>
            <h3
              id="confirm-action-modal-title"
              className="text-base font-bold text-white leading-snug"
            >
              {title}
            </h3>
          </div>
          <button
            type="button"
            disabled={loading}
            onClick={onCancel}
            aria-label="关闭确认弹窗"
            className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 cursor-pointer disabled:opacity-40"
          >
            <X className="w-4 h-4" />
          </button>
        </div>

        <div className="px-5 py-4 space-y-3.5 text-sm text-slate-300 max-h-[70vh] overflow-y-auto">
          {description && <div className="leading-relaxed">{description}</div>}

          {impactSummary && (
            <div
              data-testid="confirm-action-impact"
              className={`rounded-xl px-3.5 py-2.5 text-xs font-medium leading-relaxed border flex items-start gap-2 ${
                danger
                  ? 'bg-rose-500/10 border-rose-500/30 text-rose-200'
                  : 'bg-amber-500/10 border-amber-500/30 text-amber-200'
              }`}
            >
              <AlertTriangle
                className={`w-4 h-4 shrink-0 mt-0.5 ${
                  danger ? 'text-rose-400' : 'text-amber-400'
                }`}
              />
              <div className="min-w-0">{impactSummary}</div>
            </div>
          )}

          {details}
        </div>

        <div className="px-5 py-3.5 bg-slate-950/70 border-t border-slate-800 flex items-center justify-end gap-2.5">
          <button
            type="button"
            data-testid="confirm-action-cancel"
            disabled={loading}
            onClick={onCancel}
            className="px-4 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm font-medium cursor-pointer disabled:opacity-40"
          >
            {cancelText}
          </button>
          <button
            type="button"
            data-testid={confirmTestId}
            disabled={loading || confirmDisabled}
            onClick={() => void onConfirm()}
            className={`px-4 py-2 rounded-xl text-white text-sm font-semibold cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed transition ${
              danger
                ? 'bg-rose-600 hover:bg-rose-500 shadow-lg shadow-rose-950/40'
                : 'bg-amber-600 hover:bg-amber-500 shadow-lg shadow-amber-950/40'
            }`}
          >
            {loading ? '正在执行…' : confirmText}
          </button>
        </div>
      </div>
    </div>
  );
}
