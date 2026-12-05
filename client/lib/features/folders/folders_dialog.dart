import 'package:flutter/material.dart';
import 'package:uuid/uuid.dart';

import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';

class FoldersDialog extends StatefulWidget {
  final AccountManager manager;

  const FoldersDialog({super.key, required this.manager});

  @override
  State<FoldersDialog> createState() => _FoldersDialogState();
}

class _FoldersDialogState extends State<FoldersDialog> {
  final _nameCtrl = TextEditingController();
  final _selectedKeys = <String>{};
  String _selectedColor = '#16A34A';
  String? _editingId;

  static const _palette = [
    '#16A34A',
    '#0EA5E9',
    '#F59E0B',
    '#EF4444',
    '#8B5CF6',
    '#EC4899',
  ];

  @override
  void dispose() {
    _nameCtrl.dispose();
    super.dispose();
  }

  void _startEdit(ChatFolder f) {
    setState(() {
      _editingId = f.id;
      _nameCtrl.text = f.name;
      _selectedColor = f.colorHex;
      _selectedKeys
        ..clear()
        ..addAll(f.channelKeys);
    });
  }

  Future<void> _save() async {
    final name = _nameCtrl.text.trim();
    if (name.isEmpty) return;
    final folder = ChatFolder(
      id: _editingId ?? 'fld_${const Uuid().v4().substring(0, 6)}',
      name: name,
      colorHex: _selectedColor,
      sortOrder: (widget.manager.activeSession?.folders.length ?? 0) + 1,
      channelKeys: Set<String>.from(_selectedKeys),
    );
    await widget.manager.saveFolder(folder);
    setState(() {
      _editingId = null;
      _nameCtrl.clear();
      _selectedKeys.clear();
    });
  }

  @override
  Widget build(BuildContext context) {
    final session = widget.manager.activeSession;
    final folders = session?.folders ?? [];
    final convs = session?.conversations ?? [];

    return Dialog(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 640, maxHeight: 580),
        child: Padding(
          padding: const EdgeInsets.all(20),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  const Icon(Icons.folder_special_outlined),
                  const SizedBox(width: 8),
                  const Text('自定义标签分组管理',
                      style:
                          TextStyle(fontSize: 18, fontWeight: FontWeight.w700)),
                  const Spacer(),
                  IconButton(
                    icon: const Icon(Icons.close),
                    onPressed: () => Navigator.pop(context),
                  ),
                ],
              ),
              const Divider(),
              Expanded(
                child: Row(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    // Existing folders
                    Expanded(
                      flex: 4,
                      child: ListView(
                        children: [
                          const Text('已有分组',
                              style: TextStyle(fontWeight: FontWeight.w600)),
                          const SizedBox(height: 8),
                          if (folders.isEmpty)
                            const Text('尚未创建分组，可在右侧新建。',
                                style: TextStyle(fontSize: 13))
                          else
                            ...folders.map((f) => ListTile(
                                  dense: true,
                                  leading: CircleAvatar(
                                    radius: 10,
                                    backgroundColor: _parseColor(f.colorHex),
                                  ),
                                  title: Text(f.name),
                                  subtitle:
                                      Text('${f.channelKeys.length} 个会话'),
                                  onTap: () => _startEdit(f),
                                  trailing: IconButton(
                                    icon: const Icon(Icons.delete_outline,
                                        size: 18),
                                    onPressed: () async {
                                      await widget.manager.deleteFolder(f.id);
                                      setState(() {});
                                    },
                                  ),
                                )),
                        ],
                      ),
                    ),
                    const VerticalDivider(width: 24),
                    // Create / Edit panel
                    Expanded(
                      flex: 6,
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(_editingId == null ? '新建分组/标签' : '编辑分组',
                              style:
                                  const TextStyle(fontWeight: FontWeight.w600)),
                          const SizedBox(height: 10),
                          TextField(
                            controller: _nameCtrl,
                            decoration: const InputDecoration(
                              labelText: '分组名称（如 VIP 客户 / 核心群）',
                              isDense: true,
                            ),
                          ),
                          const SizedBox(height: 10),
                          Wrap(
                            spacing: 8,
                            children: _palette
                                .map((hex) => GestureDetector(
                                      onTap: () =>
                                          setState(() => _selectedColor = hex),
                                      child: Container(
                                        width: 26,
                                        height: 26,
                                        decoration: BoxDecoration(
                                          color: _parseColor(hex),
                                          shape: BoxShape.circle,
                                          border: _selectedColor == hex
                                              ? Border.all(
                                                  color: Colors.black87,
                                                  width: 2.5)
                                              : null,
                                        ),
                                      ),
                                    ))
                                .toList(),
                          ),
                          const SizedBox(height: 12),
                          const Text('勾选包含的联系人与群聊：',
                              style: TextStyle(fontSize: 13)),
                          const SizedBox(height: 6),
                          Expanded(
                            child: ListView(
                              children: convs.map((c) {
                                final checked =
                                    _selectedKeys.contains(c.channelKey);
                                return CheckboxListTile(
                                  dense: true,
                                  value: checked,
                                  title: Text(c.title,
                                      overflow: TextOverflow.ellipsis),
                                  subtitle: Text(c.isGroup ? '群聊' : '私聊'),
                                  onChanged: (v) {
                                    setState(() {
                                      if (v == true) {
                                        _selectedKeys.add(c.channelKey);
                                      } else {
                                        _selectedKeys.remove(c.channelKey);
                                      }
                                    });
                                  },
                                );
                              }).toList(),
                            ),
                          ),
                          const SizedBox(height: 8),
                          SizedBox(
                            width: double.infinity,
                            child: FilledButton(
                              onPressed: _save,
                              child: Text(
                                  _editingId == null ? '创建分组' : '保存分组修改'),
                            ),
                          ),
                        ],
                      ),
                    ),
                  ],
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }

  static Color _parseColor(String hex) {
    final clean = hex.replaceAll('#', '');
    return Color(int.tryParse('FF$clean', radix: 16) ?? 0xFF16A34A);
  }
}
