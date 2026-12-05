import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:uuid/uuid.dart';
import 'package:wukong_easy_sdk/wukong_easy_sdk.dart';

import '../../brand/brand_config.dart';
import '../models/models.dart';
import '../network/api_client.dart';
import '../storage/account_database.dart';

class AccountSession {
  AccountProfile profile;
  final AccountDatabase db;
  WuKongEasySDK? sdk;
  bool connected;
  List<ChatConversation> conversations;
  List<ChatFolder> folders;
  List<QuickReplyTemplate> quickReplies;
  List<BroadcastTaskRecord> broadcastTasks;
  Map<String, List<ChatMessage>> messageCache;

  AccountSession({
    required this.profile,
    required this.db,
    this.sdk,
    this.connected = false,
    List<ChatConversation>? conversations,
    List<ChatFolder>? folders,
    List<QuickReplyTemplate>? quickReplies,
    List<BroadcastTaskRecord>? broadcastTasks,
    Map<String, List<ChatMessage>>? messageCache,
  })  : conversations = conversations ?? [],
        folders = folders ?? [],
        quickReplies = quickReplies ?? [],
        broadcastTasks = broadcastTasks ?? [],
        messageCache = messageCache ?? {};

  int get totalUnread =>
      conversations.fold<int>(0, (sum, c) => sum + c.unreadCount);
}

class AccountManager extends ChangeNotifier {
  static const _kSavedAccounts = 'fdb_saved_accounts_v1';
  static const _kActiveAccount = 'fdb_active_account_v1';
  static const _kThemeMode = 'fdb_theme_mode_v1';
  static const _kMobileAllAlive = 'fdb_mobile_all_alive_v1';
  static const _kLastServerApi = 'fdb_last_server_api_v1';
  static const _kLastServerWs = 'fdb_last_server_ws_v1';

  final Map<String, AccountSession> _sessions = {};
  final _uuid = const Uuid();

  String? _activeAccountId;
  String? _selectedChannelKey;
  String? _selectedFolderId;
  bool _recalledOnlyFilter = false;
  ThemeMode _themeMode = ThemeMode.light;
  bool _mobileAllAlive = false;
  String _lastApiUrl = BrandConfig.defaultApiUrl;
  String _lastWsUrl = BrandConfig.defaultWsUrl;
  bool _initialized = false;

  // Demo-mode simulated admin state
  final List<Map<String, dynamic>> demoInvites = [
    {
      'code': 'FDB2026',
      'max_uses': 100,
      'used_count': 3,
      'enabled': true,
      'created_by': 'u_demo_main',
    },
    {
      'code': 'VIP-8888',
      'max_uses': 20,
      'used_count': 1,
      'enabled': true,
      'created_by': 'u_demo_main',
    },
  ];

  bool get isInitialized => _initialized;
  bool get hasAccounts => _sessions.isNotEmpty;
  List<AccountSession> get sessions => _sessions.values.toList();
  String? get activeAccountId => _activeAccountId;
  AccountSession? get activeSession =>
      _activeAccountId != null ? _sessions[_activeAccountId!] : null;
  String? get selectedChannelKey => _selectedChannelKey;
  String? get selectedFolderId => _selectedFolderId;
  bool get recalledOnlyFilter => _recalledOnlyFilter;
  ThemeMode get themeMode => _themeMode;
  bool get mobileAllAlive => _mobileAllAlive;
  String get lastApiUrl => _lastApiUrl;
  String get lastWsUrl => _lastWsUrl;

  bool get _isDesktop =>
      !kIsWeb && (Platform.isWindows || Platform.isLinux || Platform.isMacOS);

  ChatConversation? get selectedConversation {
    final s = activeSession;
    if (s == null || _selectedChannelKey == null) return null;
    for (final c in s.conversations) {
      if (c.channelKey == _selectedChannelKey) return c;
    }
    return null;
  }

  List<ChatMessage> get activeMessages {
    final s = activeSession;
    final key = _selectedChannelKey;
    if (s == null || key == null) return const [];
    final all = s.messageCache[key] ?? const [];
    if (!_recalledOnlyFilter) return all;
    return all.where((m) => m.isRecalled).toList();
  }

  List<ChatConversation> filteredConversations(String searchQuery) {
    final s = activeSession;
    if (s == null) return const [];
    Iterable<ChatConversation> list = s.conversations;
    if (_selectedFolderId != null) {
      final folder = s.folders.where((f) => f.id == _selectedFolderId);
      if (folder.isNotEmpty) {
        final keys = folder.first.channelKeys;
        list = list.where((c) => keys.contains(c.channelKey));
      }
    }
    final q = searchQuery.trim().toLowerCase();
    if (q.isNotEmpty) {
      list = list.where((c) =>
          c.title.toLowerCase().contains(q) ||
          c.lastMessage.toLowerCase().contains(q) ||
          c.subtitle.toLowerCase().contains(q));
    }
    return list.toList();
  }

  Future<void> initialize() async {
    final prefs = await SharedPreferences.getInstance();
    final tm = prefs.getString(_kThemeMode);
    if (tm == 'dark') {
      _themeMode = ThemeMode.dark;
    } else if (tm == 'system') {
      _themeMode = ThemeMode.system;
    } else {
      _themeMode = ThemeMode.light;
    }
    _mobileAllAlive = prefs.getBool(_kMobileAllAlive) ?? false;
    _lastApiUrl = prefs.getString(_kLastServerApi) ?? BrandConfig.defaultApiUrl;
    _lastWsUrl = prefs.getString(_kLastServerWs) ?? BrandConfig.defaultWsUrl;

    final rawAccounts = prefs.getString(_kSavedAccounts);
    final savedActive = prefs.getString(_kActiveAccount);
    if (rawAccounts != null && rawAccounts.isNotEmpty) {
      try {
        final decoded = (jsonDecode(rawAccounts) as List)
            .cast<Map<String, dynamic>>();
        for (final j in decoded) {
          final prof = AccountProfile.fromJson(j);
          await _mountSession(prof, connectNow: _isDesktop || _mobileAllAlive);
        }
      } catch (_) {}
    }

    if (_sessions.isNotEmpty) {
      _activeAccountId = (savedActive != null && _sessions.containsKey(savedActive))
          ? savedActive
          : _sessions.keys.first;
      final active = activeSession!;
      if (!active.connected && !active.profile.isDemo) {
        unawaited(_connectSdk(active));
      }
      if (active.conversations.isNotEmpty) {
        _selectedChannelKey = active.conversations.first.channelKey;
        await _loadMessagesFor(active, active.conversations.first);
      }
    }

    _initialized = true;
    notifyListeners();
  }

  Future<void> setThemeMode(ThemeMode mode) async {
    _themeMode = mode;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(
      _kThemeMode,
      mode == ThemeMode.dark
          ? 'dark'
          : (mode == ThemeMode.system ? 'system' : 'light'),
    );
    notifyListeners();
  }

  Future<void> setMobileAllAlive(bool enabled) async {
    _mobileAllAlive = enabled;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setBool(_kMobileAllAlive, enabled);
    if (enabled) {
      for (final s in _sessions.values) {
        if (!s.profile.isDemo && !s.connected) {
          unawaited(_connectSdk(s));
        }
      }
    } else if (!_isDesktop) {
      for (final s in _sessions.values) {
        if (s.profile.accountId != _activeAccountId) {
          _disconnectSdk(s);
        }
      }
    }
    notifyListeners();
  }

  Future<void> saveLastServer(String apiUrl, String wsUrl) async {
    _lastApiUrl = apiUrl.trim();
    _lastWsUrl = wsUrl.trim();
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kLastServerApi, _lastApiUrl);
    await prefs.setString(_kLastServerWs, _lastWsUrl);
  }

  Future<void> _persistAccounts() async {
    final prefs = await SharedPreferences.getInstance();
    final list = _sessions.values.map((s) => s.profile.toJson()).toList();
    await prefs.setString(_kSavedAccounts, jsonEncode(list));
    if (_activeAccountId != null) {
      await prefs.setString(_kActiveAccount, _activeAccountId!);
    } else {
      await prefs.remove(_kActiveAccount);
    }
  }

  Future<AccountSession> _mountSession(
    AccountProfile profile, {
    required bool connectNow,
    String? customDbPath,
  }) async {
    final db = AccountDatabase(profile.accountId);
    await db.open(customPath: customDbPath);
    final convs = await db.listConversations();
    final folders = await db.listFolders();
    final qrs = await db.listQuickReplies();
    final session = AccountSession(
      profile: profile,
      db: db,
      connected: profile.isDemo,
      conversations: convs,
      folders: folders,
      quickReplies: qrs,
    );
    _sessions[profile.accountId] = session;
    if (connectNow && !profile.isDemo) {
      unawaited(_connectSdk(session));
    }
    return session;
  }

  Future<void> _connectSdk(AccountSession session) async {
    if (session.profile.isDemo) {
      session.connected = true;
      notifyListeners();
      return;
    }
    try {
      session.sdk?.dispose();
      final sdk = WuKongEasySDK.createInstance();
      final flag = _isDesktop ? WuKongDeviceFlag.pc : WuKongDeviceFlag.app;
      await sdk.init(WuKongConfig(
        serverUrl: session.profile.wsUrl,
        uid: session.profile.uid,
        token: session.profile.imToken,
        deviceFlag: flag,
      ));
      sdk.addEventListener<ConnectResult>(WuKongEvent.connect, (_) {
        session.connected = true;
        notifyListeners();
      });
      sdk.addEventListener<DisconnectInfo>(WuKongEvent.disconnect, (_) {
        session.connected = false;
        notifyListeners();
      });
      sdk.addEventListener<Message>(WuKongEvent.message, (Message msg) {
        unawaited(_handleIncomingWuKongMessage(session, msg));
      });
      session.sdk = sdk;
      await sdk.connect();
      session.connected = true;
      notifyListeners();
    } catch (_) {
      session.connected = false;
      notifyListeners();
    }
  }

  void _disconnectSdk(AccountSession session) {
    try {
      session.sdk?.dispose();
    } catch (_) {}
    session.sdk = null;
    if (!session.profile.isDemo) {
      session.connected = false;
    }
  }

  Future<void> _handleIncomingWuKongMessage(
      AccountSession session, Message raw) async {
    Map<String, dynamic> payload = {};
    if (raw.payload is Map<String, dynamic>) {
      payload = raw.payload as Map<String, dynamic>;
    } else if (raw.payload is String) {
      try {
        payload = jsonDecode(raw.payload as String) as Map<String, dynamic>;
      } catch (_) {
        payload = {'type': MsgTypes.text, 'text': raw.payload.toString()};
      }
    }
    final type = (payload['type'] as int?) ?? MsgTypes.text;
    final chType = raw.channelType.value;
    // For 1v1 incoming from peer, peer channelId is fromUid
    final effectiveChannelId =
        (chType == ChannelTypes.person && raw.fromUid != session.profile.uid)
            ? raw.fromUid
            : raw.channelId;

    if (type == MsgTypes.recallCmd) {
      final targetId = (payload['target_msg_id'] as String?) ?? '';
      final opUid = (payload['operator_uid'] as String?) ?? raw.fromUid;
      final policy = (payload['anti_recall_policy'] as String?) ??
          session.profile.antiRecallPolicy;
      final retain =
          policy == 'all_users' || session.profile.isAdmin;
      await session.db.applyRecallSignal(
        messageId: targetId,
        recalledBy: opUid,
        retainOriginal: retain,
      );
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    if (type == MsgTypes.editCmd) {
      final targetId = (payload['target_msg_id'] as String?) ?? '';
      final newText = (payload['new_text'] as String?) ?? '';
      await session.db.applyEditSignal(targetId, newText);
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    if (type == MsgTypes.readCmd) {
      await session.db.markChannelMessagesReadByPeer(
        effectiveChannelId,
        chType,
        session.profile.uid,
      );
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    final msgId = (payload['message_id'] as String?) ??
        (raw.messageId.isNotEmpty ? raw.messageId : _uuid.v4());
    final chatMsg = ChatMessage(
      messageId: msgId,
      channelId: effectiveChannelId,
      channelType: chType,
      fromUid: raw.fromUid,
      fromName: (payload['from_name'] as String?) ?? raw.fromUid,
      msgType: type,
      text: (payload['text'] as String?) ?? '',
      mediaUrl: (payload['url'] as String?) ?? '',
      fileName: (payload['file_name'] as String?) ?? '',
      fileSize: (payload['file_size'] as int?) ?? 0,
      durationMs: (payload['duration_ms'] as int?) ?? 0,
      replyToId: (payload['reply_to_id'] as String?) ?? '',
      replyPreview: (payload['reply_preview'] as String?) ?? '',
      createdAt: raw.timestamp > 0
          ? DateTime.fromMillisecondsSinceEpoch(raw.timestamp * 1000)
          : DateTime.now(),
    );
    await session.db.insertMessage(chatMsg);

    final key = '$chType:$effectiveChannelId';
    final isCurrentFocused =
        session.profile.accountId == _activeAccountId &&
            _selectedChannelKey == key;

    final existingIdx =
        session.conversations.indexWhere((c) => c.channelKey == key);
    final prev = existingIdx >= 0 ? session.conversations[existingIdx] : null;
    final updatedConv = ChatConversation(
      channelId: effectiveChannelId,
      channelType: chType,
      title: prev?.title ?? effectiveChannelId,
      subtitle: prev?.subtitle ?? (chType == ChannelTypes.group ? '私有群聊' : '在线'),
      lastMessage: chatMsg.previewText,
      lastMessageAt: chatMsg.createdAt,
      unreadCount: isCurrentFocused ? 0 : ((prev?.unreadCount ?? 0) + 1),
      isPinned: prev?.isPinned ?? false,
      hasRecalled: prev?.hasRecalled ?? false,
      memberCount: prev?.memberCount ?? 2,
    );
    await session.db.upsertConversation(updatedConv);
    await _refreshSessionView(session, effectiveChannelId, chType);
  }

  Future<void> _refreshSessionView(
      AccountSession session, String channelId, int channelType) async {
    session.conversations = await session.db.listConversations();
    final key = '$channelType:$channelId';
    session.messageCache[key] =
        await session.db.listMessages(channelId, channelType);
    notifyListeners();
  }

  Future<void> loginToServer({
    required String apiUrl,
    required String wsUrl,
    required String login,
    required String password,
  }) async {
    await saveLastServer(apiUrl, wsUrl);
    final client = ApiClient(apiUrl);
    final flag = _isDesktop ? 2 : 0;
    final data =
        await client.login(login: login, password: password, deviceFlag: flag);
    await _finishServerAuth(apiUrl, wsUrl, data);
  }

  Future<void> registerToServer({
    required String apiUrl,
    required String wsUrl,
    required String username,
    required String nickname,
    required String password,
    required String inviteCode,
  }) async {
    await saveLastServer(apiUrl, wsUrl);
    final client = ApiClient(apiUrl);
    final flag = _isDesktop ? 2 : 0;
    final data = await client.register(
      username: username,
      nickname: nickname,
      password: password,
      inviteCode: inviteCode,
      deviceFlag: flag,
    );
    await _finishServerAuth(apiUrl, wsUrl, data);
  }

  Future<void> _finishServerAuth(
      String apiUrl, String wsUrl, Map<String, dynamic> data) async {
    final user = data['user'] as Map<String, dynamic>;
    final settings = (data['settings'] as Map<String, dynamic>?) ?? {};
    final resolvedWs =
        wsUrl.isNotEmpty ? wsUrl : ((data['ws_url'] as String?) ?? _lastWsUrl);
    final uid = user['uid'] as String;
    final accountId = 'srv_${uid}_${apiUrl.hashCode.abs()}';

    final profile = AccountProfile(
      accountId: accountId,
      uid: uid,
      username: user['username'] as String,
      nickname: (user['nickname'] as String?) ?? (user['username'] as String),
      role: (user['role'] as String?) ?? 'member',
      apiUrl: apiUrl,
      wsUrl: resolvedWs,
      jwtToken: data['token'] as String,
      imToken: (data['im_token'] as String?) ?? '',
      isDemo: false,
      antiRecallPolicy:
          (settings['anti_recall_policy'] as String?) ?? 'all_users',
      broadcastPolicy: (settings['broadcast_policy'] as String?) ?? 'all_users',
      registrationMode:
          (settings['registration_mode'] as String?) ?? 'invite_only',
    );

    final session = await _mountSession(profile, connectNow: true);
    _activeAccountId = accountId;
    _selectedFolderId = null;
    await _syncRemoteAccountData(session);
    await _persistAccounts();
    if (session.conversations.isNotEmpty) {
      await selectConversation(session.conversations.first);
    } else {
      _selectedChannelKey = null;
    }
    notifyListeners();
  }

  Future<void> _syncRemoteAccountData(AccountSession session) async {
    if (session.profile.isDemo) return;
    final api = ApiClient(session.profile.apiUrl,
        jwtToken: session.profile.jwtToken);
    try {
      final contacts = await api.listContacts();
      for (final c in contacts) {
        final uid = c['uid'] as String;
        final title = ((c['remark'] as String?)?.isNotEmpty == true)
            ? c['remark'] as String
            : ((c['nickname'] as String?) ?? (c['username'] as String));
        await session.db.upsertConversation(ChatConversation(
          channelId: uid,
          channelType: ChannelTypes.person,
          title: title,
          subtitle: '@${c['username']}',
          lastMessage: '点击开始私有安全对话',
          lastMessageAt: DateTime.now(),
        ));
      }
      final groups = await api.listGroups();
      for (final g in groups) {
        final members = (g['member_uids'] as List?)?.length ?? 2;
        await session.db.upsertConversation(ChatConversation(
          channelId: g['group_id'] as String,
          channelType: ChannelTypes.group,
          title: g['name'] as String,
          subtitle: '$members 位成员',
          lastMessage: (g['announcement'] as String?)?.isNotEmpty == true
              ? g['announcement'] as String
              : '群聊已就绪',
          lastMessageAt: DateTime.now(),
          memberCount: members,
        ));
      }
      final remoteFolders = await api.listFolders();
      for (final rf in remoteFolders) {
        final items = ((rf['items'] as List?) ?? [])
            .map((it) => '${it['channel_type']}:${it['channel_id']}')
            .toSet();
        await session.db.saveFolder(ChatFolder(
          id: rf['id'] as String,
          name: rf['name'] as String,
          colorHex: (rf['color_hex'] as String?) ?? '#16A34A',
          iconName: (rf['icon_name'] as String?) ?? 'folder',
          sortOrder: (rf['sort_order'] as int?) ?? 0,
          channelKeys: items,
        ));
      }
      session.conversations = await session.db.listConversations();
      session.folders = await session.db.listFolders();
    } catch (_) {}
  }

  /// Launches a full interactive 2-account local workspace so users can test
  /// every single FaDianBao feature immediately after installing the .exe/.apk.
  Future<void> startLocalDemoWorkspace({bool useInMemoryDb = false}) async {
    final now = DateTime.now();

    final mainProfile = AccountProfile(
      accountId: 'demo_main',
      uid: 'u_demo_main',
      username: 'linmo',
      nickname: '林默 · 主号',
      role: 'super_admin',
      apiUrl: _lastApiUrl,
      wsUrl: _lastWsUrl,
      jwtToken: 'demo_jwt_main',
      imToken: 'demo_im_main',
      isDemo: true,
      antiRecallPolicy: 'all_users',
      broadcastPolicy: 'all_users',
      registrationMode: 'invite_only',
    );
    final subProfile = AccountProfile(
      accountId: 'demo_service',
      uid: 'u_demo_service',
      username: 'kefu01',
      nickname: '发电报客服 · 副号',
      role: 'member',
      apiUrl: _lastApiUrl,
      wsUrl: _lastWsUrl,
      jwtToken: 'demo_jwt_sub',
      imToken: 'demo_im_sub',
      isDemo: true,
      antiRecallPolicy: 'all_users',
      broadcastPolicy: 'all_users',
      registrationMode: 'invite_only',
    );

    final mainSession = await _mountSession(
      mainProfile,
      connectNow: false,
      customDbPath: useInMemoryDb ? ':memory:' : null,
    );
    final subSession = await _mountSession(
      subProfile,
      connectNow: false,
      customDbPath: useInMemoryDb ? ':memory:' : null,
    );

    if (mainSession.conversations.isEmpty) {
      await _seedMainDemoAccount(mainSession, now);
    }
    if (subSession.conversations.isEmpty) {
      await _seedSubDemoAccount(subSession, now);
    }

    _activeAccountId = mainProfile.accountId;
    _selectedFolderId = null;
    if (!useInMemoryDb) {
      await _persistAccounts();
    }
    if (mainSession.conversations.isNotEmpty) {
      await selectConversation(mainSession.conversations.first);
    }
    notifyListeners();
  }

  Future<void> _seedMainDemoAccount(AccountSession s, DateTime now) async {
    final c1 = ChatConversation(
      channelId: 'u_chenan',
      channelType: ChannelTypes.person,
      title: '陈安（VIP 客户）',
      subtitle: '在线 · 私有节点直连',
      lastMessage: '[已撤回·留存] 报价单先按 12,800 元发你，回头再微调',
      lastMessageAt: now.subtract(const Duration(minutes: 2)),
      unreadCount: 0,
      isPinned: true,
      hasRecalled: true,
    );
    final c2 = ChatConversation(
      channelId: 'g_core_ops',
      channelType: ChannelTypes.group,
      title: '发电报核心研发群',
      subtitle: '18 位成员 · 6 人在线',
      lastMessage: '周工：Windows 安装包和 Android APK 都已打通！',
      lastMessageAt: now.subtract(const Duration(minutes: 14)),
      unreadCount: 3,
      isPinned: true,
      memberCount: 18,
    );
    final c3 = ChatConversation(
      channelId: 'u_suqing',
      channelType: ChannelTypes.person,
      title: '苏晴 · 商务合作',
      subtitle: '5 分钟前在线',
      lastMessage: '好的，明天上午把私有部署清单同步给团队。',
      lastMessageAt: now.subtract(const Duration(hours: 1)),
      unreadCount: 1,
    );
    final c4 = ChatConversation(
      channelId: 'g_vip_channel',
      channelType: ChannelTypes.group,
      title: '重点客户通知群',
      subtitle: '42 位成员',
      lastMessage: '欢迎使用发电报私有化多端工作台！',
      lastMessageAt: now.subtract(const Duration(hours: 3)),
      memberCount: 42,
    );

    for (final c in [c1, c2, c3, c4]) {
      await s.db.upsertConversation(c);
    }

    final seedMsgs = [
      ChatMessage(
        messageId: 'demo_m1',
        channelId: 'u_chenan',
        channelType: ChannelTypes.person,
        fromUid: 'u_chenan',
        fromName: '陈安（VIP 客户）',
        text: '林总，发电报客户端桌面端和手机端装好了，消息速度非常快！',
        createdAt: now.subtract(const Duration(minutes: 18)),
      ),
      ChatMessage(
        messageId: 'demo_m2',
        channelId: 'u_chenan',
        channelType: ChannelTypes.person,
        fromUid: s.profile.uid,
        fromName: s.profile.nickname,
        text: '太好了！所有消息都走咱们自己部署的私有节点，数据完全留存在自己手里。',
        isReadByPeer: true,
        createdAt: now.subtract(const Duration(minutes: 15)),
      ),
      ChatMessage(
        messageId: 'demo_m3',
        channelId: 'u_chenan',
        channelType: ChannelTypes.person,
        fromUid: 'u_chenan',
        fromName: '陈安（VIP 客户）',
        text: '报价单先按 12,800 元发你，回头再微调',
        isRecalled: true,
        recalledBy: 'u_chenan',
        recalledAt: now.subtract(const Duration(minutes: 2)),
        createdAt: now.subtract(const Duration(minutes: 5)),
      ),
      ChatMessage(
        messageId: 'demo_m4',
        channelId: 'u_chenan',
        channelType: ChannelTypes.person,
        fromUid: 'u_chenan',
        fromName: '陈安（VIP 客户）',
        msgType: MsgTypes.voice,
        durationMs: 12000,
        text: '语音留言（示例）',
        createdAt: now.subtract(const Duration(minutes: 1)),
      ),
      ChatMessage(
        messageId: 'demo_g1',
        channelId: 'g_core_ops',
        channelType: ChannelTypes.group,
        fromUid: 'u_zhou',
        fromName: '周工',
        text: 'Windows 安装包和 Android APK 都已打通！右键任意消息可测试「撤回 → 防撤回本地留存原文」。',
        createdAt: now.subtract(const Duration(minutes: 14)),
      ),
      ChatMessage(
        messageId: 'demo_s1',
        channelId: 'u_suqing',
        channelType: ChannelTypes.person,
        fromUid: 'u_suqing',
        fromName: '苏晴 · 商务合作',
        text: '好的，明天上午把私有部署清单同步给团队。',
        createdAt: now.subtract(const Duration(hours: 1)),
      ),
      ChatMessage(
        messageId: 'demo_v1',
        channelId: 'g_vip_channel',
        channelType: ChannelTypes.group,
        fromUid: s.profile.uid,
        fromName: s.profile.nickname,
        text: '欢迎使用发电报私有化多端工作台！',
        isReadByPeer: true,
        createdAt: now.subtract(const Duration(hours: 3)),
      ),
    ];
    for (final m in seedMsgs) {
      await s.db.insertMessage(m);
    }

    await s.db.saveFolder(ChatFolder(
      id: 'fld_vip',
      name: 'VIP 客户',
      colorHex: '#16A34A',
      iconName: 'star',
      sortOrder: 1,
      channelKeys: {c1.channelKey, c3.channelKey},
    ));
    await s.db.saveFolder(ChatFolder(
      id: 'fld_groups',
      name: '核心群组',
      colorHex: '#0EA5E9',
      iconName: 'groups',
      sortOrder: 2,
      channelKeys: {c2.channelKey, c4.channelKey},
    ));

    await s.db.saveQuickReply(const QuickReplyTemplate(
      id: 'qr_1',
      category: '客户问候',
      title: '节日问候模板',
      content: '你好 {nickname}，感谢一直以来对我们的支持，发电报新版本已发布，欢迎体验！',
    ));
    await s.db.saveQuickReply(const QuickReplyTemplate(
      id: 'qr_2',
      category: '商务通知',
      title: '会议提醒',
      content: '{nickname} 您好，今天下午 15:00 项目进度沟通会请准时参加。',
    ));

    s.conversations = await s.db.listConversations();
    s.folders = await s.db.listFolders();
    s.quickReplies = await s.db.listQuickReplies();
  }

  Future<void> _seedSubDemoAccount(AccountSession s, DateTime now) async {
    final c = ChatConversation(
      channelId: 'u_guest_09',
      channelType: ChannelTypes.person,
      title: '新访客 #09',
      subtitle: '多账号独立工作区示例',
      lastMessage: '请问发电报私有服务端支持 Docker 一键部署吗？',
      lastMessageAt: now.subtract(const Duration(minutes: 4)),
      unreadCount: 2,
    );
    await s.db.upsertConversation(c);
    await s.db.insertMessage(ChatMessage(
      messageId: 'demo_sub_1',
      channelId: 'u_guest_09',
      channelType: ChannelTypes.person,
      fromUid: 'u_guest_09',
      fromName: '新访客 #09',
      text: '请问发电报私有服务端支持 Docker 一键部署吗？',
      createdAt: now.subtract(const Duration(minutes: 4)),
    ));
    s.conversations = await s.db.listConversations();
  }

  Future<void> switchAccount(String accountId) async {
    if (!_sessions.containsKey(accountId) || _activeAccountId == accountId) {
      return;
    }
    final prev = activeSession;
    if (prev != null && !_isDesktop && !_mobileAllAlive) {
      _disconnectSdk(prev);
    }
    _activeAccountId = accountId;
    _selectedFolderId = null;
    _recalledOnlyFilter = false;
    final next = activeSession!;
    if (!next.profile.isDemo && !next.connected) {
      unawaited(_connectSdk(next));
    }
    if (next.conversations.isNotEmpty) {
      await selectConversation(next.conversations.first);
    } else {
      _selectedChannelKey = null;
    }
    await _persistAccounts();
    notifyListeners();
  }

  Future<void> removeAccount(String accountId) async {
    final session = _sessions.remove(accountId);
    if (session != null) {
      _disconnectSdk(session);
      await session.db.close();
    }
    if (_activeAccountId == accountId) {
      _activeAccountId = _sessions.isNotEmpty ? _sessions.keys.first : null;
      _selectedChannelKey = null;
      _selectedFolderId = null;
      if (activeSession != null && activeSession!.conversations.isNotEmpty) {
        await selectConversation(activeSession!.conversations.first);
      }
    }
    await _persistAccounts();
    notifyListeners();
  }

  void selectFolder(String? folderId) {
    _selectedFolderId = folderId;
    notifyListeners();
  }

  void toggleRecalledOnlyFilter() {
    _recalledOnlyFilter = !_recalledOnlyFilter;
    notifyListeners();
  }

  Future<void> selectConversation(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    _selectedChannelKey = conv.channelKey;
    _recalledOnlyFilter = false;
    await s.db.markConversationRead(conv.channelId, conv.channelType);
    s.conversations = await s.db.listConversations();
    await _loadMessagesFor(s, conv);
    if (!s.profile.isDemo && s.messageCache[conv.channelKey]?.isNotEmpty == true) {
      final lastId = s.messageCache[conv.channelKey]!.last.messageId;
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api
          .sendReadReceipt(
            channelId: conv.channelId,
            channelType: conv.channelType,
            lastMsgId: lastId,
          )
          .catchError((_) {}));
    }
    notifyListeners();
  }

  Future<void> _loadMessagesFor(
      AccountSession session, ChatConversation conv) async {
    if (!session.profile.isDemo) {
      try {
        final api = ApiClient(session.profile.apiUrl,
            jwtToken: session.profile.jwtToken);
        final resp = await api.fetchHistory(conv.channelId, conv.channelType);
        final list = ((resp['messages'] as List?) ?? []).cast<Map<String, dynamic>>();
        for (final raw in list) {
          Map<String, dynamic> p = {};
          try {
            p = jsonDecode((raw['payload_json'] as String?) ?? '{}')
                as Map<String, dynamic>;
          } catch (_) {}
          final msg = ChatMessage(
            messageId: raw['message_id'] as String,
            channelId: conv.channelId,
            channelType: conv.channelType,
            fromUid: raw['from_uid'] as String,
            fromName: (p['from_name'] as String?) ?? (raw['from_uid'] as String),
            msgType: (raw['msg_type'] as int?) ?? MsgTypes.text,
            text: (p['text'] as String?) ?? '',
            mediaUrl: (p['url'] as String?) ?? '',
            fileName: (p['file_name'] as String?) ?? '',
            fileSize: (p['file_size'] as int?) ?? 0,
            durationMs: (p['duration_ms'] as int?) ?? 0,
            replyToId: (p['reply_to_id'] as String?) ?? '',
            replyPreview: (p['reply_preview'] as String?) ?? '',
            isEdited: (raw['is_edited'] as bool?) ?? false,
            isRecalled: (raw['is_recalled'] as bool?) ?? false,
            recalledBy: (raw['recalled_by'] as String?) ?? '',
            recalledAt: raw['recalled_at'] != null
                ? DateTime.tryParse(raw['recalled_at'] as String)
                : null,
            isRedacted: (p['redacted'] as bool?) ?? false,
            createdAt: DateTime.tryParse((raw['created_at'] as String?) ?? '') ??
                DateTime.now(),
          );
          await session.db.insertMessage(msg);
        }
      } catch (_) {}
    }
    session.messageCache[conv.channelKey] =
        await session.db.listMessages(conv.channelId, conv.channelType);
  }

  Future<void> sendMessage({
    required ChatConversation conv,
    required String text,
    int msgType = MsgTypes.text,
    String mediaUrl = '',
    String localPath = '',
    String fileName = '',
    int fileSize = 0,
    int durationMs = 0,
    ChatMessage? replyTo,
  }) async {
    final s = activeSession;
    if (s == null) return;
    final msgId = _uuid.v4();
    final now = DateTime.now();

    final msg = ChatMessage(
      messageId: msgId,
      channelId: conv.channelId,
      channelType: conv.channelType,
      fromUid: s.profile.uid,
      fromName: s.profile.nickname,
      msgType: msgType,
      text: text,
      mediaUrl: mediaUrl,
      localPath: localPath,
      fileName: fileName,
      fileSize: fileSize,
      durationMs: durationMs,
      replyToId: replyTo?.messageId ?? '',
      replyPreview: replyTo?.previewText ?? '',
      createdAt: now,
    );

    await s.db.insertMessage(msg);
    await s.db.upsertConversation(conv.copyWith(
      lastMessage: msg.previewText,
      lastMessageAt: now,
      unreadCount: 0,
    ));
    await _refreshSessionView(s, conv.channelId, conv.channelType);

    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.sendMessage(
        messageId: msgId,
        channelId: conv.channelId,
        channelType: conv.channelType,
        payload: {
          'type': msgType,
          'text': text,
          'from_name': s.profile.nickname,
          if (mediaUrl.isNotEmpty) 'url': mediaUrl,
          if (fileName.isNotEmpty) 'file_name': fileName,
          if (fileSize > 0) 'file_size': fileSize,
          if (durationMs > 0) 'duration_ms': durationMs,
          if (replyTo != null) 'reply_to_id': replyTo.messageId,
          if (replyTo != null) 'reply_preview': replyTo.previewText,
        },
      );
    }
  }

  Future<void> sendMediaFile({
    required ChatConversation conv,
    required File file,
    required int msgType,
    int durationMs = 0,
  }) async {
    final s = activeSession;
    if (s == null) return;
    final fileName = file.path.split(Platform.pathSeparator).last;
    final size = await file.length();
    var mediaUrl = '';
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final kind = msgType == MsgTypes.image
          ? 'image'
          : (msgType == MsgTypes.voice ? 'voice' : 'file');
      final res =
          await api.uploadMedia(file, kind: kind, durationMs: durationMs);
      mediaUrl = ((res['file'] as Map<String, dynamic>?)?['url'] as String?) ??
          '';
    }
    await sendMessage(
      conv: conv,
      text: msgType == MsgTypes.voice ? '语音消息' : '',
      msgType: msgType,
      mediaUrl: mediaUrl,
      localPath: file.path,
      fileName: fileName,
      fileSize: size,
      durationMs: durationMs,
    );
  }

  Future<void> editMessage(ChatMessage msg, String newText) async {
    final s = activeSession;
    if (s == null || newText.trim().isEmpty) return;
    await s.db.applyEditSignal(msg.messageId, newText.trim());
    await _refreshSessionView(s, msg.channelId, msg.channelType);
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.editMessage(
        messageId: msg.messageId,
        channelId: msg.channelId,
        channelType: msg.channelType,
        newText: newText.trim(),
      );
    }
  }

  Future<void> recallMessage(ChatMessage msg) async {
    final s = activeSession;
    if (s == null) return;
    final retain = s.profile.canViewRecalledOriginal;
    await s.db.applyRecallSignal(
      messageId: msg.messageId,
      recalledBy: s.profile.uid,
      retainOriginal: retain,
    );
    await _refreshSessionView(s, msg.channelId, msg.channelType);
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.recallMessage(
        messageId: msg.messageId,
        channelId: msg.channelId,
        channelType: msg.channelType,
      );
    }
  }

  Future<void> deleteMessageLocally(ChatMessage msg) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.deleteMessageLocally(msg.messageId);
    await _refreshSessionView(s, msg.channelId, msg.channelType);
  }

  Future<void> togglePinConversation(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    await s.db
        .togglePinConversation(conv.channelId, conv.channelType, !conv.isPinned);
    s.conversations = await s.db.listConversations();
    notifyListeners();
  }

  Future<void> addContactOrGroup({
    required bool isGroup,
    required String nameOrUsername,
  }) async {
    final s = activeSession;
    if (s == null || nameOrUsername.trim().isEmpty) return;
    final trimmed = nameOrUsername.trim();
    if (s.profile.isDemo) {
      final conv = ChatConversation(
        channelId: (isGroup ? 'g_' : 'u_') + _uuid.v4().substring(0, 6),
        channelType: isGroup ? ChannelTypes.group : ChannelTypes.person,
        title: trimmed,
        subtitle: isGroup ? '新建私有群聊' : '@$trimmed',
        lastMessage: isGroup ? '群聊已创建' : '已添加为好友',
        lastMessageAt: DateTime.now(),
        memberCount: isGroup ? 3 : 2,
      );
      await s.db.upsertConversation(conv);
      s.conversations = await s.db.listConversations();
      await selectConversation(conv);
      return;
    }
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    if (isGroup) {
      final res = await api.createGroup(trimmed, []);
      final g = res['group'] as Map<String, dynamic>;
      final conv = ChatConversation(
        channelId: g['group_id'] as String,
        channelType: ChannelTypes.group,
        title: g['name'] as String,
        subtitle: '私有群聊',
        lastMessage: '群聊已创建',
        lastMessageAt: DateTime.now(),
      );
      await s.db.upsertConversation(conv);
      s.conversations = await s.db.listConversations();
      await selectConversation(conv);
    } else {
      final res = await api.addContact(trimmed);
      final c = res['contact'] as Map<String, dynamic>;
      final conv = ChatConversation(
        channelId: c['uid'] as String,
        channelType: ChannelTypes.person,
        title: (c['nickname'] as String?) ?? trimmed,
        subtitle: '@${c['username']}',
        lastMessage: '已添加为好友',
        lastMessageAt: DateTime.now(),
      );
      await s.db.upsertConversation(conv);
      s.conversations = await s.db.listConversations();
      await selectConversation(conv);
    }
  }

  // Folders CRUD
  Future<void> saveFolder(ChatFolder folder) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.saveFolder(folder);
    s.folders = await s.db.listFolders();
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api
          .createFolder(
            name: folder.name,
            colorHex: folder.colorHex,
            items: folder.channelKeys.map((k) {
              final parts = k.split(':');
              return {
                'channel_type': int.tryParse(parts.first) ?? 1,
                'channel_id': parts.sublist(1).join(':'),
              };
            }).toList(),
          )
          .catchError((_) => <String, dynamic>{}));
    }
    notifyListeners();
  }

  Future<void> deleteFolder(String folderId) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.deleteFolder(folderId);
    if (_selectedFolderId == folderId) _selectedFolderId = null;
    s.folders = await s.db.listFolders();
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api.deleteFolder(folderId).catchError((_) {}));
    }
    notifyListeners();
  }

  // Quick Replies CRUD
  Future<void> saveQuickReply(QuickReplyTemplate qr) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.saveQuickReply(qr);
    s.quickReplies = await s.db.listQuickReplies();
    notifyListeners();
  }

  Future<void> deleteQuickReply(String id) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.deleteQuickReply(id);
    s.quickReplies = await s.db.listQuickReplies();
    notifyListeners();
  }

  /// Throttled Batch Broadcast with `{nickname}` / `{昵称}` template substitution.
  static String renderBroadcastTemplate(String template, String targetName) {
    return template
        .replaceAll('{nickname}', targetName)
        .replaceAll('{昵称}', targetName);
  }

  Future<BroadcastTaskRecord> runBroadcast({
    required String title,
    required String templateText,
    required List<ChatConversation> targets,
    int throttleMs = 250,
    File? attachment,
    int attachmentType = MsgTypes.text,
  }) async {
    final s = activeSession!;
    final taskId = 'bc_${_uuid.v4().substring(0, 6)}';
    final items = targets
        .map((c) => BroadcastTargetItem(
              channelId: c.channelId,
              channelType: c.channelType,
              targetName: c.title,
              renderedText: renderBroadcastTemplate(templateText, c.title),
            ))
        .toList();
    var task = BroadcastTaskRecord(
      id: taskId,
      title: title.isNotEmpty ? title : '快捷群发 (${targets.length} 个目标)',
      templateText: templateText,
      throttleMs: throttleMs,
      status: 'running',
      targets: items,
      createdAt: DateTime.now(),
    );
    s.broadcastTasks = [task, ...s.broadcastTasks];
    notifyListeners();

    final updatedTargets = List<BroadcastTargetItem>.from(items);
    for (var i = 0; i < targets.length; i++) {
      if (i > 0 && throttleMs > 0) {
        await Future<void>.delayed(Duration(milliseconds: throttleMs));
      }
      final conv = targets[i];
      try {
        if (attachment != null && attachmentType != MsgTypes.text) {
          await sendMediaFile(
            conv: conv,
            file: attachment,
            msgType: attachmentType,
          );
        }
        if (updatedTargets[i].renderedText.trim().isNotEmpty) {
          await sendMessage(
            conv: conv,
            text: updatedTargets[i].renderedText,
          );
        }
        updatedTargets[i] = updatedTargets[i].copyWith(status: 'sent');
      } catch (e) {
        updatedTargets[i] = updatedTargets[i].copyWith(
          status: 'failed',
          errorMessage: e.toString(),
        );
      }
      task = BroadcastTaskRecord(
        id: task.id,
        title: task.title,
        templateText: task.templateText,
        throttleMs: task.throttleMs,
        status: i == targets.length - 1
            ? (updatedTargets.any((t) => t.status == 'failed')
                ? 'partial'
                : 'completed')
            : 'running',
        targets: List<BroadcastTargetItem>.from(updatedTargets),
        createdAt: task.createdAt,
      );
      s.broadcastTasks = [
        task,
        ...s.broadcastTasks.where((t) => t.id != task.id),
      ];
      notifyListeners();
    }
    return task;
  }

  Future<void> updatePolicyLocalOrRemote({
    String? registrationMode,
    String? antiRecallPolicy,
    String? broadcastPolicy,
  }) async {
    final s = activeSession;
    if (s == null) return;
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.adminUpdateSettings({
        if (registrationMode != null) 'registration_mode': registrationMode,
        if (antiRecallPolicy != null) 'anti_recall_policy': antiRecallPolicy,
        if (broadcastPolicy != null) 'broadcast_policy': broadcastPolicy,
      });
    }
    s.profile = s.profile.copyWith(
      registrationMode: registrationMode,
      antiRecallPolicy: antiRecallPolicy,
      broadcastPolicy: broadcastPolicy,
    );
    if (!s.profile.isDemo) {
      await _persistAccounts();
    }
    notifyListeners();
  }
}
