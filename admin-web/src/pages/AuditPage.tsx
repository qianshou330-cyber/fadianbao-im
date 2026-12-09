import React, { useEffect, useState } from 'react';
import { ShieldAlert, Search, Download, RefreshCw } from 'lucide-react';
import { AdminApiClient, AuditMessage } from '../api';

function extractText(payloadJson: string): string {
  try {
    const p = JSON.parse(payloadJson);
    return p.text || p.file_name || `[消息类型 ${p.type ?? '?'}]`;
  } catch {
    return payloadJson;
  }
}

export default function AuditPage({ client }: { client: AdminApiClient }) {
  const [tab, setTab] = useState<'recalled' | 'all'>('recalled');
  const [messages, setMessages] = useState<AuditMessage[]>([]);
  const [q, setQ] = useState('');
  const [loading, setLoading] = useState(true);

  const load = async (activeTab = tab, query = q) => {
    setLoading(true);
    try {
      if (activeTab === 'recalled') {
        const res = await client.listRecalledAudit(200);
        setMessages(res.recalled_messages || res.messages || []);
      } else {
        const res = await client.searchMessages(query);
        setMessages(res.messages || []);
      }
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [tab, client]);

  const exportJson = () => {
    const blob = new Blob([JSON.stringify(messages, null, 2)], { type: 'application/json' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = `fadianbao-audit-${tab}-${Date.now()}.json`;
    a.click();
  };

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-xl font-bold text-white">消息审计与防撤回留存中心</h2>
          <p className="text-sm text-slate-400">独立留存所有被撤回消息的原始文本与附件记录，支持合规检索与一键导出</p>
        </div>
        <button
          onClick={exportJson}
          className="px-3.5 py-2 rounded-xl bg-slate-800 hover:bg-slate-700 text-slate-200 text-sm inline-flex items-center gap-1.5 cursor-pointer"
        >
          <Download className="w-4 h-4" />
          导出 JSON 审计包
        </button>
      </div>

      <div className="flex flex-wrap items-center gap-3">
        <div className="inline-flex p-1 rounded-xl bg-slate-900 border border-slate-800">
          <button
            onClick={() => setTab('recalled')}
            className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold cursor-pointer ${
              tab === 'recalled' ? 'bg-amber-500/20 text-amber-300' : 'text-slate-400 hover:text-white'
            }`}
          >
            防撤回留存专库
          </button>
          <button
            onClick={() => setTab('all')}
            className={`px-3.5 py-1.5 rounded-lg text-xs font-semibold cursor-pointer ${
              tab === 'all' ? 'bg-emerald-500/20 text-emerald-300' : 'text-slate-400 hover:text-white'
            }`}
          >
            全站消息检索
          </button>
        </div>
        {tab === 'all' && (
          <div className="flex items-center gap-2 flex-1 max-w-md">
            <div className="relative flex-1">
              <Search className="w-4 h-4 text-slate-500 absolute left-3 top-1/2 -translate-y-1/2" />
              <input
                value={q}
                onChange={(e) => setQ(e.target.value)}
                onKeyDown={(e) => e.key === 'Enter' && void load('all', q)}
                placeholder="输入关键词检索历史消息..."
                className="w-full pl-9 pr-3 py-2 bg-slate-900 border border-slate-800 rounded-xl text-sm text-white"
              />
            </div>
            <button
              onClick={() => void load('all', q)}
              className="px-3 py-2 rounded-xl bg-slate-800 text-slate-200 text-sm cursor-pointer"
            >
              查询
            </button>
          </div>
        )}
        <button
          onClick={() => void load(tab, q)}
          className="px-3 py-2 rounded-xl bg-slate-800 text-slate-300 text-sm inline-flex items-center gap-1.5 cursor-pointer"
        >
          <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
          刷新
        </button>
      </div>

      <div className="bg-slate-900/80 border border-slate-800 rounded-2xl overflow-hidden">
        <table className="w-full text-left text-sm">
          <thead className="bg-slate-950/60 text-xs text-slate-400 border-b border-slate-800">
            <tr>
              <th className="px-4 py-3">发送人 UID</th>
              <th className="px-4 py-3">会话频道</th>
              <th className="px-4 py-3">原始消息内容</th>
              <th className="px-4 py-3">状态</th>
              <th className="px-4 py-3">发送时间</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-800/70">
            {messages.map((m) => (
              <tr key={m.message_id} className="hover:bg-slate-800/30">
                <td className="px-4 py-3 font-mono text-xs text-sky-300">{m.from_uid}</td>
                <td className="px-4 py-3 font-mono text-xs text-slate-400">{m.channel_id}</td>
                <td className="px-4 py-3 text-slate-100 max-w-md break-words">
                  {extractText(m.payload_json)}
                </td>
                <td className="px-4 py-3">
                  {m.is_recalled ? (
                    <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded bg-amber-500/15 text-amber-300 text-xs font-medium">
                      <ShieldAlert className="w-3 h-3" />
                      已撤回 · 原文已留存
                    </span>
                  ) : (
                    <span className="text-xs text-slate-500">正常</span>
                  )}
                </td>
                <td className="px-4 py-3 text-xs text-slate-400">
                  {new Date(m.created_at).toLocaleString()}
                </td>
              </tr>
            ))}
            {messages.length === 0 && (
              <tr>
                <td colSpan={5} className="px-4 py-10 text-center text-slate-500 text-sm">
                  暂无符合条件的审计记录
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}
