import 'dart:convert';
import 'dart:io';

import 'package:intl/intl.dart';
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';
import 'package:sqflite_common_ffi/sqflite_ffi.dart';

import '../models/models.dart';

/// Physically isolated per-account SQLite database (v2.0.0 schema).
/// Includes seamless v1 -> v2 migration preserving all existing data.
class AccountDatabase {
  final String accountId;
  Database? _db;

  AccountDatabase(this.accountId);

  static bool _ffiInitialized = false;

  static void ensureInitialized() {
    if (!_ffiInitialized &&
        (Platform.isWindows || Platform.isLinux || Platform.isMacOS)) {
      sqfliteFfiInit();
      databaseFactory = databaseFactoryFfi;
      _ffiInitialized = true;
    }
  }

  Future<void> open({String? customPath}) async {
    ensureInitialized();
    final String dbPath;
    if (customPath != null) {
      dbPath = customPath;
    } else {
      final baseDir = await getApplicationSupportDirectory();
      final accountsDir = Directory(p.join(baseDir.path, 'accounts'));
      if (!await accountsDir.exists()) {
        await accountsDir.create(recursive: true);
      }
      final safeId = accountId.replaceAll(RegExp(r'[^a-zA-Z0-9_\-]'), '_');
      dbPath = p.join(accountsDir.path, '$safeId.db');
    }
    _db = await openDatabase(
      dbPath,
      version: 3,
      onCreate: (db, version) async {
        await db.execute('''
          CREATE TABLE conversations (
            channel_id TEXT NOT NULL,
            channel_type INTEGER NOT NULL,
            title TEXT NOT NULL,
            subtitle TEXT NOT NULL DEFAULT '',
            last_message TEXT NOT NULL DEFAULT '',
            last_message_at INTEGER NOT NULL DEFAULT 0,
            unread_count INTEGER NOT NULL DEFAULT 0,
            is_pinned INTEGER NOT NULL DEFAULT 0,
            has_recalled INTEGER NOT NULL DEFAULT 0,
            member_count INTEGER NOT NULL DEFAULT 2,
            draft_text TEXT NOT NULL DEFAULT '',
            is_muted INTEGER NOT NULL DEFAULT 0,
            is_archived INTEGER NOT NULL DEFAULT 0,
            has_unread_mention INTEGER NOT NULL DEFAULT 0,
            pinned_message_id TEXT NOT NULL DEFAULT '',
            pinned_preview TEXT NOT NULL DEFAULT '',
            is_saved_messages INTEGER NOT NULL DEFAULT 0,
            marked_unread INTEGER NOT NULL DEFAULT 0,
            PRIMARY KEY (channel_id, channel_type)
          )
        ''');
        await db.execute('''
          CREATE TABLE messages (
            message_id TEXT PRIMARY KEY,
            channel_id TEXT NOT NULL,
            channel_type INTEGER NOT NULL,
            from_uid TEXT NOT NULL,
            from_name TEXT NOT NULL DEFAULT '',
            msg_type INTEGER NOT NULL DEFAULT 1,
            text TEXT NOT NULL DEFAULT '',
            media_url TEXT NOT NULL DEFAULT '',
            local_path TEXT NOT NULL DEFAULT '',
            file_name TEXT NOT NULL DEFAULT '',
            file_size INTEGER NOT NULL DEFAULT 0,
            duration_ms INTEGER NOT NULL DEFAULT 0,
            reply_to_id TEXT NOT NULL DEFAULT '',
            reply_preview TEXT NOT NULL DEFAULT '',
            is_edited INTEGER NOT NULL DEFAULT 0,
            edit_history TEXT NOT NULL DEFAULT '[]',
            is_recalled INTEGER NOT NULL DEFAULT 0,
            recalled_by TEXT NOT NULL DEFAULT '',
            recalled_at INTEGER,
            is_read_by_peer INTEGER NOT NULL DEFAULT 0,
            is_redacted INTEGER NOT NULL DEFAULT 0,
            created_at INTEGER NOT NULL,
            reactions_json TEXT NOT NULL DEFAULT '{}',
            forwarded_from TEXT NOT NULL DEFAULT '',
            merged_records_json TEXT NOT NULL DEFAULT '[]',
            poll_json TEXT NOT NULL DEFAULT '',
            extra_json TEXT NOT NULL DEFAULT '{}'
          )
        ''');
        await db.execute(
          'CREATE INDEX idx_msg_channel ON messages (channel_id, channel_type, created_at)',
        );
        await db.execute('''
          CREATE TABLE folders (
            id TEXT PRIMARY KEY,
            name TEXT NOT NULL,
            color_hex TEXT NOT NULL,
            icon_name TEXT NOT NULL,
            sort_order INTEGER NOT NULL DEFAULT 0
          )
        ''');
        await db.execute('''
          CREATE TABLE folder_items (
            folder_id TEXT NOT NULL,
            channel_key TEXT NOT NULL,
            PRIMARY KEY (folder_id, channel_key)
          )
        ''');
        await db.execute('''
          CREATE TABLE quick_replies (
            id TEXT PRIMARY KEY,
            category TEXT NOT NULL,
            title TEXT NOT NULL,
            content TEXT NOT NULL
          )
        ''');
        await _createScheduledTable(db);
        await _createV3Tables(db);
      },
      onUpgrade: (db, oldVersion, newVersion) async {
        if (oldVersion < 2) {
          await _addColumnIfMissing(
              db, 'conversations', 'draft_text', "TEXT NOT NULL DEFAULT ''");
          await _addColumnIfMissing(
              db, 'conversations', 'is_muted', 'INTEGER NOT NULL DEFAULT 0');
          await _addColumnIfMissing(
              db, 'conversations', 'is_archived', 'INTEGER NOT NULL DEFAULT 0');
          await _addColumnIfMissing(db, 'conversations', 'has_unread_mention',
              'INTEGER NOT NULL DEFAULT 0');
          await _addColumnIfMissing(db, 'conversations', 'pinned_message_id',
              "TEXT NOT NULL DEFAULT ''");
          await _addColumnIfMissing(db, 'conversations', 'pinned_preview',
              "TEXT NOT NULL DEFAULT ''");
          await _addColumnIfMissing(db, 'conversations', 'is_saved_messages',
              'INTEGER NOT NULL DEFAULT 0');

          await _addColumnIfMissing(
              db, 'messages', 'reactions_json', "TEXT NOT NULL DEFAULT '{}'");
          await _addColumnIfMissing(
              db, 'messages', 'forwarded_from', "TEXT NOT NULL DEFAULT ''");
          await _addColumnIfMissing(db, 'messages', 'merged_records_json',
              "TEXT NOT NULL DEFAULT '[]'");
          await _addColumnIfMissing(
              db, 'messages', 'poll_json', "TEXT NOT NULL DEFAULT ''");

          await _createScheduledTable(db);
        }
        if (oldVersion < 3) {
          await _addColumnIfMissing(db, 'conversations', 'marked_unread',
              'INTEGER NOT NULL DEFAULT 0');
          await _addColumnIfMissing(
              db, 'messages', 'extra_json', "TEXT NOT NULL DEFAULT '{}'");
          await _createV3Tables(db);
        }
      },
    );
  }

  static Future<void> _createScheduledTable(Database db) async {
    await db.execute('''
      CREATE TABLE IF NOT EXISTS scheduled_messages (
        id TEXT PRIMARY KEY,
        channel_id TEXT NOT NULL,
        channel_type INTEGER NOT NULL,
        text TEXT NOT NULL DEFAULT '',
        msg_type INTEGER NOT NULL DEFAULT 1,
        send_at INTEGER NOT NULL,
        status TEXT NOT NULL DEFAULT 'pending',
        error_message TEXT NOT NULL DEFAULT '',
        created_at INTEGER NOT NULL
      )
    ''');
  }

  static Future<void> _createV3Tables(Database db) async {
    await db.execute('''
      CREATE TABLE IF NOT EXISTS outbox_messages (
        message_id TEXT PRIMARY KEY,
        channel_id TEXT NOT NULL,
        channel_type INTEGER NOT NULL,
        payload_json TEXT NOT NULL DEFAULT '{}',
        retry_count INTEGER NOT NULL DEFAULT 0,
        status TEXT NOT NULL DEFAULT 'pending',
        created_at INTEGER NOT NULL
      )
    ''');
    await db.execute('''
      CREATE TABLE IF NOT EXISTS custom_stickers (
        pack_id TEXT PRIMARY KEY,
        title TEXT NOT NULL,
        icon_emoji TEXT NOT NULL DEFAULT '🎨',
        is_public INTEGER NOT NULL DEFAULT 1,
        items_json TEXT NOT NULL DEFAULT '[]',
        updated_at INTEGER NOT NULL
      )
    ''');
  }

  static Future<void> _addColumnIfMissing(
    Database db,
    String table,
    String column,
    String definition,
  ) async {
    final info = await db.rawQuery('PRAGMA table_info($table)');
    final exists = info.any((row) => row['name'] == column);
    if (!exists) {
      await db.execute('ALTER TABLE $table ADD COLUMN $column $definition');
    }
  }

  Database get _requireDb {
    final db = _db;
    if (db == null) {
      throw StateError('AccountDatabase($accountId) has not been opened.');
    }
    return db;
  }

  Future<void> close() async {
    await _db?.close();
    _db = null;
  }

  Future<void> upsertConversation(ChatConversation conv) async {
    await _requireDb.insert(
      'conversations',
      conv.toDbMap(),
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
  }

  Future<List<ChatConversation>> listConversations() async {
    final rows = await _requireDb.query(
      'conversations',
      orderBy: 'is_saved_messages DESC, is_pinned DESC, last_message_at DESC',
    );
    return rows.map(ChatConversation.fromDbMap).toList();
  }

  Future<void> markConversationRead(String channelId, int channelType) async {
    await _requireDb.update(
      'conversations',
      {'unread_count': 0, 'has_unread_mention': 0, 'marked_unread': 0},
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> setMarkedUnread(
      String channelId, int channelType, bool unread) async {
    await _requireDb.update(
      'conversations',
      {'marked_unread': unread ? 1 : 0},
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> enqueueOutbox(OutboxMessage item) async {
    await _requireDb.insert(
      'outbox_messages',
      item.toDbMap(),
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
  }

  Future<List<OutboxMessage>> listPendingOutbox() async {
    final rows = await _requireDb.query(
      'outbox_messages',
      where: "status = 'pending'",
      orderBy: 'created_at ASC',
    );
    return rows.map(OutboxMessage.fromDbMap).toList();
  }

  Future<void> markOutboxDelivered(String messageId) async {
    await _requireDb.update(
      'outbox_messages',
      {'status': 'delivered'},
      where: 'message_id = ?',
      whereArgs: [messageId],
    );
    final rows = await _requireDb.query(
      'messages',
      columns: ['extra_json'],
      where: 'message_id = ?',
      whereArgs: [messageId],
      limit: 1,
    );
    if (rows.isNotEmpty) {
      final raw = (rows.first['extra_json'] as String?) ?? '{}';
      try {
        final ex = jsonDecode(raw) as Map<String, dynamic>;
        ex.remove('is_pending_send');
        await _requireDb.update(
          'messages',
          {'extra_json': jsonEncode(ex)},
          where: 'message_id = ?',
          whereArgs: [messageId],
        );
      } catch (_) {}
    }
  }

  Future<void> incrementOutboxRetry(String messageId) async {
    await _requireDb.rawUpdate(
      'UPDATE outbox_messages SET retry_count = retry_count + 1 WHERE message_id = ?',
      [messageId],
    );
  }

  Future<void> upsertCustomStickerPack(StickerPack pack) async {
    await _requireDb.insert(
      'custom_stickers',
      {
        'pack_id': pack.packId,
        'title': pack.title,
        'icon_emoji': pack.iconEmoji,
        'is_public': pack.isPublic ? 1 : 0,
        'items_json': jsonEncode(pack.items.map((e) => e.toJson()).toList()),
        'updated_at': DateTime.now().millisecondsSinceEpoch,
      },
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
  }

  Future<List<StickerPack>> listCustomStickerPacks() async {
    final rows = await _requireDb.query(
      'custom_stickers',
      orderBy: 'updated_at ASC',
    );
    return rows.map((r) {
      final pid = r['pack_id'] as String;
      List<StickerItem> items = [];
      try {
        items = (jsonDecode((r['items_json'] as String?) ?? '[]') as List)
            .whereType<Map<String, dynamic>>()
            .map((e) => StickerItem.fromJson(e, fallbackPackId: pid))
            .toList();
      } catch (_) {}
      return StickerPack(
        packId: pid,
        title: (r['title'] as String?) ?? '自定义贴纸包',
        iconEmoji: (r['icon_emoji'] as String?) ?? '🎨',
        isBuiltIn: false,
        isPublic: ((r['is_public'] as int?) ?? 1) == 1,
        items: items,
      );
    }).toList();
  }

  Future<void> deleteCustomStickerPack(String packId) async {
    await _requireDb.delete(
      'custom_stickers',
      where: 'pack_id = ?',
      whereArgs: [packId],
    );
  }

  Future<List<ChatMessage>> searchMessagesGlobal(
    String query, {
    String category = 'messages', // messages | media | links
    int limit = 80,
  }) async {
    final q = query.trim().toLowerCase();
    final rows = await _requireDb.query(
      'messages',
      orderBy: 'created_at DESC',
      limit: 500,
    );
    final all = rows.map(ChatMessage.fromDbMap);
    final urlRx = RegExp(r'https?://', caseSensitive: false);
    final out = <ChatMessage>[];
    for (final m in all) {
      if (category == 'media') {
        if (m.msgType != MsgTypes.image &&
            m.msgType != MsgTypes.album &&
            m.msgType != MsgTypes.file &&
            m.msgType != MsgTypes.voice) {
          continue;
        }
      } else if (category == 'links') {
        if (!urlRx.hasMatch(m.text)) continue;
      }
      if (q.isEmpty ||
          m.text.toLowerCase().contains(q) ||
          m.fileName.toLowerCase().contains(q) ||
          m.fromName.toLowerCase().contains(q)) {
        out.add(m);
        if (out.length >= limit) break;
      }
    }
    return out;
  }

  Future<void> togglePinConversation(
      String channelId, int channelType, bool pinned) async {
    await _requireDb.update(
      'conversations',
      {'is_pinned': pinned ? 1 : 0},
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> updateDraft(
      String channelId, int channelType, String draftText) async {
    await _requireDb.update(
      'conversations',
      {'draft_text': draftText},
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> updateChannelPrefs(
    String channelId,
    int channelType, {
    bool? isMuted,
    bool? isArchived,
    bool? isPinned,
    bool? hasUnreadMention,
  }) async {
    final updates = <String, Object?>{};
    if (isMuted != null) updates['is_muted'] = isMuted ? 1 : 0;
    if (isArchived != null) updates['is_archived'] = isArchived ? 1 : 0;
    if (isPinned != null) updates['is_pinned'] = isPinned ? 1 : 0;
    if (hasUnreadMention != null) {
      updates['has_unread_mention'] = hasUnreadMention ? 1 : 0;
    }
    if (updates.isEmpty) return;
    await _requireDb.update(
      'conversations',
      updates,
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> setPinnedMessage(
    String channelId,
    int channelType,
    String messageId,
    String previewText,
  ) async {
    await _requireDb.update(
      'conversations',
      {
        'pinned_message_id': messageId,
        'pinned_preview': previewText,
      },
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [channelId, channelType],
    );
  }

  Future<void> clearPinnedMessage(String channelId, int channelType) async {
    await setPinnedMessage(channelId, channelType, '', '');
  }

  Future<void> insertMessage(ChatMessage msg) async {
    await _requireDb.insert(
      'messages',
      msg.toDbMap(),
      conflictAlgorithm: ConflictAlgorithm.ignore,
    );
  }

  Future<List<ChatMessage>> listMessages(
    String channelId,
    int channelType, {
    bool recalledOnly = false,
    String searchQuery = '',
  }) async {
    final whereParts = <String>['channel_id = ?', 'channel_type = ?'];
    final args = <Object?>[channelId, channelType];
    if (recalledOnly) {
      whereParts.add('is_recalled = 1');
    }
    if (searchQuery.trim().isNotEmpty) {
      whereParts.add('(text LIKE ? OR file_name LIKE ?)');
      final pattern = '%${searchQuery.trim()}%';
      args.add(pattern);
      args.add(pattern);
    }
    final rows = await _requireDb.query(
      'messages',
      where: whereParts.join(' AND '),
      whereArgs: args,
      orderBy: 'created_at ASC',
    );
    return rows.map(ChatMessage.fromDbMap).toList();
  }

  /// Queries categorized shared media for the right-side Info & Media Drawer:
  /// category in {'photos', 'files', 'voice', 'links', 'recalled'}.
  Future<List<ChatMessage>> listSharedMedia(
    String channelId,
    int channelType, {
    required String category,
  }) async {
    final whereParts = <String>['channel_id = ?', 'channel_type = ?'];
    final args = <Object?>[channelId, channelType];
    switch (category) {
      case 'photos':
        whereParts.add('msg_type = ?');
        args.add(MsgTypes.image);
        break;
      case 'files':
        whereParts.add('msg_type = ?');
        args.add(MsgTypes.file);
        break;
      case 'voice':
        whereParts.add('msg_type = ?');
        args.add(MsgTypes.voice);
        break;
      case 'links':
        whereParts.add("(text LIKE '%http://%' OR text LIKE '%https://%')");
        break;
      case 'recalled':
        whereParts.add('is_recalled = 1');
        break;
    }
    final rows = await _requireDb.query(
      'messages',
      where: whereParts.join(' AND '),
      whereArgs: args,
      orderBy: 'created_at DESC',
      limit: 200,
    );
    return rows.map(ChatMessage.fromDbMap).toList();
  }

  Future<List<ChatMessage>> searchAllMessages(String query) async {
    if (query.trim().isEmpty) return [];
    final pattern = '%${query.trim()}%';
    final rows = await _requireDb.query(
      'messages',
      where: 'text LIKE ? OR file_name LIKE ?',
      whereArgs: [pattern, pattern],
      orderBy: 'created_at DESC',
      limit: 80,
    );
    return rows.map(ChatMessage.fromDbMap).toList();
  }

  Future<void> applyEditSignal(String messageId, String newText) async {
    final rows = await _requireDb.query(
      'messages',
      where: 'message_id = ?',
      whereArgs: [messageId],
      limit: 1,
    );
    if (rows.isEmpty) return;
    final orig = ChatMessage.fromDbMap(rows.first);
    final updatedHistory = [...orig.editHistory, orig.text];
    await _requireDb.update(
      'messages',
      {
        'text': newText,
        'is_edited': 1,
        'edit_history': jsonEncode(updatedHistory),
      },
      where: 'message_id = ?',
      whereArgs: [messageId],
    );
  }

  Future<void> setMessageReactions(
    String messageId,
    Map<String, List<String>> reactions,
  ) async {
    await _requireDb.update(
      'messages',
      {'reactions_json': jsonEncode(reactions)},
      where: 'message_id = ?',
      whereArgs: [messageId],
    );
  }

  Future<Map<String, List<String>>> toggleLocalReaction(
    String messageId,
    String uid,
    String emoji,
  ) async {
    final rows = await _requireDb.query(
      'messages',
      where: 'message_id = ?',
      whereArgs: [messageId],
      limit: 1,
    );
    if (rows.isEmpty) return {};
    final msg = ChatMessage.fromDbMap(rows.first);
    final updated = <String, List<String>>{};
    msg.reactions.forEach((k, v) => updated[k] = List<String>.from(v));

    final list = updated[emoji] ?? <String>[];
    if (list.contains(uid)) {
      list.remove(uid);
      if (list.isEmpty) {
        updated.remove(emoji);
      } else {
        updated[emoji] = list;
      }
    } else {
      list.add(uid);
      updated[emoji] = list;
    }

    await setMessageReactions(messageId, updated);
    return updated;
  }

  Future<void> updatePollData(PollModel poll) async {
    final encoded = jsonEncode(poll.toJson());
    if (poll.messageId.isNotEmpty) {
      final count = await _requireDb.update(
        'messages',
        {'poll_json': encoded},
        where: 'message_id = ?',
        whereArgs: [poll.messageId],
      );
      if (count > 0) return;
    }
    // Fallback: match by poll_id inside poll_json
    final rows = await _requireDb.query(
      'messages',
      where: 'msg_type = ?',
      whereArgs: [MsgTypes.poll],
    );
    for (final r in rows) {
      final m = ChatMessage.fromDbMap(r);
      if (m.pollData?.pollId == poll.pollId) {
        await _requireDb.update(
          'messages',
          {'poll_json': encoded},
          where: 'message_id = ?',
          whereArgs: [m.messageId],
        );
        return;
      }
    }
  }

  /// Anti-recall retention handler:
  /// NEVER deletes the row. If [retainOriginal] is true, original text & media
  /// remain intact and are flagged with is_recalled=1. Otherwise text is redacted.
  Future<ChatMessage?> applyRecallSignal({
    required String messageId,
    required String recalledBy,
    required bool retainOriginal,
    DateTime? recalledAt,
  }) async {
    final rows = await _requireDb.query(
      'messages',
      where: 'message_id = ?',
      whereArgs: [messageId],
      limit: 1,
    );
    if (rows.isEmpty) return null;
    final orig = ChatMessage.fromDbMap(rows.first);
    final ts = (recalledAt ?? DateTime.now()).millisecondsSinceEpoch;
    final updates = <String, Object?>{
      'is_recalled': 1,
      'recalled_by': recalledBy,
      'recalled_at': ts,
      'is_redacted': retainOriginal ? 0 : 1,
    };
    if (!retainOriginal) {
      updates['text'] = '[对方已撤回一条消息]';
    }
    await _requireDb.update(
      'messages',
      updates,
      where: 'message_id = ?',
      whereArgs: [messageId],
    );
    await _requireDb.update(
      'conversations',
      {'has_recalled': 1},
      where: 'channel_id = ? AND channel_type = ?',
      whereArgs: [orig.channelId, orig.channelType],
    );
    final updatedRows = await _requireDb.query(
      'messages',
      where: 'message_id = ?',
      whereArgs: [messageId],
      limit: 1,
    );
    return updatedRows.isEmpty ? null : ChatMessage.fromDbMap(updatedRows.first);
  }

  Future<void> markChannelMessagesReadByPeer(
      String channelId, int channelType, String selfUid) async {
    await _requireDb.update(
      'messages',
      {'is_read_by_peer': 1},
      where: 'channel_id = ? AND channel_type = ? AND from_uid = ?',
      whereArgs: [channelId, channelType, selfUid],
    );
  }

  Future<void> deleteMessageLocally(String messageId) async {
    await _requireDb.delete(
      'messages',
      where: 'message_id = ?',
      whereArgs: [messageId],
    );
  }

  // Scheduled Messages
  Future<void> upsertScheduledMessage(ScheduledMessageItem item) async {
    await _requireDb.insert(
      'scheduled_messages',
      item.toDbMap(),
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
  }

  Future<List<ScheduledMessageItem>> listScheduledMessages({
    String? channelId,
    int? channelType,
    bool pendingOnly = false,
  }) async {
    final whereParts = <String>[];
    final args = <Object?>[];
    if (channelId != null && channelType != null) {
      whereParts.add('channel_id = ? AND channel_type = ?');
      args.add(channelId);
      args.add(channelType);
    }
    if (pendingOnly) {
      whereParts.add("status = 'pending'");
    }
    final rows = await _requireDb.query(
      'scheduled_messages',
      where: whereParts.isEmpty ? null : whereParts.join(' AND '),
      whereArgs: args.isEmpty ? null : args,
      orderBy: 'send_at ASC',
    );
    return rows.map(ScheduledMessageItem.fromDbMap).toList();
  }

  Future<void> updateScheduledStatus(
    String id,
    String status, {
    String errorMessage = '',
  }) async {
    await _requireDb.update(
      'scheduled_messages',
      {'status': status, 'error_message': errorMessage},
      where: 'id = ?',
      whereArgs: [id],
    );
  }

  Future<void> deleteScheduledMessage(String id) async {
    await _requireDb.delete(
      'scheduled_messages',
      where: 'id = ?',
      whereArgs: [id],
    );
  }

  // Folders
  Future<void> saveFolder(ChatFolder folder) async {
    await _requireDb.insert(
      'folders',
      {
        'id': folder.id,
        'name': folder.name,
        'color_hex': folder.colorHex,
        'icon_name': folder.iconName,
        'sort_order': folder.sortOrder,
      },
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
    await _requireDb.delete(
      'folder_items',
      where: 'folder_id = ?',
      whereArgs: [folder.id],
    );
    for (final key in folder.channelKeys) {
      await _requireDb.insert(
        'folder_items',
        {'folder_id': folder.id, 'channel_key': key},
        conflictAlgorithm: ConflictAlgorithm.ignore,
      );
    }
  }

  Future<void> deleteFolder(String folderId) async {
    await _requireDb.delete('folders', where: 'id = ?', whereArgs: [folderId]);
    await _requireDb
        .delete('folder_items', where: 'folder_id = ?', whereArgs: [folderId]);
  }

  Future<List<ChatFolder>> listFolders() async {
    final rows = await _requireDb.query('folders', orderBy: 'sort_order ASC');
    final out = <ChatFolder>[];
    for (final r in rows) {
      final id = r['id'] as String;
      final itemRows = await _requireDb.query(
        'folder_items',
        where: 'folder_id = ?',
        whereArgs: [id],
      );
      out.add(ChatFolder(
        id: id,
        name: r['name'] as String,
        colorHex: r['color_hex'] as String,
        iconName: r['icon_name'] as String,
        sortOrder: (r['sort_order'] as int?) ?? 0,
        channelKeys:
            itemRows.map((it) => it['channel_key'] as String).toSet(),
      ));
    }
    return out;
  }

  // Quick Replies
  Future<void> saveQuickReply(QuickReplyTemplate qr) async {
    await _requireDb.insert(
      'quick_replies',
      {
        'id': qr.id,
        'category': qr.category,
        'title': qr.title,
        'content': qr.content,
      },
      conflictAlgorithm: ConflictAlgorithm.replace,
    );
  }

  Future<void> deleteQuickReply(String id) async {
    await _requireDb.delete('quick_replies', where: 'id = ?', whereArgs: [id]);
  }

  Future<List<QuickReplyTemplate>> listQuickReplies() async {
    final rows = await _requireDb.query('quick_replies');
    return rows
        .map((r) => QuickReplyTemplate(
              id: r['id'] as String,
              category: r['category'] as String,
              title: r['title'] as String,
              content: r['content'] as String,
            ))
        .toList();
  }

  /// Export chat history to JSON, TXT, or HTML (preserving recalled messages).
  static String formatExport({
    required String conversationTitle,
    required List<ChatMessage> messages,
    required String format, // json, txt, html
  }) {
    final fmt = DateFormat('yyyy-MM-dd HH:mm:ss');
    switch (format.toLowerCase()) {
      case 'json':
        return const JsonEncoder.withIndent('  ').convert({
          'brand': '发电报 (FaDianBao)',
          'conversation': conversationTitle,
          'exported_at': DateTime.now().toIso8601String(),
          'message_count': messages.length,
          'messages': messages
              .map((m) => {
                    'message_id': m.messageId,
                    'from_uid': m.fromUid,
                    'from_name': m.fromName,
                    'type': m.msgType,
                    'text': m.text,
                    'file_name': m.fileName,
                    'forwarded_from': m.forwardedFrom,
                    'reactions': m.reactions,
                    'is_edited': m.isEdited,
                    'is_recalled': m.isRecalled,
                    'recalled_by': m.recalledBy,
                    'recalled_at': m.recalledAt?.toIso8601String(),
                    'created_at': m.createdAt.toIso8601String(),
                  })
              .toList(),
        });
      case 'html':
        final buf = StringBuffer()
          ..writeln('<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">')
          ..writeln('<title>发电报聊天记录 - ${_escHtml(conversationTitle)}</title>')
          ..writeln('<style>body{font-family:system-ui,sans-serif;max-width:780px;margin:24px auto;background:#f3f8f5;color:#141f18;padding:16px}'
              '.msg{background:#fff;border:1px solid #e2ebe5;border-radius:12px;padding:12px 16px;margin-bottom:10px}'
              '.recalled{border-left:4px solid #f59e0b;background:#fffbeb}'
              '.meta{font-size:12px;color:#64746b;margin-bottom:6px}'
              '.badge{display:inline-block;background:#fef3c7;color:#92400e;border-radius:6px;padding:2px 6px;font-size:11px;margin-left:8px}</style></head><body>')
          ..writeln('<h2>发电报 · ${_escHtml(conversationTitle)}</h2>');
        for (final m in messages) {
          final cls = m.isRecalled ? 'msg recalled' : 'msg';
          final badge = m.isRecalled
              ? '<span class="badge">已撤回 · 本地已留存</span>'
              : (m.isEdited ? '<span class="badge">已编辑</span>' : '');
          buf.writeln('<div class="$cls">');
          buf.writeln(
              '<div class="meta"><strong>${_escHtml(m.fromName.isNotEmpty ? m.fromName : m.fromUid)}</strong> · ${fmt.format(m.createdAt)}$badge</div>');
          buf.writeln('<div>${_escHtml(m.previewText)}</div>');
          buf.writeln('</div>');
        }
        buf.writeln('</body></html>');
        return buf.toString();
      default:
        final buf = StringBuffer()
          ..writeln('=== 发电报 (FaDianBao) 聊天记录导出 ===')
          ..writeln('会话: $conversationTitle')
          ..writeln('导出时间: ${fmt.format(DateTime.now())}')
          ..writeln('消息总数: ${messages.length}')
          ..writeln('----------------------------------------');
        for (final m in messages) {
          final flags = <String>[];
          if (m.isEdited) flags.add('已编辑');
          if (m.isRecalled) flags.add('已撤回·本地已留存');
          final flagStr = flags.isEmpty ? '' : ' [${flags.join('/')}]';
          buf.writeln(
              '[${fmt.format(m.createdAt)}] ${m.fromName.isNotEmpty ? m.fromName : m.fromUid}$flagStr: ${m.text.isNotEmpty ? m.text : m.previewText}');
        }
        return buf.toString();
    }
  }

  static String _escHtml(String input) => input
      .replaceAll('&', '&amp;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
      .replaceAll('"', '&quot;');
}
