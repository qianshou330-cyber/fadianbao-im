import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:path/path.dart' as p;
import 'package:shared_preferences/shared_preferences.dart';
import 'package:uuid/uuid.dart';
import 'package:wukong_easy_sdk/wukong_easy_sdk.dart';

import '../../brand/brand_config.dart';
import '../../features/chat/image_compressor.dart';
import '../../features/chat/tg_send_files_dialog.dart';
import '../../features/updater/update_service.dart';
import '../models/models.dart';
import '../network/api_client.dart';
import '../network/endpoint_router.dart';
import '../storage/account_database.dart';

class AccountSession {
  AccountProfile profile;
  final AccountDatabase db;
  WuKongEasySDK? sdk;
  bool connected;
  Timer? reconnectTimer;
  int reconnectAttempts;
  List<ChatConversation> conversations;
  List<ChatFolder> folders;
  List<QuickReplyTemplate> quickReplies;
  List<BroadcastTaskRecord> broadcastTasks;
  List<ScheduledMessageItem> scheduledMessages;
  List<StickerPack> customStickerPacks;
  Map<String, List<ChatMessage>> messageCache;

  AccountSession({
    required this.profile,
    required this.db,
    this.sdk,
    this.connected = false,
    this.reconnectTimer,
    this.reconnectAttempts = 0,
    List<ChatConversation>? conversations,
    List<ChatFolder>? folders,
    List<QuickReplyTemplate>? quickReplies,
    List<BroadcastTaskRecord>? broadcastTasks,
    List<ScheduledMessageItem>? scheduledMessages,
    List<StickerPack>? customStickerPacks,
    Map<String, List<ChatMessage>>? messageCache,
  })  : conversations = conversations ?? [],
        folders = folders ?? [],
        quickReplies = quickReplies ?? [],
        broadcastTasks = broadcastTasks ?? [],
        scheduledMessages = scheduledMessages ?? [],
        customStickerPacks = customStickerPacks ?? [],
        messageCache = messageCache ?? {};

  int get totalUnread => conversations
      .where((c) => !c.isArchived)
      .fold<int>(
        0,
        (sum, c) =>
            sum + (c.unreadCount > 0 ? c.unreadCount : (c.markedUnread ? 1 : 0)),
      );

  int get archivedUnread => conversations
      .where((c) => c.isArchived)
      .fold<int>(0, (sum, c) => sum + c.unreadCount);
}

class AccountManager extends ChangeNotifier {
  static const _kSavedAccounts = 'fdb_saved_accounts_v1';
  static const _kActiveAccount = 'fdb_active_account_v1';
  static const _kThemeMode = 'fdb_theme_mode_v1';
  static const _kMobileAllAlive = 'fdb_mobile_all_alive_v1';
  static const _kLastServerApi = 'fdb_last_server_api_v1';
  static const _kLastServerWs = 'fdb_last_server_ws_v1';
  static const _kWallpaperPreset = 'fdb_wallpaper_preset_v2';
  static const _kCustomWallpaperPath = 'fdb_custom_wallpaper_path_v2';
  static const _kMinimizeToTray = 'fdb_minimize_to_tray_v2';
  static const _kColorSchemePreset = 'fdb_color_scheme_v21';
  static const _kUpdateMirrorPrefix = 'fdb_update_mirror_v21';
  // v2.2.0 preferences
  static const _kAnimationsEnabled = 'fdb_animations_enabled_v22';
  static const _kLoopAnimatedStickers = 'fdb_loop_stickers_v22';
  static const _kSendWithCtrlEnter = 'fdb_send_ctrl_enter_v22';
  static const _kDoubleClickAction = 'fdb_double_click_action_v22';
  static const _kPreferredImageQuality = 'fdb_pref_img_quality_v22';
  static const _kPreferredGroupAlbum = 'fdb_pref_group_album_v22';
  static const _kFavoriteStickers = 'fdb_fav_stickers_v22';
  static const _kRecentStickers = 'fdb_recent_stickers_v22';
  static const _kCustomBeacons = 'fdb_custom_beacons_v22';
  static const _kRoutePublicKey = 'fdb_route_pubkey_v22';

  final Map<String, AccountSession> _sessions = {};
  final _uuid = const Uuid();
  Timer? _demoSchedulerTimer;

  late final EndpointRouter routeEngine = EndpointRouter(
    beaconUrls: const [BrandConfig.publicRouteManifestUrl],
    publicKeyB64: BrandConfig.routePublicKeyB64,
  )..addListener(_emitChanges);

  String? _activeAccountId;
  String? _selectedChannelKey;
  String? _selectedFolderId;
  bool _recalledOnlyFilter = false;
  ThemeMode _themeMode = ThemeMode.light;
  AppColorSchemePreset _colorSchemePreset = AppColorSchemePreset.tgClassic;
  WallpaperPreset _wallpaperPreset = WallpaperPreset.tgClassicDoodle;
  String _customWallpaperPath = '';
  bool _minimizeToTrayOnClose = true;
  bool _mobileAllAlive = false;
  String _lastApiUrl = BrandConfig.defaultApiUrl;
  String _lastWsUrl = BrandConfig.defaultWsUrl;
  String _updateMirrorPrefix = '';
  bool _initialized = false;

  // v2.2.0 UX & performance preferences
  bool _animationsEnabled = true;
  bool _loopAnimatedStickers = true;
  bool _sendWithCtrlEnter = false;
  DoubleClickBubbleAction _doubleClickAction = DoubleClickBubbleAction.reply;
  SendImageQuality _preferredImageQuality = SendImageQuality.standard1280;
  bool _preferredGroupAlbum = true;
  List<String> _favoriteStickerIds = [];
  List<String> _recentStickerIds = [];
  List<String> _customBeaconUrls = [];
  String _routePublicKeyB64 = BrandConfig.routePublicKeyB64;

  // Track newly-inserted message IDs for 1:1 entrance animations
  final Set<String> _recentlyAddedMsgIds = {};

  // In-app auto-updater state
  AppReleaseInfo? _availableUpdate;
  double? _updateDownloadProgress;
  bool _isCheckingUpdate = false;
  bool _isDownloadingUpdate = false;
  String? _updateStatusMessage;

  /// Optional desktop integration hooks (wired in main.dart on Windows).
  void Function(String title, String body)? onDesktopNotify;
  void Function(int totalUnread)? onUnreadChanged;
  void Function(bool minimizeToTray)? onMinimizeToTrayChanged;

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
  AppColorSchemePreset get colorSchemePreset => _colorSchemePreset;
  WallpaperPreset get wallpaperPreset => _wallpaperPreset;
  String get customWallpaperPath => _customWallpaperPath;
  bool get minimizeToTrayOnClose => _minimizeToTrayOnClose;
  bool get mobileAllAlive => _mobileAllAlive;
  String get lastApiUrl => _lastApiUrl;
  String get lastWsUrl => _lastWsUrl;
  String get updateMirrorPrefix => _updateMirrorPrefix;
  AppReleaseInfo? get availableUpdate => _availableUpdate;
  double? get updateDownloadProgress => _updateDownloadProgress;
  bool get isCheckingUpdate => _isCheckingUpdate;
  bool get isDownloadingUpdate => _isDownloadingUpdate;
  String? get updateStatusMessage => _updateStatusMessage;

  // v2.2.0 getters
  bool get animationsEnabled => _animationsEnabled;
  bool get loopAnimatedStickers => _loopAnimatedStickers;
  bool get sendWithCtrlEnter => _sendWithCtrlEnter;
  DoubleClickBubbleAction get doubleClickAction => _doubleClickAction;
  SendImageQuality get preferredImageQuality => _preferredImageQuality;
  bool get preferredGroupAlbum => _preferredGroupAlbum;
  List<String> get favoriteStickerIds => List.unmodifiable(_favoriteStickerIds);
  List<String> get recentStickerIds => List.unmodifiable(_recentStickerIds);
  List<String> get customBeaconUrls => List.unmodifiable(_customBeaconUrls);
  String get routePublicKeyB64 => _routePublicKeyB64;
  List<StickerPack> get customStickerPacks =>
      activeSession?.customStickerPacks ?? const [];

  bool consumeRecentEntrance(String messageId) =>
      _recentlyAddedMsgIds.remove(messageId);

  int get grandTotalUnread =>
      _sessions.values.fold<int>(0, (sum, s) => sum + s.totalUnread);

  int folderUnreadCount(String? folderId) {
    final s = activeSession;
    if (s == null) return 0;
    if (folderId == null) return s.totalUnread;
    final found = s.folders.where((f) => f.id == folderId);
    if (found.isEmpty) return 0;
    final keys = found.first.channelKeys;
    return s.conversations
        .where((c) => !c.isArchived && keys.contains(c.channelKey))
        .fold<int>(
          0,
          (sum, c) =>
              sum +
              (c.unreadCount > 0 ? c.unreadCount : (c.markedUnread ? 1 : 0)),
        );
  }

  bool get _isDesktop =>
      !kIsWeb && (Platform.isWindows || Platform.isLinux || Platform.isMacOS);

  @override
  void dispose() {
    _demoSchedulerTimer?.cancel();
    _demoSchedulerTimer = null;
    routeEngine.removeListener(_emitChanges);
    routeEngine.dispose();
    for (final s in _sessions.values) {
      s.reconnectTimer?.cancel();
      s.reconnectTimer = null;
      _disconnectSdk(s);
    }
    super.dispose();
  }

  void _emitChanges() {
    onUnreadChanged?.call(grandTotalUnread);
    notifyListeners();
  }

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

  List<ChatConversation> get archivedConversations {
    final s = activeSession;
    if (s == null) return const [];
    return s.conversations.where((c) => c.isArchived).toList();
  }

  List<ChatConversation> filteredConversations(
    String searchQuery, {
    bool includeArchived = false,
  }) {
    final s = activeSession;
    if (s == null) return const [];
    final q = searchQuery.trim().toLowerCase();
    Iterable<ChatConversation> list = s.conversations;
    if (q.isEmpty && !includeArchived) {
      list = list.where((c) => !c.isArchived);
    }
    if (_selectedFolderId != null) {
      final folder = s.folders.where((f) => f.id == _selectedFolderId);
      if (folder.isNotEmpty) {
        final keys = folder.first.channelKeys;
        list = list.where((c) => keys.contains(c.channelKey));
      }
    }
    if (q.isNotEmpty) {
      list = list.where((c) =>
          c.title.toLowerCase().contains(q) ||
          c.lastMessage.toLowerCase().contains(q) ||
          c.subtitle.toLowerCase().contains(q) ||
          c.draftText.toLowerCase().contains(q));
    }
    return list.toList();
  }

  List<ScheduledMessageItem> pendingScheduledFor(ChatConversation conv) {
    final s = activeSession;
    if (s == null) return const [];
    return s.scheduledMessages
        .where((m) =>
            m.channelKey == conv.channelKey && m.status == 'pending')
        .toList();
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
    _colorSchemePreset =
        AppColorSchemePreset.fromKey(prefs.getString(_kColorSchemePreset));
    _wallpaperPreset =
        WallpaperPreset.fromKey(prefs.getString(_kWallpaperPreset));
    _customWallpaperPath = prefs.getString(_kCustomWallpaperPath) ?? '';
    _minimizeToTrayOnClose = prefs.getBool(_kMinimizeToTray) ?? true;
    _mobileAllAlive = prefs.getBool(_kMobileAllAlive) ?? false;
    _lastApiUrl = prefs.getString(_kLastServerApi) ?? BrandConfig.defaultApiUrl;
    _lastWsUrl = prefs.getString(_kLastServerWs) ?? BrandConfig.defaultWsUrl;
    _updateMirrorPrefix = prefs.getString(_kUpdateMirrorPrefix) ?? '';
    _animationsEnabled = prefs.getBool(_kAnimationsEnabled) ?? true;
    _loopAnimatedStickers = prefs.getBool(_kLoopAnimatedStickers) ?? true;
    _sendWithCtrlEnter = prefs.getBool(_kSendWithCtrlEnter) ?? false;
    _doubleClickAction = DoubleClickBubbleAction.fromKey(
        prefs.getString(_kDoubleClickAction));
    _preferredImageQuality = SendImageQuality.fromKey(
        prefs.getString(_kPreferredImageQuality));
    _preferredGroupAlbum = prefs.getBool(_kPreferredGroupAlbum) ?? true;
    _favoriteStickerIds = prefs.getStringList(_kFavoriteStickers) ?? [];
    _recentStickerIds = prefs.getStringList(_kRecentStickers) ?? [];
    _customBeaconUrls = prefs.getStringList(_kCustomBeacons) ?? [];
    _routePublicKeyB64 =
        prefs.getString(_kRoutePublicKey) ?? BrandConfig.routePublicKeyB64;

    routeEngine.configure(
      endpoints: [
        RouteEndpoint(
          id: 'primary',
          name: '默认主线路',
          apiUrl: _lastApiUrl,
          wsUrl: _lastWsUrl,
          priority: 10,
        ),
      ],
      beaconUrls: [
        BrandConfig.publicRouteManifestUrl,
        ..._customBeaconUrls,
      ],
      publicKeyB64: _routePublicKeyB64,
      mirrorPrefix: _updateMirrorPrefix,
    );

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
      if (active.profile.backupEndpoints.isNotEmpty) {
        routeEngine.configure(
          endpoints: active.profile.backupEndpoints,
          clusterId: active.profile.clusterId,
        );
      }
      if (!active.connected && !active.profile.isDemo) {
        unawaited(_connectSdk(active));
      }
      final visible = active.conversations.where((c) => !c.isArchived).toList();
      if (visible.isNotEmpty) {
        _selectedChannelKey = visible.first.channelKey;
        await _loadMessagesFor(active, visible.first);
      }
    }

    _initialized = true;
    _emitChanges();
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
    _emitChanges();
  }

  Future<void> setColorSchemePreset(AppColorSchemePreset preset) async {
    _colorSchemePreset = preset;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kColorSchemePreset, preset.key);
    _emitChanges();
  }

  Future<void> setUpdateMirrorPrefix(String prefix) async {
    _updateMirrorPrefix = prefix.trim();
    routeEngine.configure(mirrorPrefix: _updateMirrorPrefix);
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kUpdateMirrorPrefix, _updateMirrorPrefix);
    _emitChanges();
  }

  Future<void> setAnimationsEnabled(bool enabled) async {
    _animationsEnabled = enabled;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setBool(_kAnimationsEnabled, enabled);
    _emitChanges();
  }

  Future<void> setLoopAnimatedStickers(bool loop) async {
    _loopAnimatedStickers = loop;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setBool(_kLoopAnimatedStickers, loop);
    _emitChanges();
  }

  Future<void> setSendWithCtrlEnter(bool useCtrlEnter) async {
    _sendWithCtrlEnter = useCtrlEnter;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setBool(_kSendWithCtrlEnter, useCtrlEnter);
    _emitChanges();
  }

  Future<void> setDoubleClickAction(DoubleClickBubbleAction action) async {
    _doubleClickAction = action;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kDoubleClickAction, action.key);
    _emitChanges();
  }

  Future<void> setPreferredImageSendOptions({
    required SendImageQuality quality,
    required bool groupAlbum,
  }) async {
    _preferredImageQuality = quality;
    _preferredGroupAlbum = groupAlbum;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kPreferredImageQuality, quality.key);
    await prefs.setBool(_kPreferredGroupAlbum, groupAlbum);
    _emitChanges();
  }

  Future<void> saveRouteConfig({
    required String publicKeyB64,
    required List<String> customBeacons,
  }) async {
    _routePublicKeyB64 = publicKeyB64.trim();
    _customBeaconUrls =
        customBeacons.map((e) => e.trim()).where((e) => e.isNotEmpty).toList();
    routeEngine.configure(
      publicKeyB64: _routePublicKeyB64,
      beaconUrls: [
        BrandConfig.publicRouteManifestUrl,
        ..._customBeaconUrls,
      ],
    );
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kRoutePublicKey, _routePublicKeyB64);
    await prefs.setStringList(_kCustomBeacons, _customBeaconUrls);
    _emitChanges();
  }

  Future<RouteEndpoint?> probeRoutesNow() async {
    final best = await routeEngine.probeAndSelectBest(ignoreCooldown: true);
    if (best != null) {
      await _applyActiveRouteToSession(best);
    }
    return best;
  }

  Future<bool> refreshSignedRoutesNow() async {
    final ok = await routeEngine.refreshFromBeacons();
    if (ok && routeEngine.activeEndpoint != null) {
      await _applyActiveRouteToSession(routeEngine.activeEndpoint!);
    }
    return ok;
  }

  Future<void> selectRouteEndpoint(String endpointId) async {
    routeEngine.selectEndpointById(endpointId);
    final ep = routeEngine.activeEndpoint;
    if (ep != null) {
      await _applyActiveRouteToSession(ep);
    }
  }

  Future<void> _applyActiveRouteToSession(RouteEndpoint ep) async {
    final s = activeSession;
    if (s == null || s.profile.isDemo) return;
    if (s.profile.apiUrl == ep.apiUrl && s.profile.wsUrl == ep.wsUrl) return;
    s.profile = s.profile.copyWith(
      apiUrl: ep.apiUrl,
      wsUrl: ep.wsUrl,
      backupEndpoints: routeEngine.endpoints,
    );
    await _persistAccounts();
    unawaited(_connectSdk(s));
    _emitChanges();
  }

  /// Checks for updates from private server (if live) or public GitHub Release
  /// `update-manifest.json`.
  Future<UpdateCheckResult> checkForUpdates({bool silent = false}) async {
    if (_isCheckingUpdate) {
      return UpdateCheckResult(
        hasUpdate: _availableUpdate != null,
        latest: _availableUpdate,
        message: _updateStatusMessage ?? '正在检查更新...',
      );
    }
    _isCheckingUpdate = true;
    if (!silent) {
      _updateStatusMessage = '正在检测最新版本...';
      notifyListeners();
    }
    try {
      final session = activeSession;
      final apiUrl = session?.profile.apiUrl ?? _lastApiUrl;
      final isDemo = session == null || session.profile.isDemo;
      final res = await UpdateService.checkForUpdates(
        apiUrl,
        isDemo: isDemo,
        mirrorPrefix: _updateMirrorPrefix,
      );
      _availableUpdate = res.hasUpdate ? res.latest : null;
      _updateStatusMessage = res.message;
      return res;
    } finally {
      _isCheckingUpdate = false;
      notifyListeners();
    }
  }

  /// Downloads verified installer in-app and triggers Windows silent overwrite
  /// + automatic relaunch (or Android system installer).
  Future<void> startInAppUpdate() async {
    final rel = _availableUpdate;
    if (rel == null || _isDownloadingUpdate) return;
    _isDownloadingUpdate = true;
    _updateDownloadProgress = 0.0;
    _updateStatusMessage = '正在下载 v${rel.versionName}...';
    notifyListeners();
    try {
      final file = await UpdateService.downloadAndVerify(
        rel,
        mirrorPrefix: _updateMirrorPrefix,
        onProgress: (p) {
          _updateDownloadProgress = p;
          _updateStatusMessage =
              '正在下载 v${rel.versionName} (${(p * 100).round()}%)...';
          notifyListeners();
        },
      );
      _updateStatusMessage = '校验通过，正在自动安装并重启...';
      notifyListeners();
      await UpdateService.launchInstaller(file, autoUpdate: true);
    } catch (e) {
      _updateStatusMessage = '在线更新失败：$e';
    } finally {
      _isDownloadingUpdate = false;
      _updateDownloadProgress = null;
      notifyListeners();
    }
  }

  Future<void> setWallpaper(WallpaperPreset preset, {String? customPath}) async {
    _wallpaperPreset = preset;
    if (customPath != null) {
      _customWallpaperPath = customPath;
    }
    final prefs = await SharedPreferences.getInstance();
    await prefs.setString(_kWallpaperPreset, preset.key);
    if (customPath != null) {
      await prefs.setString(_kCustomWallpaperPath, customPath);
    }
    _emitChanges();
  }

  Future<void> setMinimizeToTrayOnClose(bool enabled) async {
    _minimizeToTrayOnClose = enabled;
    final prefs = await SharedPreferences.getInstance();
    await prefs.setBool(_kMinimizeToTray, enabled);
    onMinimizeToTrayChanged?.call(enabled);
    _emitChanges();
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
    _emitChanges();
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
    final scheduled = await db.listScheduledMessages();
    final customStickers = await db.listCustomStickerPacks();
    final session = AccountSession(
      profile: profile,
      db: db,
      connected: profile.isDemo,
      conversations: convs,
      folders: folders,
      quickReplies: qrs,
      scheduledMessages: scheduled,
      customStickerPacks: customStickers,
    );
    _sessions[profile.accountId] = session;
    await _ensureSavedMessagesChannel(session);
    if (connectNow && !profile.isDemo) {
      unawaited(_connectSdk(session));
    }
    return session;
  }

  Future<ChatConversation> _ensureSavedMessagesChannel(
      AccountSession session) async {
    final savedKey = '${ChannelTypes.person}:${session.profile.uid}';
    final idx =
        session.conversations.indexWhere((c) => c.channelKey == savedKey);
    if (idx >= 0) {
      final existing = session.conversations[idx];
      if (!existing.isSavedMessages) {
        final updated = existing.copyWith(isSavedMessages: true, isPinned: true);
        await session.db.upsertConversation(updated);
        session.conversations = await session.db.listConversations();
        return updated;
      }
      return existing;
    }
    final saved = ChatConversation(
      channelId: session.profile.uid,
      channelType: ChannelTypes.person,
      title: '收藏夹（Saved Messages）',
      subtitle: '私有云笔记 · 跨端随手备忘',
      lastMessage: '把重要文件、链接、备忘发给自己随时查阅',
      lastMessageAt: DateTime.now(),
      isPinned: true,
      isSavedMessages: true,
      memberCount: 1,
    );
    await session.db.upsertConversation(saved);
    session.conversations = await session.db.listConversations();
    return saved;
  }

  Future<void> openSavedMessages() async {
    final s = activeSession;
    if (s == null) return;
    final saved = await _ensureSavedMessagesChannel(s);
    await selectConversation(saved);
  }

  Future<void> _connectSdk(AccountSession session) async {
    if (session.profile.isDemo) {
      session.connected = true;
      _emitChanges();
      return;
    }
    session.reconnectTimer?.cancel();
    session.reconnectTimer = null;
    try {
      session.sdk?.dispose();
      final sdk = WuKongEasySDK.createInstance();
      final flag = _isDesktop ? WuKongDeviceFlag.pc : WuKongDeviceFlag.app;
      final activeWs =
          routeEngine.activeEndpoint?.wsUrl.isNotEmpty == true
              ? routeEngine.activeEndpoint!.wsUrl
              : session.profile.wsUrl;
      await sdk.init(WuKongConfig(
        serverUrl: activeWs,
        uid: session.profile.uid,
        token: session.profile.imToken,
        deviceFlag: flag,
      ));
      sdk.addEventListener<ConnectResult>(WuKongEvent.connect, (_) {
        session.connected = true;
        session.reconnectAttempts = 0;
        routeEngine.setHealthState(RouteHealthState.healthy, '实时通道已连接');
        unawaited(flushOutbox(session));
        _emitChanges();
      });
      sdk.addEventListener<DisconnectInfo>(WuKongEvent.disconnect, (_) {
        session.connected = false;
        _scheduleSdkReconnect(session);
        _emitChanges();
      });
      sdk.addEventListener<Message>(WuKongEvent.message, (Message msg) {
        unawaited(_handleIncomingWuKongMessage(session, msg));
      });
      session.sdk = sdk;
      await sdk.connect();
      session.connected = true;
      session.reconnectAttempts = 0;
      unawaited(flushOutbox(session));
      _emitChanges();
    } catch (_) {
      session.connected = false;
      _scheduleSdkReconnect(session);
      _emitChanges();
    }
  }

  void _scheduleSdkReconnect(AccountSession session) {
    if (session.profile.isDemo) return;
    if (!_sessions.containsKey(session.profile.accountId)) return;
    session.reconnectTimer?.cancel();
    session.reconnectAttempts += 1;
    final delaySec = (session.reconnectAttempts <= 2) ? 2 : 5;
    routeEngine.setHealthState(
      session.reconnectAttempts >= 2
          ? RouteHealthState.switchingRoute
          : RouteHealthState.reconnecting,
      session.reconnectAttempts >= 2 ? '正在自动切换至备用线路...' : '网络波动，正在重连...',
    );
    session.reconnectTimer = Timer(Duration(seconds: delaySec), () async {
      if (!_sessions.containsKey(session.profile.accountId)) return;
      if (session.reconnectAttempts >= 2 && routeEngine.endpoints.isNotEmpty) {
        final switched = await routeEngine.reportFailureAndSwitch();
        if (switched != null) {
          session.profile = session.profile.copyWith(
            apiUrl: switched.apiUrl,
            wsUrl: switched.wsUrl,
            backupEndpoints: routeEngine.endpoints,
          );
          unawaited(_persistAccounts());
        }
      }
      await _connectSdk(session);
    });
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
    final effectiveChannelId =
        (chType == ChannelTypes.person && raw.fromUid != session.profile.uid)
            ? raw.fromUid
            : raw.channelId;

    if (type == MsgTypes.recallCmd) {
      final targetId = (payload['target_msg_id'] as String?) ?? '';
      final opUid = (payload['operator_uid'] as String?) ?? raw.fromUid;
      final policy = (payload['anti_recall_policy'] as String?) ??
          session.profile.antiRecallPolicy;
      final retain = policy == 'all_users' || session.profile.isAdmin;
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
      final readerUid = (payload['reader_uid'] as String?) ?? raw.fromUid;
      if (readerUid.isEmpty || readerUid != session.profile.uid) {
        await session.db.markChannelMessagesReadByPeer(
          effectiveChannelId,
          chType,
          session.profile.uid,
        );
      }
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    if (type == MsgTypes.pinCmd) {
      final action = (payload['action'] as String?) ?? 'pin';
      if (action == 'unpin') {
        await session.db.clearPinnedMessage(effectiveChannelId, chType);
      } else {
        await session.db.setPinnedMessage(
          effectiveChannelId,
          chType,
          (payload['target_msg_id'] as String?) ?? '',
          (payload['preview_text'] as String?) ?? '',
        );
      }
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    if (type == MsgTypes.reactionCmd) {
      final targetId = (payload['target_msg_id'] as String?) ?? '';
      final reactions = ChatMessage.parseReactionsMap(payload['reactions']);
      await session.db.setMessageReactions(targetId, reactions);
      await _refreshSessionView(session, effectiveChannelId, chType);
      return;
    }

    if (type == MsgTypes.pollVoteCmd) {
      final rawPoll = payload['poll'];
      if (rawPoll is Map<String, dynamic>) {
        final poll = PollModel.fromJson(rawPoll);
        await session.db.updatePollData(poll);
        await _refreshSessionView(session, effectiveChannelId, chType);
      }
      return;
    }

    // Parse regular / v2 content message
    final msgId = (payload['message_id'] as String?) ??
        (raw.messageId.isNotEmpty ? raw.messageId : _uuid.v4());
    PollModel? pollData;
    if (payload['poll'] is Map<String, dynamic>) {
      pollData = PollModel.fromJson(payload['poll'] as Map<String, dynamic>);
    }
    List<MergedForwardRecord> merged = [];
    if (payload['merged_records'] is List) {
      merged = (payload['merged_records'] as List)
          .whereType<Map<String, dynamic>>()
          .map(MergedForwardRecord.fromJson)
          .toList();
    }

    final text = (payload['text'] as String?) ?? '';
    final preferredMediaUrl = (type == MsgTypes.image &&
            ((payload['display_url'] as String?)?.isNotEmpty ?? false))
        ? (payload['display_url'] as String)
        : ((payload['url'] as String?) ?? '');
    final chatMsg = ChatMessage(
      messageId: msgId,
      channelId: effectiveChannelId,
      channelType: chType,
      fromUid: raw.fromUid,
      fromName: (payload['from_name'] as String?) ?? raw.fromUid,
      msgType: type,
      text: text,
      mediaUrl: preferredMediaUrl,
      fileName: (payload['file_name'] as String?) ?? '',
      fileSize: (payload['file_size'] as int?) ?? 0,
      durationMs: (payload['duration_ms'] as int?) ?? 0,
      replyToId: (payload['reply_to_id'] as String?) ?? '',
      replyPreview: (payload['reply_preview'] as String?) ?? '',
      forwardedFrom: (payload['forwarded_from'] as String?) ?? '',
      mergedRecords: merged,
      pollData: pollData,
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
    final mentionsMe = raw.fromUid != session.profile.uid &&
        (text.contains('@${session.profile.username}') ||
            text.contains('@${session.profile.nickname}') ||
            text.contains('@所有人'));

    final updatedConv = (prev ??
            ChatConversation(
              channelId: effectiveChannelId,
              channelType: chType,
              title: effectiveChannelId,
              subtitle: chType == ChannelTypes.group ? '私有群聊' : '在线',
              lastMessageAt: chatMsg.createdAt,
            ))
        .copyWith(
      lastMessage: chatMsg.previewText,
      lastMessageAt: chatMsg.createdAt,
      unreadCount: isCurrentFocused ? 0 : ((prev?.unreadCount ?? 0) + 1),
      hasUnreadMention: isCurrentFocused
          ? false
          : ((prev?.hasUnreadMention ?? false) || mentionsMe),
    );
    await session.db.upsertConversation(updatedConv);
    await _refreshSessionView(session, effectiveChannelId, chType);

    // Desktop toast notification (respect mute setting)
    if (raw.fromUid != session.profile.uid && !updatedConv.isMuted) {
      onDesktopNotify?.call(
        updatedConv.title,
        '${chatMsg.fromName}: ${chatMsg.previewText}',
      );
    }
  }

  Future<void> _refreshSessionView(
      AccountSession session, String channelId, int channelType) async {
    session.conversations = await session.db.listConversations();
    final key = '$channelType:$channelId';
    session.messageCache[key] =
        await session.db.listMessages(channelId, channelType);
    session.scheduledMessages = await session.db.listScheduledMessages();
    _emitChanges();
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

  /// Computes a domain-decoupled stable accountId bound to `cluster_id + uid`
  /// so switching domains/edge IPs during an attack preserves all local SQLite
  /// history seamlessly without creating duplicate databases!
  static String stableAccountId({
    required String uid,
    required String clusterId,
    required String fallbackApiUrl,
  }) {
    final cleanCluster = clusterId.trim();
    if (cleanCluster.isNotEmpty) {
      final safeCluster =
          cleanCluster.replaceAll(RegExp(r'[^a-zA-Z0-9_\-]'), '_');
      return 'srv_${uid}_c_$safeCluster';
    }
    return 'srv_${uid}_${fallbackApiUrl.hashCode.abs()}';
  }

  Future<void> _finishServerAuth(
      String apiUrl, String wsUrl, Map<String, dynamic> data) async {
    final user = data['user'] as Map<String, dynamic>;
    final settings = (data['settings'] as Map<String, dynamic>?) ?? {};
    final resolvedWs =
        wsUrl.isNotEmpty ? wsUrl : ((data['ws_url'] as String?) ?? _lastWsUrl);
    final uid = user['uid'] as String;
    final clusterId = (data['cluster_id'] as String?) ?? routeEngine.clusterId;

    // Reuse existing legacy session for same uid if present so upgrades keep old DB
    String accountId = stableAccountId(
      uid: uid,
      clusterId: clusterId,
      fallbackApiUrl: apiUrl,
    );
    for (final existing in _sessions.values) {
      if (!existing.profile.isDemo &&
          existing.profile.uid == uid &&
          (existing.profile.clusterId == clusterId ||
              existing.profile.clusterId.isEmpty)) {
        accountId = existing.profile.accountId;
        break;
      }
    }

    final initialEps = routeEngine.endpoints.isNotEmpty
        ? routeEngine.endpoints
        : [
            RouteEndpoint(
              id: 'primary',
              name: '当前主线路',
              apiUrl: apiUrl,
              wsUrl: resolvedWs,
              priority: 10,
            ),
          ];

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
      clusterId: clusterId,
      backupEndpoints: initialEps,
    );

    final session = await _mountSession(profile, connectNow: true);
    _activeAccountId = accountId;
    _selectedFolderId = null;
    await _syncRemoteAccountData(session);
    await _persistAccounts();
    final visible = session.conversations.where((c) => !c.isArchived).toList();
    if (visible.isNotEmpty) {
      await selectConversation(visible.first);
    } else {
      _selectedChannelKey = null;
    }
    _emitChanges();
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
          iconName: (rf['icon_name'] as String?) ?? 'folder_custom',
          sortOrder: (rf['sort_order'] as int?) ?? 0,
          channelKeys: items,
        ));
      }
      // Sync channel prefs (mute / archive / pin)
      final prefs = await api.listChannelPrefs();
      for (final pf in prefs) {
        await session.db.updateChannelPrefs(
          pf['channel_id'] as String,
          (pf['channel_type'] as int?) ?? ChannelTypes.person,
          isMuted: (pf['is_muted'] as bool?) ?? false,
          isArchived: (pf['is_archived'] as bool?) ?? false,
          isPinned: (pf['is_pinned'] as bool?) ?? false,
        );
      }
      // Sync server-side scheduled messages
      final remoteScheduled = await api.listScheduledMessages();
      for (final sm in remoteScheduled) {
        await session.db.upsertScheduledMessage(sm);
      }

      await _ensureSavedMessagesChannel(session);
      session.conversations = await session.db.listConversations();
      session.folders = await session.db.listFolders();
      session.scheduledMessages = await session.db.listScheduledMessages();
    } catch (_) {}
  }

  /// Launches a full interactive 2-account local workspace showcasing every
  /// v2.0.0 feature immediately offline.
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

    if (mainSession.conversations.length <= 1) {
      await _seedMainDemoAccount(mainSession, now);
    }
    if (subSession.conversations.length <= 1) {
      await _seedSubDemoAccount(subSession, now);
    }

    _activeAccountId = mainProfile.accountId;
    _selectedFolderId = null;
    if (!useInMemoryDb) {
      await _persistAccounts();
    }
    // Prefer opening VIP client demo chat first so users see pinned msg + reactions + anti-recall immediately
    final firstChat = mainSession.conversations.firstWhere(
      (c) => c.channelId == 'u_chenan',
      orElse: () => mainSession.conversations.first,
    );
    await selectConversation(firstChat);
    _emitChanges();
  }

  Future<void> _seedMainDemoAccount(AccountSession s, DateTime now) async {
    final saved = await _ensureSavedMessagesChannel(s);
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
      pinnedMessageId: 'demo_m2',
      pinnedPreview: '所有消息都走咱们自己部署的私有节点，数据完全留存在自己手里。',
    );
    final c2 = ChatConversation(
      channelId: 'g_core_ops',
      channelType: ChannelTypes.group,
      title: '发电报核心研发群',
      subtitle: '18 位成员 · 6 人在线',
      lastMessage: '[投票] v2.0.0 上线后最先体验哪个新功能？',
      lastMessageAt: now.subtract(const Duration(minutes: 10)),
      unreadCount: 3,
      hasUnreadMention: true,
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
      draftText: '收到，我稍后把 v2.0.0 更新清单发你',
    );
    final c4 = ChatConversation(
      channelId: 'g_vip_channel',
      channelType: ChannelTypes.group,
      title: '重点客户通知群',
      subtitle: '42 位成员',
      lastMessage: '欢迎使用发电报 v2.0.0 私有化多端工作台！',
      lastMessageAt: now.subtract(const Duration(hours: 3)),
      isMuted: true,
      memberCount: 42,
    );
    final cArchived = ChatConversation(
      channelId: 'g_archive_2025',
      channelType: ChannelTypes.group,
      title: '历史归档项目群',
      subtitle: '12 位成员 · 已归档',
      lastMessage: '项目验收材料已全部归档留存。',
      lastMessageAt: now.subtract(const Duration(days: 2)),
      isArchived: true,
      memberCount: 12,
    );

    for (final c in [c1, c2, c3, c4, cArchived]) {
      await s.db.upsertConversation(c);
    }

    const demoPoll = PollModel(
      pollId: 'poll_demo_v2',
      messageId: 'demo_g_poll',
      channelId: 'g_core_ops',
      channelType: ChannelTypes.group,
      creatorUid: 'u_zhou',
      question: 'v2.0.0 上线后最先体验哪个新功能？',
      allowMultiple: false,
      isAnonymous: false,
      options: [
        PollOptionModel(
            index: 0, text: '系统托盘驻留 + Ctrl+K 极速切换', voterUids: ['u_zhou', 'u_li']),
        PollOptionModel(
            index: 1, text: '群投票 + 服务端定时发送', voterUids: ['u_wang']),
        PollOptionModel(
            index: 2, text: '防撤回留存 + 合并转发卡片', voterUids: ['u_zhao', 'u_qian', 'u_sun']),
      ],
    );

    final seedMsgs = [
      ChatMessage(
        messageId: 'demo_saved_1',
        channelId: saved.channelId,
        channelType: saved.channelType,
        fromUid: s.profile.uid,
        fromName: s.profile.nickname,
        text: '这里是你的专属「收藏夹（Saved Messages）」，支持随手保存备忘、截图、文件和跨会话转发消息。',
        createdAt: now.subtract(const Duration(hours: 4)),
      ),
      ChatMessage(
        messageId: 'demo_m1',
        channelId: 'u_chenan',
        channelType: ChannelTypes.person,
        fromUid: 'u_chenan',
        fromName: '陈安（VIP 客户）',
        text: '林总，发电报客户端桌面端和手机端装好了，消息速度非常快！官网文档 https://github.com/qianshou330-cyber/fadianbao-im 也看过了。',
        reactions: const {
          '👍': ['u_demo_main', 'u_chenan'],
          '🔥': ['u_demo_main'],
        },
        createdAt: now.subtract(const Duration(days: 1, minutes: 18)),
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
        text: '@linmo Windows 安装包和 Android APK 都已升级到 v2.0.0！支持右侧共享媒体抽屉、合并转发、群投票和定时消息。',
        createdAt: now.subtract(const Duration(minutes: 14)),
      ),
      ChatMessage(
        messageId: 'demo_g_poll',
        channelId: 'g_core_ops',
        channelType: ChannelTypes.group,
        fromUid: 'u_zhou',
        fromName: '周工',
        msgType: MsgTypes.poll,
        text: '[投票] ${demoPoll.question}',
        pollData: demoPoll,
        createdAt: now.subtract(const Duration(minutes: 10)),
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
        text: '欢迎使用发电报 v2.0.0 私有化多端工作台！',
        isReadByPeer: true,
        createdAt: now.subtract(const Duration(hours: 3)),
      ),
      ChatMessage(
        messageId: 'demo_arc_1',
        channelId: 'g_archive_2025',
        channelType: ChannelTypes.group,
        fromUid: 'u_zhou',
        fromName: '周工',
        text: '项目验收材料已全部归档留存。',
        createdAt: now.subtract(const Duration(days: 2)),
      ),
    ];
    for (final m in seedMsgs) {
      await s.db.insertMessage(m);
    }

    await s.db.saveFolder(ChatFolder(
      id: 'fld_vip',
      name: 'VIP 客户',
      colorHex: '#16A34A',
      iconName: 'folder_favorite',
      sortOrder: 1,
      channelKeys: {c1.channelKey, c3.channelKey},
    ));
    await s.db.saveFolder(ChatFolder(
      id: 'fld_groups',
      name: '核心群组',
      colorHex: '#0EA5E9',
      iconName: 'folder_group',
      sortOrder: 2,
      channelKeys: {c2.channelKey, c4.channelKey},
    ));

    await s.db.saveQuickReply(const QuickReplyTemplate(
      id: 'qr_1',
      category: '客户问候',
      title: '节日问候模板',
      content: '你好 {nickname}，感谢一直以来对我们的支持，发电报 v2.0.0 新版本已发布，欢迎体验！',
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
    s.scheduledMessages = await s.db.listScheduledMessages();
  }

  Future<void> _seedSubDemoAccount(AccountSession s, DateTime now) async {
    await _ensureSavedMessagesChannel(s);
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
    final visible = next.conversations.where((c) => !c.isArchived).toList();
    if (visible.isNotEmpty) {
      await selectConversation(visible.first);
    } else if (next.conversations.isNotEmpty) {
      await selectConversation(next.conversations.first);
    } else {
      _selectedChannelKey = null;
    }
    await _persistAccounts();
    _emitChanges();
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
    _emitChanges();
  }

  void selectFolder(String? folderId) {
    _selectedFolderId = folderId;
    _emitChanges();
  }

  void toggleRecalledOnlyFilter() {
    _recalledOnlyFilter = !_recalledOnlyFilter;
    _emitChanges();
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
      // Fetch latest pinned message from server
      unawaited(api
          .getPinnedMessage(conv.channelId, conv.channelType)
          .then((pin) async {
        if (pin != null && (pin['message_id'] as String?)?.isNotEmpty == true) {
          await s.db.setPinnedMessage(
            conv.channelId,
            conv.channelType,
            pin['message_id'] as String,
            (pin['preview_text'] as String?) ?? '',
          );
          s.conversations = await s.db.listConversations();
          _emitChanges();
        }
      }).catchError((_) {}));
    }
    _emitChanges();
  }

  Future<void> _loadMessagesFor(
      AccountSession session, ChatConversation conv) async {
    if (!session.profile.isDemo) {
      try {
        final api = ApiClient(session.profile.apiUrl,
            jwtToken: session.profile.jwtToken);
        final resp = await api.fetchHistory(conv.channelId, conv.channelType);
        final list =
            ((resp['messages'] as List?) ?? []).cast<Map<String, dynamic>>();
        for (final raw in list) {
          Map<String, dynamic> p = {};
          try {
            p = jsonDecode((raw['payload_json'] as String?) ?? '{}')
                as Map<String, dynamic>;
          } catch (_) {}
          PollModel? pollData;
          if (p['poll'] is Map<String, dynamic>) {
            pollData = PollModel.fromJson(p['poll'] as Map<String, dynamic>);
          }
          List<MergedForwardRecord> merged = [];
          if (p['merged_records'] is List) {
            merged = (p['merged_records'] as List)
                .whereType<Map<String, dynamic>>()
                .map(MergedForwardRecord.fromJson)
                .toList();
          }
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
            forwardedFrom: (p['forwarded_from'] as String?) ?? '',
            mergedRecords: merged,
            pollData: pollData,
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

  Future<void> saveDraft(ChatConversation conv, String draftText) async {
    final s = activeSession;
    if (s == null) return;
    if (conv.draftText == draftText) return;
    await s.db.updateDraft(conv.channelId, conv.channelType, draftText);
    s.conversations = await s.db.listConversations();
    notifyListeners();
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
    String quotedSnippet = '',
    String forwardedFrom = '',
    List<MergedForwardRecord> mergedRecords = const [],
    PollModel? pollData,
    bool hasSpoiler = false,
    bool isSilent = false,
    Map<String, dynamic>? stickerMeta,
    List<AlbumMediaItem> albumItems = const [],
  }) async {
    final s = activeSession;
    if (s == null) return;
    final msgId = _uuid.v4();
    final now = DateTime.now();
    _recentlyAddedMsgIds.add(msgId);

    final effectiveReplyPreview = quotedSnippet.isNotEmpty
        ? '「$quotedSnippet」'
        : (replyTo?.previewText ?? '');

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
      replyPreview: effectiveReplyPreview,
      forwardedFrom: forwardedFrom,
      mergedRecords: mergedRecords,
      pollData: pollData,
      hasSpoiler: hasSpoiler,
      isSilent: isSilent,
      quotedSnippet: quotedSnippet,
      stickerMeta: stickerMeta,
      albumItems: albumItems,
      isPendingSend: !s.profile.isDemo && !s.connected,
      createdAt: now,
    );

    await s.db.insertMessage(msg);
    await s.db.upsertConversation(conv.copyWith(
      lastMessage: msg.previewText,
      lastMessageAt: now,
      unreadCount: 0,
      markedUnread: false,
      draftText: '',
    ));
    await _refreshSessionView(s, conv.channelId, conv.channelType);

    if (!s.profile.isDemo) {
      final payload = <String, dynamic>{
        'type': msgType,
        'text': text,
        'from_name': s.profile.nickname,
        if (mediaUrl.isNotEmpty) 'url': mediaUrl,
        if (fileName.isNotEmpty) 'file_name': fileName,
        if (fileSize > 0) 'file_size': fileSize,
        if (durationMs > 0) 'duration_ms': durationMs,
        if (replyTo != null) 'reply_to_id': replyTo.messageId,
        if (effectiveReplyPreview.isNotEmpty)
          'reply_preview': effectiveReplyPreview,
        if (quotedSnippet.isNotEmpty) 'quoted_snippet': quotedSnippet,
        if (forwardedFrom.isNotEmpty) 'forwarded_from': forwardedFrom,
        if (mergedRecords.isNotEmpty)
          'merged_records': mergedRecords.map((r) => r.toJson()).toList(),
        if (pollData != null) 'poll': pollData.toJson(),
        if (hasSpoiler) 'has_spoiler': true,
        if (isSilent) 'is_silent': true,
        if (stickerMeta != null && stickerMeta.isNotEmpty)
          'sticker_meta': stickerMeta,
        if (albumItems.isNotEmpty)
          'album_items': albumItems.map((e) => e.toJson()).toList(),
      };
      final api = ApiClient(
        s.profile.apiUrl,
        jwtToken: s.profile.jwtToken,
        router: routeEngine,
      );
      try {
        await api.sendMessage(
          messageId: msgId,
          channelId: conv.channelId,
          channelType: conv.channelType,
          payload: payload,
        );
        if (msg.isPendingSend) {
          await s.db.markOutboxDelivered(msgId);
          await _refreshSessionView(s, conv.channelId, conv.channelType);
        }
      } catch (_) {
        // Offline / mid-failover: persist to SQLite Outbox for idempotent auto-retry!
        await s.db.insertMessage(msg.copyWith(isPendingSend: true));
        await s.db.enqueueOutbox(OutboxMessage(
          messageId: msgId,
          channelId: conv.channelId,
          channelType: conv.channelType,
          payloadJson: jsonEncode(payload),
          createdAt: now,
        ));
        await _refreshSessionView(s, conv.channelId, conv.channelType);
      }
    }
  }

  /// Flushes pending offline Outbox messages idempotently when connection
  /// recovers or after EndpointRouter fails over to a healthy edge.
  Future<int> flushOutbox(AccountSession session, {ApiClient? apiOverride}) async {
    if (session.profile.isDemo && apiOverride == null) return 0;
    final pending = await session.db.listPendingOutbox();
    if (pending.isEmpty) return 0;
    final api = apiOverride ??
        ApiClient(
          session.profile.apiUrl,
          jwtToken: session.profile.jwtToken,
          router: routeEngine,
        );
    var delivered = 0;
    for (final item in pending) {
      try {
        final payload =
            jsonDecode(item.payloadJson) as Map<String, dynamic>;
        await api.sendMessage(
          messageId: item.messageId,
          channelId: item.channelId,
          channelType: item.channelType,
          payload: payload,
        );
        await session.db.markOutboxDelivered(item.messageId);
        delivered++;
      } catch (_) {
        await session.db.incrementOutboxRetry(item.messageId);
      }
    }
    if (delivered > 0) {
      for (final c in session.conversations) {
        if (session.messageCache.containsKey(c.channelKey)) {
          session.messageCache[c.channelKey] =
              await session.db.listMessages(c.channelId, c.channelType);
        }
      }
      _emitChanges();
    }
    return delivered;
  }

  Future<void> sendMediaFile({
    required ChatConversation conv,
    required File file,
    required int msgType,
    String caption = '',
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
      text: caption.isNotEmpty
          ? caption
          : (msgType == MsgTypes.voice ? '语音消息' : ''),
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

  // ---- v2.0.0 Pin / Reactions / Forward / Polls / Scheduled / Channel Prefs ----

  Future<void> pinMessage(ChatConversation conv, ChatMessage msg) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.setPinnedMessage(
      conv.channelId,
      conv.channelType,
      msg.messageId,
      msg.previewText,
    );
    s.conversations = await s.db.listConversations();
    _emitChanges();
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api
          .pinMessage(
            channelId: conv.channelId,
            channelType: conv.channelType,
            messageId: msg.messageId,
            previewText: msg.previewText,
          )
          .catchError((_) => <String, dynamic>{}));
    }
  }

  Future<void> unpinMessage(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.clearPinnedMessage(conv.channelId, conv.channelType);
    s.conversations = await s.db.listConversations();
    _emitChanges();
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api
          .unpinMessage(conv.channelId, conv.channelType)
          .catchError((_) {}));
    }
  }

  Future<void> toggleReaction(ChatMessage msg, String emoji) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.toggleLocalReaction(msg.messageId, s.profile.uid, emoji);
    await _refreshSessionView(s, msg.channelId, msg.channelType);
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      try {
        final serverReactions = await api.toggleReaction(
          messageId: msg.messageId,
          channelId: msg.channelId,
          channelType: msg.channelType,
          emoji: emoji,
        );
        await s.db.setMessageReactions(msg.messageId, serverReactions);
        await _refreshSessionView(s, msg.channelId, msg.channelType);
      } catch (_) {}
    }
  }

  Future<void> forwardMessages({
    required List<ChatMessage> messages,
    required List<ChatConversation> targets,
    required bool hideSender,
    required bool mergeCard,
    required String sourceTitle,
  }) async {
    final s = activeSession;
    if (s == null || messages.isEmpty || targets.isEmpty) return;

    final sorted = List<ChatMessage>.from(messages)
      ..sort((a, b) => a.createdAt.compareTo(b.createdAt));

    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.forwardMessages(
        targets: targets
            .map((t) => {
                  'channel_id': t.channelId,
                  'channel_type': t.channelType,
                })
            .toList(),
        messages: sorted
            .map((m) => {
                  'from_name': m.fromName.isNotEmpty ? m.fromName : m.fromUid,
                  'text': m.text.isNotEmpty ? m.text : m.previewText,
                  'msg_type': m.msgType,
                  'media_url': m.mediaUrl,
                  'file_name': m.fileName,
                })
            .toList(),
        hideSender: hideSender,
        mergeCard: mergeCard,
        sourceTitle: sourceTitle,
      );
    }

    // Mirror locally immediately in SQLite for both demo & live sessions
    for (final target in targets) {
      if (mergeCard) {
        final records = sorted
            .map((m) => MergedForwardRecord(
                  fromName: hideSender
                      ? '匿名成员'
                      : (m.fromName.isNotEmpty ? m.fromName : m.fromUid),
                  text: m.text.isNotEmpty ? m.text : m.previewText,
                  msgType: m.msgType,
                ))
            .toList();
        final msg = ChatMessage(
          messageId: _uuid.v4(),
          channelId: target.channelId,
          channelType: target.channelType,
          fromUid: s.profile.uid,
          fromName: s.profile.nickname,
          msgType: MsgTypes.mergedForward,
          text: '${sourceTitle.isNotEmpty ? sourceTitle : '会话'}的聊天记录',
          mergedRecords: records,
          createdAt: DateTime.now(),
        );
        await s.db.insertMessage(msg);
        await s.db.upsertConversation(target.copyWith(
          lastMessage: msg.previewText,
          lastMessageAt: msg.createdAt,
        ));
        await _refreshSessionView(s, target.channelId, target.channelType);
      } else {
        for (final orig in sorted) {
          final fwdName = hideSender
              ? ''
              : (orig.fromName.isNotEmpty ? orig.fromName : orig.fromUid);
          final msg = ChatMessage(
            messageId: _uuid.v4(),
            channelId: target.channelId,
            channelType: target.channelType,
            fromUid: s.profile.uid,
            fromName: s.profile.nickname,
            msgType: orig.msgType == MsgTypes.poll
                ? MsgTypes.text
                : orig.msgType,
            text: orig.text.isNotEmpty ? orig.text : orig.previewText,
            mediaUrl: orig.mediaUrl,
            localPath: orig.localPath,
            fileName: orig.fileName,
            fileSize: orig.fileSize,
            durationMs: orig.durationMs,
            forwardedFrom: fwdName,
            createdAt: DateTime.now(),
          );
          await s.db.insertMessage(msg);
          await s.db.upsertConversation(target.copyWith(
            lastMessage: msg.previewText,
            lastMessageAt: msg.createdAt,
          ));
        }
        await _refreshSessionView(s, target.channelId, target.channelType);
      }
    }
  }

  Future<void> createPoll({
    required ChatConversation conv,
    required String question,
    required List<String> options,
    bool allowMultiple = false,
    bool isAnonymous = false,
  }) async {
    final s = activeSession;
    if (s == null) return;
    final cleanOpts =
        options.map((e) => e.trim()).where((e) => e.isNotEmpty).toList();
    if (question.trim().isEmpty || cleanOpts.length < 2) return;

    PollModel poll;
    String msgId;
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final res = await api.createPoll(
        channelId: conv.channelId,
        channelType: conv.channelType,
        question: question.trim(),
        options: cleanOpts,
        allowMultiple: allowMultiple,
        isAnonymous: isAnonymous,
      );
      poll = PollModel.fromJson(res['poll'] as Map<String, dynamic>);
      msgId = (res['message_id'] as String?) ?? poll.messageId;
    } else {
      msgId = _uuid.v4();
      poll = PollModel(
        pollId: 'poll_${_uuid.v4().substring(0, 8)}',
        messageId: msgId,
        channelId: conv.channelId,
        channelType: conv.channelType,
        creatorUid: s.profile.uid,
        question: question.trim(),
        allowMultiple: allowMultiple,
        isAnonymous: isAnonymous,
        options: [
          for (var i = 0; i < cleanOpts.length; i++)
            PollOptionModel(index: i, text: cleanOpts[i]),
        ],
      );
    }

    final msg = ChatMessage(
      messageId: msgId,
      channelId: conv.channelId,
      channelType: conv.channelType,
      fromUid: s.profile.uid,
      fromName: s.profile.nickname,
      msgType: MsgTypes.poll,
      text: '[投票] ${poll.question}',
      pollData: poll,
      createdAt: DateTime.now(),
    );
    await s.db.insertMessage(msg);
    await s.db.upsertConversation(conv.copyWith(
      lastMessage: msg.previewText,
      lastMessageAt: msg.createdAt,
    ));
    await _refreshSessionView(s, conv.channelId, conv.channelType);
  }

  Future<void> votePoll(ChatMessage msg, List<int> optionIndices) async {
    final s = activeSession;
    final poll = msg.pollData;
    if (s == null || poll == null || poll.isClosed) return;

    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final updated = await api.votePoll(poll.pollId, optionIndices);
      await s.db.updatePollData(updated);
      await _refreshSessionView(s, msg.channelId, msg.channelType);
      return;
    }

    final uid = s.profile.uid;
    final selected = poll.allowMultiple
        ? optionIndices.toSet()
        : (optionIndices.isNotEmpty ? {optionIndices.first} : <int>{});
    final updatedOpts = poll.options.map((o) {
      final voters = List<String>.from(o.voterUids)..remove(uid);
      if (selected.contains(o.index)) {
        voters.add(uid);
      }
      return o.copyWith(voterUids: voters);
    }).toList();
    final updatedPoll = poll.copyWith(options: updatedOpts);
    await s.db.updatePollData(updatedPoll);
    await _refreshSessionView(s, msg.channelId, msg.channelType);
  }

  Future<void> closePoll(ChatMessage msg) async {
    final s = activeSession;
    final poll = msg.pollData;
    if (s == null || poll == null || poll.isClosed) return;
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final updated = await api.closePoll(poll.pollId);
      await s.db.updatePollData(updated);
    } else {
      await s.db.updatePollData(poll.copyWith(isClosed: true));
    }
    await _refreshSessionView(s, msg.channelId, msg.channelType);
  }

  Future<ScheduledMessageItem?> scheduleMessage({
    required ChatConversation conv,
    required String text,
    required DateTime sendAt,
  }) async {
    final s = activeSession;
    if (s == null || text.trim().isEmpty) return null;

    ScheduledMessageItem item;
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      item = await api.createScheduledMessage(
        channelId: conv.channelId,
        channelType: conv.channelType,
        payload: {
          'type': MsgTypes.text,
          'text': text.trim(),
          'from_name': s.profile.nickname,
        },
        sendAt: sendAt,
      );
    } else {
      item = ScheduledMessageItem(
        id: 'sch_${_uuid.v4().substring(0, 8)}',
        channelId: conv.channelId,
        channelType: conv.channelType,
        text: text.trim(),
        sendAt: sendAt,
        status: 'pending',
        createdAt: DateTime.now(),
      );
    }

    await s.db.upsertScheduledMessage(item);
    s.scheduledMessages = await s.db.listScheduledMessages();
    if (s.profile.isDemo) {
      _ensureDemoSchedulerRunning();
    }
    _emitChanges();
    return item;
  }

  Future<void> cancelScheduledMessage(String id) async {
    final s = activeSession;
    if (s == null) return;
    if (!s.profile.isDemo) {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      unawaited(api.cancelScheduledMessage(id).catchError((_) {}));
    }
    await s.db.updateScheduledStatus(id, 'cancelled');
    s.scheduledMessages = await s.db.listScheduledMessages();
    _emitChanges();
  }

  Future<void> sendScheduledNow(ScheduledMessageItem item) async {
    final s = activeSession;
    if (s == null) return;
    final conv = s.conversations.firstWhere(
      (c) => c.channelKey == item.channelKey,
      orElse: () => ChatConversation(
        channelId: item.channelId,
        channelType: item.channelType,
        title: item.channelId,
        lastMessageAt: DateTime.now(),
      ),
    );
    await cancelScheduledMessage(item.id);
    await sendMessage(conv: conv, text: item.text, msgType: item.msgType);
  }

  void _ensureDemoSchedulerRunning() {
    if (_demoSchedulerTimer != null && _demoSchedulerTimer!.isActive) return;
    _demoSchedulerTimer = Timer.periodic(
      const Duration(seconds: 2),
      (_) => unawaited(_tickDemoScheduler()),
    );
  }

  Future<void> _tickDemoScheduler() async {
    final now = DateTime.now();
    var hasPendingAny = false;
    for (final s in _sessions.values) {
      if (!s.profile.isDemo) continue;
      final pending = await s.db.listScheduledMessages(pendingOnly: true);
      for (final item in pending) {
        if (!item.sendAt.isAfter(now)) {
          await s.db.updateScheduledStatus(item.id, 'sent');
          final conv = s.conversations.firstWhere(
            (c) => c.channelKey == item.channelKey,
            orElse: () => ChatConversation(
              channelId: item.channelId,
              channelType: item.channelType,
              title: item.channelId,
              lastMessageAt: now,
            ),
          );
          final msg = ChatMessage(
            messageId: _uuid.v4(),
            channelId: conv.channelId,
            channelType: conv.channelType,
            fromUid: s.profile.uid,
            fromName: s.profile.nickname,
            msgType: item.msgType,
            text: item.text,
            createdAt: now,
          );
          await s.db.insertMessage(msg);
          await s.db.upsertConversation(conv.copyWith(
            lastMessage: msg.previewText,
            lastMessageAt: now,
          ));
          await _refreshSessionView(s, conv.channelId, conv.channelType);
        } else {
          hasPendingAny = true;
        }
      }
    }
    if (!hasPendingAny) {
      _demoSchedulerTimer?.cancel();
      _demoSchedulerTimer = null;
    }
  }

  Future<List<ChatMessage>> listSharedMedia(
    ChatConversation conv,
    String category,
  ) async {
    final s = activeSession;
    if (s == null) return const [];
    return s.db.listSharedMedia(
      conv.channelId,
      conv.channelType,
      category: category,
    );
  }

  /// Synchronous in-memory view of shared media for instant, zero-flicker
  /// rendering inside InfoMediaDrawer.
  List<ChatMessage> sharedMediaCached(
    ChatConversation conv,
    String category,
  ) {
    final s = activeSession;
    if (s == null) return const [];
    final all = (s.messageCache[conv.channelKey] ?? const []).reversed;
    switch (category) {
      case 'photos':
        return all.where((m) => m.msgType == MsgTypes.image).toList();
      case 'files':
        return all.where((m) => m.msgType == MsgTypes.file).toList();
      case 'voice':
        return all.where((m) => m.msgType == MsgTypes.voice).toList();
      case 'links':
        return all
            .where((m) =>
                m.text.contains('http://') || m.text.contains('https://'))
            .toList();
      case 'recalled':
        return all.where((m) => m.isRecalled).toList();
      default:
        return const [];
    }
  }

  Future<List<ChatMessage>> searchAllMessages(String query) async {
    final s = activeSession;
    if (s == null) return const [];
    final localHits = await s.db.searchAllMessages(query);
    if (s.profile.isDemo || query.trim().length < 2) {
      return localHits;
    }
    try {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final res = await api.searchMessagesV34(query: query.trim(), limit: 30);
      final rawList = (res['messages'] as List?) ?? const [];
      final byId = <String, ChatMessage>{
        for (final m in localHits) m.messageId: m,
      };
      for (final item in rawList.whereType<Map<String, dynamic>>()) {
        final msgId = (item['message_id'] ?? '').toString();
        if (msgId.isEmpty || byId.containsKey(msgId)) continue;
        Map<String, dynamic> payload = const {};
        try {
          final parsed = jsonDecode((item['payload_json'] ?? '{}').toString());
          if (parsed is Map<String, dynamic>) payload = parsed;
        } catch (_) {}
        final rawCh = (item['channel_id'] ?? '').toString();
        final chType = (item['channel_type'] as num?)?.toInt() ?? 1;
        String resolvedChannel = rawCh;
        if (chType == ChannelTypes.person && rawCh.startsWith('p:')) {
          final parts = rawCh.split(':');
          if (parts.length == 3) {
            resolvedChannel = parts[1] == s.profile.uid ? parts[2] : parts[1];
          }
        }
        byId[msgId] = ChatMessage(
          messageId: msgId,
          channelId: resolvedChannel,
          channelType: chType,
          fromUid: (item['from_uid'] ?? '').toString(),
          fromName: (payload['from_name'] ?? item['from_uid'] ?? '').toString(),
          msgType: (item['msg_type'] as num?)?.toInt() ?? MsgTypes.text,
          text: (payload['text'] ?? '').toString(),
          createdAt:
              DateTime.tryParse((item['created_at'] ?? '').toString()) ??
                  DateTime.now(),
        );
      }
      final merged = byId.values.toList()
        ..sort((a, b) => b.createdAt.compareTo(a.createdAt));
      return merged;
    } catch (_) {
      return localHits;
    }
  }

  Future<Map<String, String>> getPrivacyRules() async {
    final s = activeSession;
    if (s == null || s.profile.isDemo) {
      return const {'lastSeen': 'everybody', 'chatInvite': 'everybody'};
    }
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    final res = await api.getPrivacySettings();
    final rules = (res['rules'] as Map?) ?? const {};
    final out = <String, String>{};
    rules.forEach((k, v) {
      if (v is Map && v['visibility'] != null) {
        out[k.toString()] = v['visibility'].toString();
      }
    });
    return out;
  }

  Future<void> updatePrivacyRule(String key, String visibility) async {
    final s = activeSession;
    if (s == null || s.profile.isDemo) return;
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    await api.setPrivacyRule(key: key, visibility: visibility);
  }

  Future<Map<String, dynamic>?> resolvePublicGroup(String username) async {
    final s = activeSession;
    if (s == null || s.profile.isDemo) return null;
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    return api.resolveGroupByUsername(username);
  }

  Future<void> changeOwnPassword({
    required String currentPassword,
    required String newPassword,
  }) async {
    final s = activeSession;
    if (s == null || s.profile.isDemo) {
      throw Exception('本地演示账号不支持修改云端登录密码');
    }
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    await api.changeOwnPassword(
      currentPassword: currentPassword,
      newPassword: newPassword,
    );
  }

  Future<void> _syncChannelPref(
    AccountSession s,
    ChatConversation updated,
  ) async {
    if (s.profile.isDemo) return;
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    unawaited(api
        .upsertChannelPref(
          channelId: updated.channelId,
          channelType: updated.channelType,
          isMuted: updated.isMuted,
          isArchived: updated.isArchived,
          isPinned: updated.isPinned,
        )
        .catchError((_) {}));
  }

  Future<void> togglePinConversation(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    final nextPinned = !conv.isPinned;
    await s.db
        .togglePinConversation(conv.channelId, conv.channelType, nextPinned);
    s.conversations = await s.db.listConversations();
    await _syncChannelPref(s, conv.copyWith(isPinned: nextPinned));
    _emitChanges();
  }

  Future<void> toggleMuteConversation(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    final nextMuted = !conv.isMuted;
    await s.db.updateChannelPrefs(
      conv.channelId,
      conv.channelType,
      isMuted: nextMuted,
    );
    s.conversations = await s.db.listConversations();
    await _syncChannelPref(s, conv.copyWith(isMuted: nextMuted));
    _emitChanges();
  }

  Future<void> toggleArchiveConversation(ChatConversation conv) async {
    final s = activeSession;
    if (s == null || conv.isSavedMessages) return;
    final nextArchived = !conv.isArchived;
    await s.db.updateChannelPrefs(
      conv.channelId,
      conv.channelType,
      isArchived: nextArchived,
    );
    s.conversations = await s.db.listConversations();
    await _syncChannelPref(s, conv.copyWith(isArchived: nextArchived));
    _emitChanges();
  }

  Future<void> toggleConversationInFolder(
    ChatFolder folder,
    ChatConversation conv,
  ) async {
    final keys = Set<String>.from(folder.channelKeys);
    if (keys.contains(conv.channelKey)) {
      keys.remove(conv.channelKey);
    } else {
      keys.add(conv.channelKey);
    }
    await saveFolder(folder.copyWith(channelKeys: keys));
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
            iconName: folder.iconName,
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
    _emitChanges();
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
    _emitChanges();
  }

  // Quick Replies CRUD
  Future<void> saveQuickReply(QuickReplyTemplate qr) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.saveQuickReply(qr);
    s.quickReplies = await s.db.listQuickReplies();
    _emitChanges();
  }

  Future<void> deleteQuickReply(String id) async {
    final s = activeSession;
    if (s == null) return;
    await s.db.deleteQuickReply(id);
    s.quickReplies = await s.db.listQuickReplies();
    _emitChanges();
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
    _emitChanges();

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
      _emitChanges();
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
    _emitChanges();
  }

  /// Sends an authentic `.tgs` / Lottie / WebP / PNG sticker (`MsgTypes.sticker = 7`)
  /// and records it in recent stickers.
  Future<void> sendSticker({
    required ChatConversation conv,
    required StickerItem sticker,
    bool isSilent = false,
  }) async {
    _recentStickerIds = [
      sticker.id,
      ..._recentStickerIds.where((id) => id != sticker.id),
    ].take(20).toList();
    final prefs = await SharedPreferences.getInstance();
    await prefs.setStringList(_kRecentStickers, _recentStickerIds);

    await sendMessage(
      conv: conv,
      text: '[贴纸] ${sticker.emoji}',
      msgType: MsgTypes.sticker,
      mediaUrl: sticker.mediaUrl,
      localPath: sticker.localPath,
      fileName: sticker.fileName,
      isSilent: isSilent,
      stickerMeta: sticker.toJson(),
    );
  }

  Future<void> toggleFavoriteSticker(StickerItem sticker) async {
    if (_favoriteStickerIds.contains(sticker.id)) {
      _favoriteStickerIds =
          _favoriteStickerIds.where((id) => id != sticker.id).toList();
    } else {
      _favoriteStickerIds = [sticker.id, ..._favoriteStickerIds];
    }
    final prefs = await SharedPreferences.getInstance();
    await prefs.setStringList(_kFavoriteStickers, _favoriteStickerIds);
    _emitChanges();
  }

  Future<StickerItem?> importCustomSticker(
    File file, {
    String emoji = '🎨',
  }) async {
    final s = activeSession;
    if (s == null || !file.existsSync()) return null;

    final ext = p.extension(file.path).toLowerCase();
    final fmt = ext == '.tgs'
        ? 'tgs'
        : (ext == '.json'
            ? 'lottie_json'
            : (ext == '.webp' ? 'webp' : 'png'));
    var mediaUrl = '';
    if (!s.profile.isDemo) {
      try {
        final api = ApiClient(
          s.profile.apiUrl,
          jwtToken: s.profile.jwtToken,
          router: routeEngine,
        );
        final res = await api.uploadMedia(file, kind: 'sticker');
        mediaUrl =
            ((res['file'] as Map<String, dynamic>?)?['url'] as String?) ?? '';
      } catch (_) {}
    }

    const packId = 'custom_local_pack';
    final item = StickerItem(
      id: 'cst_${_uuid.v4().substring(0, 8)}',
      packId: packId,
      emoji: emoji,
      format: fmt,
      localPath: file.path,
      mediaUrl: mediaUrl,
      fileName: p.basename(file.path),
      label: p.basenameWithoutExtension(file.path),
    );

    final existingIdx =
        s.customStickerPacks.indexWhere((pk) => pk.packId == packId);
    final updatedPack = existingIdx >= 0
        ? StickerPack(
            packId: packId,
            title: s.customStickerPacks[existingIdx].title,
            iconEmoji: '🎨',
            isBuiltIn: false,
            isPublic: true,
            items: [...s.customStickerPacks[existingIdx].items, item],
          )
        : StickerPack(
            packId: packId,
            title: '我的自定义贴纸',
            iconEmoji: '🎨',
            isBuiltIn: false,
            isPublic: true,
            items: [item],
          );

    await s.db.upsertCustomStickerPack(updatedPack);
    s.customStickerPacks = await s.db.listCustomStickerPacks();
    if (!s.profile.isDemo) {
      try {
        final api = ApiClient(
          s.profile.apiUrl,
          jwtToken: s.profile.jwtToken,
          router: routeEngine,
        );
        await api.upsertStickerPack(updatedPack);
      } catch (_) {}
    }
    _emitChanges();
    return item;
  }

  /// Sends 1..N dropped / multi-picked / pasted files via 1:1 `TgSendFilesDialog`:
  /// - Remembers user's last quality (Standard 1280 / HD 2560 / Original 0-loss File)
  /// - Compresses in background Isolate or sends 0-loss original file
  /// - Groups multiple compressed photos into a single golden-ratio Album (`MsgTypes.album = 8`)
  Future<void> sendMediaBatch({
    required ChatConversation conv,
    required SendFilesResult result,
  }) async {
    final s = activeSession;
    if (s == null || result.entries.isEmpty) return;

    await setPreferredImageSendOptions(
      quality: result.quality,
      groupAlbum: result.groupAsAlbum,
    );

    final isOriginalFileMode = result.quality == SendImageQuality.originalFile;
    final photoEntries = result.entries.where((e) => e.isImage).toList();
    final otherEntries = result.entries.where((e) => !e.isImage).toList();

    // 1. Grouped Photo Album (`MsgTypes.album = 8`) when 2+ compressed photos grouped
    if (!isOriginalFileMode &&
        result.groupAsAlbum &&
        photoEntries.length >= 2) {
      final albumItems = <AlbumMediaItem>[];
      for (final entry in photoEntries) {
        final prepared = await ImageCompressor.prepareFile(
          entry.file,
          quality: result.quality,
        );
        var url = '';
        if (!s.profile.isDemo) {
          final api = ApiClient(
            s.profile.apiUrl,
            jwtToken: s.profile.jwtToken,
            router: routeEngine,
          );
          final res = await api.uploadMedia(prepared.file, kind: 'image');
          url = ((res['file'] as Map<String, dynamic>?)?['url'] as String?) ??
              '';
        }
        albumItems.add(AlbumMediaItem(
          mediaUrl: url,
          localPath: prepared.file.path,
          fileName: prepared.fileName,
          fileSize: prepared.finalBytes,
          width: prepared.width,
          height: prepared.height,
          hasSpoiler: entry.hasSpoiler || result.spoilerAll,
          isOriginal: prepared.isOriginal,
        ));
      }

      await sendMessage(
        conv: conv,
        text: result.caption,
        msgType: MsgTypes.album,
        hasSpoiler: result.spoilerAll ||
            photoEntries.every((e) => e.hasSpoiler),
        isSilent: result.isSilent,
        albumItems: albumItems,
      );

      // Send any non-image files in the same drop as individual files
      for (final doc in otherEntries) {
        await sendMediaFile(
          conv: conv,
          file: doc.file,
          msgType: MsgTypes.file,
        );
      }
      return;
    }

    // 2. Individual files (Original 0-loss File OR ungrouped photos)
    for (var i = 0; i < result.entries.length; i++) {
      final entry = result.entries[i];
      final prepared = await ImageCompressor.prepareFile(
        entry.file,
        quality: entry.isImage
            ? result.quality
            : SendImageQuality.originalFile,
      );
      final targetType =
          (!isOriginalFileMode && entry.isImage) ? MsgTypes.image : MsgTypes.file;
      var mediaUrl = '';
      if (!s.profile.isDemo) {
        final api = ApiClient(
          s.profile.apiUrl,
          jwtToken: s.profile.jwtToken,
          router: routeEngine,
        );
        final res = await api.uploadMedia(
          prepared.file,
          kind: targetType == MsgTypes.image ? 'image' : 'file',
        );
        mediaUrl =
            ((res['file'] as Map<String, dynamic>?)?['url'] as String?) ?? '';
      }
      await sendMessage(
        conv: conv,
        text: i == result.entries.length - 1 ? result.caption : '',
        msgType: targetType,
        mediaUrl: mediaUrl,
        localPath: prepared.file.path,
        fileName: prepared.fileName,
        fileSize: prepared.finalBytes,
        hasSpoiler:
            targetType == MsgTypes.image && (entry.hasSpoiler || result.spoilerAll),
        isSilent: result.isSilent,
      );
    }
  }

  Future<void> toggleMarkConversationUnread(ChatConversation conv) async {
    final s = activeSession;
    if (s == null) return;
    final nextUnread = !(conv.markedUnread || conv.unreadCount > 0);
    if (nextUnread) {
      await s.db.setMarkedUnread(conv.channelId, conv.channelType, true);
    } else {
      await s.db.markConversationRead(conv.channelId, conv.channelType);
    }
    s.conversations = await s.db.listConversations();
    if (!s.profile.isDemo) {
      final api = ApiClient(
        s.profile.apiUrl,
        jwtToken: s.profile.jwtToken,
        router: routeEngine,
      );
      unawaited(api
          .upsertChannelPref(
            channelId: conv.channelId,
            channelType: conv.channelType,
            isMuted: conv.isMuted,
            isArchived: conv.isArchived,
            isPinned: conv.isPinned,
            markedUnread: nextUnread,
          )
          .catchError((_) {}));
    }
    _emitChanges();
  }

  Future<List<ChatMessage>> searchGlobalMessages(
    String query, {
    String category = 'messages',
  }) async {
    final s = activeSession;
    if (s == null) return const [];
    return s.db.searchMessagesGlobal(query, category: category);
  }
}
