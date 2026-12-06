import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:http/http.dart' as http;
import '../models/models.dart';
import 'endpoint_router.dart';

class ApiException implements Exception {
  final int statusCode;
  final String message;
  const ApiException(this.statusCode, this.message);

  @override
  String toString() => message;
}

class ApiClient {
  final String baseUrl;
  final String? jwtToken;
  final http.Client _http;
  final EndpointRouter? router;

  ApiClient(
    this.baseUrl, {
    this.jwtToken,
    http.Client? client,
    this.router,
  }) : _http = client ?? http.Client();

  String get _cleanBase {
    final routed = router?.activeEndpoint?.apiUrl;
    final active = (routed != null && routed.isNotEmpty) ? routed : baseUrl;
    return active.replaceAll(RegExp(r'/+$'), '');
  }

  Map<String, String> get _headers => {
        'Content-Type': 'application/json',
        if (jwtToken != null && jwtToken!.isNotEmpty)
          'Authorization': 'Bearer $jwtToken',
      };

  static bool _isRetryableStatus(int code) =>
      code == 502 || code == 503 || code == 504;

  /// Executes an HTTP call with automatic transparent EndpointRouter failover
  /// (1 retry on the newly elected healthy backup edge) when network/5xx fails.
  Future<http.Response> _withFailover(
    Future<http.Response> Function(String base) call,
  ) async {
    final firstBase = _cleanBase;
    try {
      final resp = await call(firstBase);
      if (router != null && _isRetryableStatus(resp.statusCode)) {
        final next = await router!.reportFailureAndSwitch();
        if (next != null && next.apiUrl.isNotEmpty) {
          return await call(next.apiUrl.replaceAll(RegExp(r'/+$'), ''));
        }
      }
      return resp;
    } on SocketException {
      if (router != null) {
        final next = await router!.reportFailureAndSwitch();
        if (next != null && next.apiUrl.isNotEmpty) {
          return await call(next.apiUrl.replaceAll(RegExp(r'/+$'), ''));
        }
      }
      rethrow;
    } on TimeoutException {
      if (router != null) {
        final next = await router!.reportFailureAndSwitch();
        if (next != null && next.apiUrl.isNotEmpty) {
          return await call(next.apiUrl.replaceAll(RegExp(r'/+$'), ''));
        }
      }
      rethrow;
    } on http.ClientException {
      if (router != null) {
        final next = await router!.reportFailureAndSwitch();
        if (next != null && next.apiUrl.isNotEmpty) {
          return await call(next.apiUrl.replaceAll(RegExp(r'/+$'), ''));
        }
      }
      rethrow;
    }
  }

  Future<Map<String, dynamic>> _handle(http.Response resp) async {
    final text = utf8.decode(resp.bodyBytes);
    final data = text.isNotEmpty
        ? jsonDecode(text) as Map<String, dynamic>
        : <String, dynamic>{};
    if (resp.statusCode < 200 || resp.statusCode >= 300) {
      throw ApiException(
        resp.statusCode,
        (data['error'] as String?) ?? 'HTTP ${resp.statusCode}',
      );
    }
    return data;
  }

  Future<Map<String, dynamic>> checkHealth() async {
    final resp = await _withFailover((b) => _http
        .get(Uri.parse('$b/api/v1/health'))
        .timeout(const Duration(seconds: 5)));
    return _handle(resp);
  }

  Future<Map<String, dynamic>> getPublicConfig() async {
    final resp = await _withFailover((b) => _http
        .get(Uri.parse('$b/api/v1/config/public'))
        .timeout(const Duration(seconds: 5)));
    return _handle(resp);
  }

  Future<Map<String, dynamic>> fetchClusterRoutes() async {
    final resp = await _withFailover((b) => _http
        .get(Uri.parse('$b/api/v1/cluster/routes'))
        .timeout(const Duration(seconds: 5)));
    return _handle(resp);
  }

  Future<Map<String, dynamic>> login({
    required String login,
    required String password,
    int deviceFlag = 1,
  }) async {
    final resp = await _withFailover((b) => _http
        .post(
          Uri.parse('$b/api/v1/auth/login'),
          headers: _headers,
          body: jsonEncode({
            'login': login,
            'password': password,
            'device_flag': deviceFlag,
          }),
        )
        .timeout(const Duration(seconds: 8)));
    return _handle(resp);
  }

  Future<Map<String, dynamic>> register({
    required String username,
    required String password,
    String nickname = '',
    String phone = '',
    String inviteCode = '',
    int deviceFlag = 1,
  }) async {
    final resp = await _withFailover((b) => _http
        .post(
          Uri.parse('$b/api/v1/auth/register'),
          headers: _headers,
          body: jsonEncode({
            'username': username,
            'password': password,
            'nickname': nickname,
            'phone': phone,
            'invite_code': inviteCode,
            'device_flag': deviceFlag,
          }),
        )
        .timeout(const Duration(seconds: 8)));
    return _handle(resp);
  }

  Future<List<Map<String, dynamic>>> listContacts() async {
    final data = await _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/contacts'),
          headers: _headers,
        )));
    return ((data['contacts'] as List?) ?? []).cast<Map<String, dynamic>>();
  }

  Future<Map<String, dynamic>> addContact(String username,
      {String remark = ''}) async {
    return _handle(await _withFailover((b) => _http.post(
          Uri.parse('$b/api/v1/contacts/add'),
          headers: _headers,
          body: jsonEncode({'username': username, 'remark': remark}),
        )));
  }

  Future<List<Map<String, dynamic>>> listGroups() async {
    final data = await _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/groups'),
          headers: _headers,
        )));
    return ((data['groups'] as List?) ?? []).cast<Map<String, dynamic>>();
  }

  Future<Map<String, dynamic>> createGroup(
      String name, List<String> memberUids) async {
    return _handle(await _withFailover((b) => _http.post(
          Uri.parse('$b/api/v1/groups'),
          headers: _headers,
          body: jsonEncode({'name': name, 'member_uids': memberUids}),
        )));
  }

  Future<Map<String, dynamic>> sendMessage({
    required String messageId,
    required String channelId,
    required int channelType,
    required Map<String, dynamic> payload,
  }) async {
    return _handle(await _withFailover((b) => _http.post(
          Uri.parse('$b/api/v1/messages/send'),
          headers: _headers,
          body: jsonEncode({
            'message_id': messageId,
            'channel_id': channelId,
            'channel_type': channelType,
            'payload': payload,
          }),
        )));
  }

  Future<void> editMessage({
    required String messageId,
    required String channelId,
    required int channelType,
    required String newText,
  }) async {
    await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/edit'),
      headers: _headers,
      body: jsonEncode({
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
        'new_text': newText,
      }),
    ));
  }

  Future<void> recallMessage({
    required String messageId,
    required String channelId,
    required int channelType,
  }) async {
    await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/recall'),
      headers: _headers,
      body: jsonEncode({
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
      }),
    ));
  }

  Future<void> sendReadReceipt({
    required String channelId,
    required int channelType,
    required String lastMsgId,
  }) async {
    await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/read'),
      headers: _headers,
      body: jsonEncode({
        'channel_id': channelId,
        'channel_type': channelType,
        'last_msg_id': lastMsgId,
      }),
    ));
  }

  Future<Map<String, dynamic>> fetchHistory(
      String channelId, int channelType) async {
    return _handle(await _http.get(
      Uri.parse(
          '$_cleanBase/api/v1/messages/history?channel_id=$channelId&channel_type=$channelType&limit=100'),
      headers: _headers,
    ));
  }

  Future<List<Map<String, dynamic>>> listFolders() async {
    final data = await _handle(await _http.get(
      Uri.parse('$_cleanBase/api/v1/folders'),
      headers: _headers,
    ));
    return ((data['folders'] as List?) ?? []).cast<Map<String, dynamic>>();
  }

  Future<Map<String, dynamic>> createFolder({
    required String name,
    required String colorHex,
    String iconName = 'folder_custom',
    required List<Map<String, dynamic>> items,
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/folders'),
      headers: _headers,
      body: jsonEncode({
        'name': name,
        'color_hex': colorHex,
        'icon_name': iconName,
        'items': items,
      }),
    ));
  }

  Future<void> deleteFolder(String folderId) async {
    await _handle(await _http.delete(
      Uri.parse('$_cleanBase/api/v1/folders/$folderId'),
      headers: _headers,
    ));
  }

  Future<Map<String, dynamic>> createBroadcastTask({
    required String title,
    required String templateText,
    required int throttleMs,
    required List<Map<String, dynamic>> targets,
    String mediaFileId = '',
    int mediaType = 1,
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/broadcast/tasks'),
      headers: _headers,
      body: jsonEncode({
        'title': title,
        'template_text': templateText,
        'throttle_ms': throttleMs,
        'targets': targets,
        'media_file_id': mediaFileId,
        'media_type': mediaType,
      }),
    ));
  }

  Future<Map<String, dynamic>> uploadMedia(
    File file, {
    required String kind,
    int durationMs = 0,
  }) async {
    final req = http.MultipartRequest(
      'POST',
      Uri.parse('$_cleanBase/api/v1/media/upload'),
    );
    if (jwtToken != null && jwtToken!.isNotEmpty) {
      req.headers['Authorization'] = 'Bearer $jwtToken';
    }
    req.fields['kind'] = kind;
    req.fields['duration_ms'] = durationMs.toString();
    req.files.add(await http.MultipartFile.fromPath('file', file.path));
    final streamed = await req.send();
    final resp = await http.Response.fromStream(streamed);
    return _handle(resp);
  }

  Future<Map<String, dynamic>> checkUpdate(
      String platform, int versionCode) async {
    return _handle(await _http
        .get(Uri.parse(
            '$_cleanBase/api/v1/updater/check?platform=$platform&version_code=$versionCode'))
        .timeout(const Duration(seconds: 6)));
  }

  // Admin APIs
  Future<Map<String, dynamic>> adminGetSettings() async =>
      _handle(await _http.get(
        Uri.parse('$_cleanBase/api/v1/admin/settings'),
        headers: _headers,
      ));

  Future<Map<String, dynamic>> adminUpdateSettings(
      Map<String, String> settings) async {
    return _handle(await _http.patch(
      Uri.parse('$_cleanBase/api/v1/admin/settings'),
      headers: _headers,
      body: jsonEncode(settings),
    ));
  }

  Future<List<Map<String, dynamic>>> adminListInvites() async {
    final d = await _handle(await _http.get(
      Uri.parse('$_cleanBase/api/v1/admin/invites'),
      headers: _headers,
    ));
    return ((d['invites'] as List?) ?? []).cast<Map<String, dynamic>>();
  }

  Future<Map<String, dynamic>> adminCreateInvite({int maxUses = 10}) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/admin/invites'),
      headers: _headers,
      body: jsonEncode({'max_uses': maxUses, 'valid_days': 30}),
    ));
  }

  Future<Map<String, dynamic>> adminCreateUser({
    required String username,
    required String nickname,
    required String password,
    String role = 'member',
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/admin/users'),
      headers: _headers,
      body: jsonEncode({
        'username': username,
        'nickname': nickname,
        'password': password,
        'role': role,
      }),
    ));
  }

  Future<List<Map<String, dynamic>>> adminRecalledAudit() async {
    final d = await _handle(await _http.get(
      Uri.parse('$_cleanBase/api/v1/admin/audit/recalled'),
      headers: _headers,
    ));
    return ((d['recalled_messages'] as List?) ?? [])
        .cast<Map<String, dynamic>>();
  }

  Future<Map<String, dynamic>> adminPublishRelease(AppReleaseInfo rel) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/admin/releases'),
      headers: _headers,
      body: jsonEncode({
        'platform': rel.platform,
        'version_name': rel.versionName,
        'version_code': rel.versionCode,
        'download_url': rel.downloadUrl,
        'sha256': rel.sha256,
        'changelog': rel.changelog,
        'force_update': rel.forceUpdate,
      }),
    ));
  }

  // ---- v2.0.0 Collaborative & Telegram-Grade APIs ----

  Future<Map<String, dynamic>> pinMessage({
    required String channelId,
    required int channelType,
    required String messageId,
    required String previewText,
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/pin'),
      headers: _headers,
      body: jsonEncode({
        'channel_id': channelId,
        'channel_type': channelType,
        'message_id': messageId,
        'preview_text': previewText,
      }),
    ));
  }

  Future<void> unpinMessage(String channelId, int channelType) async {
    await _handle(await _http.delete(
      Uri.parse(
          '$_cleanBase/api/v1/messages/pin?channel_id=$channelId&channel_type=$channelType'),
      headers: _headers,
    ));
  }

  Future<Map<String, dynamic>?> getPinnedMessage(
      String channelId, int channelType) async {
    final res = await _handle(await _http.get(
      Uri.parse(
          '$_cleanBase/api/v1/messages/pin?channel_id=$channelId&channel_type=$channelType'),
      headers: _headers,
    ));
    return res['pinned'] as Map<String, dynamic>?;
  }

  Future<Map<String, List<String>>> toggleReaction({
    required String messageId,
    required String channelId,
    required int channelType,
    required String emoji,
  }) async {
    final res = await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/react'),
      headers: _headers,
      body: jsonEncode({
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
        'emoji': emoji,
      }),
    ));
    return ChatMessage.parseReactionsMap(res['reactions']);
  }

  Future<Map<String, dynamic>> forwardMessages({
    required List<Map<String, dynamic>> targets,
    required List<Map<String, dynamic>> messages,
    required bool hideSender,
    required bool mergeCard,
    required String sourceTitle,
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/messages/forward'),
      headers: _headers,
      body: jsonEncode({
        'targets': targets,
        'messages': messages,
        'hide_sender': hideSender,
        'merge_card': mergeCard,
        'source_title': sourceTitle,
      }),
    ));
  }

  Future<Map<String, dynamic>> createPoll({
    required String channelId,
    required int channelType,
    required String question,
    required List<String> options,
    bool allowMultiple = false,
    bool isAnonymous = false,
  }) async {
    return _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/polls'),
      headers: _headers,
      body: jsonEncode({
        'channel_id': channelId,
        'channel_type': channelType,
        'question': question,
        'options': options,
        'allow_multiple': allowMultiple,
        'is_anonymous': isAnonymous,
      }),
    ));
  }

  Future<PollModel> votePoll(String pollId, List<int> optionIndices) async {
    final res = await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/polls/$pollId/vote'),
      headers: _headers,
      body: jsonEncode({'option_indices': optionIndices}),
    ));
    return PollModel.fromJson(res['poll'] as Map<String, dynamic>);
  }

  Future<PollModel> closePoll(String pollId) async {
    final res = await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/polls/$pollId/close'),
      headers: _headers,
    ));
    return PollModel.fromJson(res['poll'] as Map<String, dynamic>);
  }

  Future<ScheduledMessageItem> createScheduledMessage({
    required String channelId,
    required int channelType,
    required Map<String, dynamic> payload,
    required DateTime sendAt,
  }) async {
    final res = await _handle(await _http.post(
      Uri.parse('$_cleanBase/api/v1/scheduled'),
      headers: _headers,
      body: jsonEncode({
        'channel_id': channelId,
        'channel_type': channelType,
        'payload': payload,
        'send_at': sendAt.toUtc().toIso8601String(),
      }),
    ));
    return ScheduledMessageItem.fromServerJson(
        res['scheduled'] as Map<String, dynamic>);
  }

  Future<List<ScheduledMessageItem>> listScheduledMessages() async {
    final res = await _handle(await _http.get(
      Uri.parse('$_cleanBase/api/v1/scheduled'),
      headers: _headers,
    ));
    return ((res['scheduled_messages'] as List?) ?? [])
        .map((e) =>
            ScheduledMessageItem.fromServerJson(e as Map<String, dynamic>))
        .toList();
  }

  Future<void> cancelScheduledMessage(String id) async {
    await _handle(await _http.delete(
      Uri.parse('$_cleanBase/api/v1/scheduled/$id'),
      headers: _headers,
    ));
  }

  Future<void> upsertChannelPref({
    required String channelId,
    required int channelType,
    required bool isMuted,
    required bool isArchived,
    required bool isPinned,
    bool markedUnread = false,
  }) async {
    await _handle(await _withFailover((b) => _http.put(
          Uri.parse('$b/api/v1/channels/prefs'),
          headers: _headers,
          body: jsonEncode({
            'channel_id': channelId,
            'channel_type': channelType,
            'is_muted': isMuted,
            'is_archived': isArchived,
            'is_pinned': isPinned,
            'marked_unread': markedUnread,
          }),
        )));
  }

  Future<List<Map<String, dynamic>>> listChannelPrefs() async {
    final res = await _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/channels/prefs'),
          headers: _headers,
        )));
    return ((res['prefs'] as List?) ?? []).cast<Map<String, dynamic>>();
  }

  Future<List<StickerPack>> listStickerPacks() async {
    final res = await _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/stickers/packs'),
          headers: _headers,
        )));
    return ((res['packs'] as List?) ?? const [])
        .whereType<Map<String, dynamic>>()
        .map(StickerPack.fromJson)
        .toList();
  }

  Future<StickerPack> upsertStickerPack(StickerPack pack) async {
    final res = await _handle(await _withFailover((b) => _http.post(
          Uri.parse('$b/api/v1/stickers/packs'),
          headers: _headers,
          body: jsonEncode({
            'pack_id': pack.packId,
            'title': pack.title,
            'is_public': pack.isPublic,
            'items': pack.items.map((e) => e.toJson()).toList(),
          }),
        )));
    return StickerPack.fromJson(res['pack'] as Map<String, dynamic>);
  }

  Future<void> deleteStickerPack(String packId) async {
    await _handle(await _withFailover((b) => _http.delete(
          Uri.parse('$b/api/v1/stickers/packs/$packId'),
          headers: _headers,
        )));
  }

  // ---- v3.4.0 Flagship Sync: Server Full-Text Search, Privacy, @Group Resolve & Password Change ----

  Future<Map<String, dynamic>> searchMessagesV34({
    String? channelId,
    int? channelType,
    String query = '',
    String mediaFilter = '',
    int limit = 40,
  }) async {
    final params = <String, String>{'limit': limit.toString()};
    if (channelId != null && channelId.isNotEmpty) {
      params['channel_id'] = channelId;
      if (channelType != null) {
        params['channel_type'] = channelType.toString();
      }
    }
    if (query.trim().isNotEmpty) params['q'] = query.trim();
    if (mediaFilter.isNotEmpty) params['media_filter'] = mediaFilter;
    final qs = Uri(queryParameters: params).query;
    return _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/messages/search?$qs'),
          headers: _headers,
        )));
  }

  Future<Map<String, dynamic>> getPrivacySettings() async {
    return _handle(await _withFailover((b) => _http.get(
          Uri.parse('$b/api/v1/account/privacy'),
          headers: _headers,
        )));
  }

  Future<Map<String, dynamic>> setPrivacyRule({
    required String key,
    required String visibility,
  }) async {
    return _handle(await _withFailover((b) => _http.put(
          Uri.parse('$b/api/v1/account/privacy'),
          headers: _headers,
          body: jsonEncode({
            'key': key,
            'visibility': visibility,
          }),
        )));
  }

  Future<Map<String, dynamic>?> resolveGroupByUsername(String username) async {
    final clean = username.trim().replaceFirst(RegExp(r'^@+'), '');
    if (clean.isEmpty) return null;
    try {
      final res = await _handle(await _withFailover((b) => _http.get(
            Uri.parse('$b/api/v1/groups/resolve/${Uri.encodeComponent(clean)}'),
            headers: _headers,
          )));
      final g = res['group'];
      return g is Map<String, dynamic> ? g : null;
    } catch (_) {
      return null;
    }
  }

  Future<void> changeOwnPassword({
    required String currentPassword,
    required String newPassword,
  }) async {
    await _handle(await _withFailover((b) => _http.post(
          Uri.parse('$b/api/v1/account/password'),
          headers: _headers,
          body: jsonEncode({
            'current_password': currentPassword,
            'new_password': newPassword,
          }),
        )));
  }
}
