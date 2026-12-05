import 'dart:convert';

class MsgTypes {
  static const int text = 1;
  static const int image = 2;
  static const int file = 3;
  static const int voice = 4;
  static const int editCmd = 101;
  static const int recallCmd = 102;
  static const int readCmd = 103;
}

class ChannelTypes {
  static const int person = 1;
  static const int group = 2;
}

class AccountProfile {
  final String accountId;
  final String uid;
  final String username;
  final String nickname;
  final String role;
  final String apiUrl;
  final String wsUrl;
  final String jwtToken;
  final String imToken;
  final bool isDemo;
  final String antiRecallPolicy;
  final String broadcastPolicy;
  final String registrationMode;

  const AccountProfile({
    required this.accountId,
    required this.uid,
    required this.username,
    required this.nickname,
    required this.role,
    required this.apiUrl,
    required this.wsUrl,
    required this.jwtToken,
    required this.imToken,
    this.isDemo = false,
    this.antiRecallPolicy = 'all_users',
    this.broadcastPolicy = 'all_users',
    this.registrationMode = 'invite_only',
  });

  bool get isAdmin => role == 'super_admin' || role == 'admin';

  bool get canViewRecalledOriginal =>
      antiRecallPolicy == 'all_users' || isAdmin;

  bool get canBroadcast => broadcastPolicy == 'all_users' || isAdmin;

  AccountProfile copyWith({
    String? nickname,
    String? role,
    String? jwtToken,
    String? imToken,
    String? antiRecallPolicy,
    String? broadcastPolicy,
    String? registrationMode,
  }) {
    return AccountProfile(
      accountId: accountId,
      uid: uid,
      username: username,
      nickname: nickname ?? this.nickname,
      role: role ?? this.role,
      apiUrl: apiUrl,
      wsUrl: wsUrl,
      jwtToken: jwtToken ?? this.jwtToken,
      imToken: imToken ?? this.imToken,
      isDemo: isDemo,
      antiRecallPolicy: antiRecallPolicy ?? this.antiRecallPolicy,
      broadcastPolicy: broadcastPolicy ?? this.broadcastPolicy,
      registrationMode: registrationMode ?? this.registrationMode,
    );
  }

  Map<String, dynamic> toJson() => {
        'account_id': accountId,
        'uid': uid,
        'username': username,
        'nickname': nickname,
        'role': role,
        'api_url': apiUrl,
        'ws_url': wsUrl,
        'jwt_token': jwtToken,
        'im_token': imToken,
        'is_demo': isDemo,
        'anti_recall_policy': antiRecallPolicy,
        'broadcast_policy': broadcastPolicy,
        'registration_mode': registrationMode,
      };

  factory AccountProfile.fromJson(Map<String, dynamic> j) => AccountProfile(
        accountId: j['account_id'] as String,
        uid: j['uid'] as String,
        username: j['username'] as String,
        nickname: j['nickname'] as String,
        role: (j['role'] as String?) ?? 'member',
        apiUrl: (j['api_url'] as String?) ?? 'http://127.0.0.1:8080',
        wsUrl: (j['ws_url'] as String?) ?? 'ws://127.0.0.1:5200',
        jwtToken: (j['jwt_token'] as String?) ?? '',
        imToken: (j['im_token'] as String?) ?? '',
        isDemo: (j['is_demo'] as bool?) ?? false,
        antiRecallPolicy: (j['anti_recall_policy'] as String?) ?? 'all_users',
        broadcastPolicy: (j['broadcast_policy'] as String?) ?? 'all_users',
        registrationMode: (j['registration_mode'] as String?) ?? 'invite_only',
      );
}

class ChatConversation {
  final String channelId;
  final int channelType;
  final String title;
  final String subtitle;
  final String lastMessage;
  final DateTime lastMessageAt;
  final int unreadCount;
  final bool isPinned;
  final bool hasRecalled;
  final int memberCount;

  const ChatConversation({
    required this.channelId,
    required this.channelType,
    required this.title,
    this.subtitle = '',
    this.lastMessage = '',
    required this.lastMessageAt,
    this.unreadCount = 0,
    this.isPinned = false,
    this.hasRecalled = false,
    this.memberCount = 2,
  });

  String get channelKey => '$channelType:$channelId';
  bool get isGroup => channelType == ChannelTypes.group;

  ChatConversation copyWith({
    String? title,
    String? subtitle,
    String? lastMessage,
    DateTime? lastMessageAt,
    int? unreadCount,
    bool? isPinned,
    bool? hasRecalled,
    int? memberCount,
  }) {
    return ChatConversation(
      channelId: channelId,
      channelType: channelType,
      title: title ?? this.title,
      subtitle: subtitle ?? this.subtitle,
      lastMessage: lastMessage ?? this.lastMessage,
      lastMessageAt: lastMessageAt ?? this.lastMessageAt,
      unreadCount: unreadCount ?? this.unreadCount,
      isPinned: isPinned ?? this.isPinned,
      hasRecalled: hasRecalled ?? this.hasRecalled,
      memberCount: memberCount ?? this.memberCount,
    );
  }

  Map<String, Object?> toDbMap() => {
        'channel_id': channelId,
        'channel_type': channelType,
        'title': title,
        'subtitle': subtitle,
        'last_message': lastMessage,
        'last_message_at': lastMessageAt.millisecondsSinceEpoch,
        'unread_count': unreadCount,
        'is_pinned': isPinned ? 1 : 0,
        'has_recalled': hasRecalled ? 1 : 0,
        'member_count': memberCount,
      };

  factory ChatConversation.fromDbMap(Map<String, Object?> m) => ChatConversation(
        channelId: m['channel_id'] as String,
        channelType: m['channel_type'] as int,
        title: m['title'] as String,
        subtitle: (m['subtitle'] as String?) ?? '',
        lastMessage: (m['last_message'] as String?) ?? '',
        lastMessageAt: DateTime.fromMillisecondsSinceEpoch(
          (m['last_message_at'] as int?) ?? 0,
        ),
        unreadCount: (m['unread_count'] as int?) ?? 0,
        isPinned: ((m['is_pinned'] as int?) ?? 0) == 1,
        hasRecalled: ((m['has_recalled'] as int?) ?? 0) == 1,
        memberCount: (m['member_count'] as int?) ?? 2,
      );
}

class ChatMessage {
  final String messageId;
  final String channelId;
  final int channelType;
  final String fromUid;
  final String fromName;
  final int msgType;
  final String text;
  final String mediaUrl;
  final String localPath;
  final String fileName;
  final int fileSize;
  final int durationMs;
  final String replyToId;
  final String replyPreview;
  final bool isEdited;
  final List<String> editHistory;
  final bool isRecalled;
  final String recalledBy;
  final DateTime? recalledAt;
  final bool isReadByPeer;
  final bool isRedacted;
  final DateTime createdAt;

  const ChatMessage({
    required this.messageId,
    required this.channelId,
    required this.channelType,
    required this.fromUid,
    this.fromName = '',
    this.msgType = MsgTypes.text,
    this.text = '',
    this.mediaUrl = '',
    this.localPath = '',
    this.fileName = '',
    this.fileSize = 0,
    this.durationMs = 0,
    this.replyToId = '',
    this.replyPreview = '',
    this.isEdited = false,
    this.editHistory = const [],
    this.isRecalled = false,
    this.recalledBy = '',
    this.recalledAt,
    this.isReadByPeer = false,
    this.isRedacted = false,
    required this.createdAt,
  });

  String get previewText {
    if (isRecalled && isRedacted) return '[对方已撤回一条消息]';
    final prefix = isRecalled ? '[已撤回·留存] ' : '';
    switch (msgType) {
      case MsgTypes.image:
        return '$prefix[图片] ${text.isNotEmpty ? text : fileName}';
      case MsgTypes.file:
        return '$prefix[文件] $fileName';
      case MsgTypes.voice:
        final sec = (durationMs / 1000).ceil().clamp(1, 300);
        return '$prefix[语音 ${sec}s]';
      default:
        return '$prefix$text';
    }
  }

  ChatMessage copyWith({
    String? text,
    bool? isEdited,
    List<String>? editHistory,
    bool? isRecalled,
    String? recalledBy,
    DateTime? recalledAt,
    bool? isReadByPeer,
    bool? isRedacted,
  }) {
    return ChatMessage(
      messageId: messageId,
      channelId: channelId,
      channelType: channelType,
      fromUid: fromUid,
      fromName: fromName,
      msgType: msgType,
      text: text ?? this.text,
      mediaUrl: mediaUrl,
      localPath: localPath,
      fileName: fileName,
      fileSize: fileSize,
      durationMs: durationMs,
      replyToId: replyToId,
      replyPreview: replyPreview,
      isEdited: isEdited ?? this.isEdited,
      editHistory: editHistory ?? this.editHistory,
      isRecalled: isRecalled ?? this.isRecalled,
      recalledBy: recalledBy ?? this.recalledBy,
      recalledAt: recalledAt ?? this.recalledAt,
      isReadByPeer: isReadByPeer ?? this.isReadByPeer,
      isRedacted: isRedacted ?? this.isRedacted,
      createdAt: createdAt,
    );
  }

  Map<String, Object?> toDbMap() => {
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
        'from_uid': fromUid,
        'from_name': fromName,
        'msg_type': msgType,
        'text': text,
        'media_url': mediaUrl,
        'local_path': localPath,
        'file_name': fileName,
        'file_size': fileSize,
        'duration_ms': durationMs,
        'reply_to_id': replyToId,
        'reply_preview': replyPreview,
        'is_edited': isEdited ? 1 : 0,
        'edit_history': jsonEncode(editHistory),
        'is_recalled': isRecalled ? 1 : 0,
        'recalled_by': recalledBy,
        'recalled_at': recalledAt?.millisecondsSinceEpoch,
        'is_read_by_peer': isReadByPeer ? 1 : 0,
        'is_redacted': isRedacted ? 1 : 0,
        'created_at': createdAt.millisecondsSinceEpoch,
      };

  factory ChatMessage.fromDbMap(Map<String, Object?> m) {
    List<String> hist = [];
    final rawHist = m['edit_history'] as String?;
    if (rawHist != null && rawHist.isNotEmpty) {
      try {
        hist = (jsonDecode(rawHist) as List).map((e) => e.toString()).toList();
      } catch (_) {}
    }
    return ChatMessage(
      messageId: m['message_id'] as String,
      channelId: m['channel_id'] as String,
      channelType: m['channel_type'] as int,
      fromUid: m['from_uid'] as String,
      fromName: (m['from_name'] as String?) ?? '',
      msgType: (m['msg_type'] as int?) ?? MsgTypes.text,
      text: (m['text'] as String?) ?? '',
      mediaUrl: (m['media_url'] as String?) ?? '',
      localPath: (m['local_path'] as String?) ?? '',
      fileName: (m['file_name'] as String?) ?? '',
      fileSize: (m['file_size'] as int?) ?? 0,
      durationMs: (m['duration_ms'] as int?) ?? 0,
      replyToId: (m['reply_to_id'] as String?) ?? '',
      replyPreview: (m['reply_preview'] as String?) ?? '',
      isEdited: ((m['is_edited'] as int?) ?? 0) == 1,
      editHistory: hist,
      isRecalled: ((m['is_recalled'] as int?) ?? 0) == 1,
      recalledBy: (m['recalled_by'] as String?) ?? '',
      recalledAt: m['recalled_at'] != null
          ? DateTime.fromMillisecondsSinceEpoch(m['recalled_at'] as int)
          : null,
      isReadByPeer: ((m['is_read_by_peer'] as int?) ?? 0) == 1,
      isRedacted: ((m['is_redacted'] as int?) ?? 0) == 1,
      createdAt: DateTime.fromMillisecondsSinceEpoch(
        (m['created_at'] as int?) ?? 0,
      ),
    );
  }
}

class ChatFolder {
  final String id;
  final String name;
  final String colorHex;
  final String iconName;
  final int sortOrder;
  final Set<String> channelKeys;

  const ChatFolder({
    required this.id,
    required this.name,
    this.colorHex = '#16A34A',
    this.iconName = 'folder',
    this.sortOrder = 0,
    this.channelKeys = const {},
  });

  ChatFolder copyWith({
    String? name,
    String? colorHex,
    String? iconName,
    int? sortOrder,
    Set<String>? channelKeys,
  }) {
    return ChatFolder(
      id: id,
      name: name ?? this.name,
      colorHex: colorHex ?? this.colorHex,
      iconName: iconName ?? this.iconName,
      sortOrder: sortOrder ?? this.sortOrder,
      channelKeys: channelKeys ?? this.channelKeys,
    );
  }
}

class QuickReplyTemplate {
  final String id;
  final String category;
  final String title;
  final String content;

  const QuickReplyTemplate({
    required this.id,
    required this.category,
    required this.title,
    required this.content,
  });
}

class BroadcastTargetItem {
  final String channelId;
  final int channelType;
  final String targetName;
  final String renderedText;
  final String status; // pending, sent, failed
  final String errorMessage;

  const BroadcastTargetItem({
    required this.channelId,
    required this.channelType,
    required this.targetName,
    required this.renderedText,
    this.status = 'pending',
    this.errorMessage = '',
  });

  BroadcastTargetItem copyWith({
    String? status,
    String? errorMessage,
  }) {
    return BroadcastTargetItem(
      channelId: channelId,
      channelType: channelType,
      targetName: targetName,
      renderedText: renderedText,
      status: status ?? this.status,
      errorMessage: errorMessage ?? this.errorMessage,
    );
  }
}

class BroadcastTaskRecord {
  final String id;
  final String title;
  final String templateText;
  final int throttleMs;
  final String status; // running, completed, partial, failed
  final List<BroadcastTargetItem> targets;
  final DateTime createdAt;

  const BroadcastTaskRecord({
    required this.id,
    required this.title,
    required this.templateText,
    this.throttleMs = 250,
    this.status = 'running',
    required this.targets,
    required this.createdAt,
  });

  int get sentCount => targets.where((t) => t.status == 'sent').length;
  int get failedCount => targets.where((t) => t.status == 'failed').length;
  int get totalCount => targets.length;
}

class AppReleaseInfo {
  final String platform;
  final String versionName;
  final int versionCode;
  final String downloadUrl;
  final String sha256;
  final String changelog;
  final bool forceUpdate;

  const AppReleaseInfo({
    required this.platform,
    required this.versionName,
    required this.versionCode,
    required this.downloadUrl,
    required this.sha256,
    required this.changelog,
    required this.forceUpdate,
  });

  factory AppReleaseInfo.fromJson(Map<String, dynamic> j) => AppReleaseInfo(
        platform: (j['platform'] as String?) ?? 'windows',
        versionName: (j['version_name'] as String?) ?? '1.0.0',
        versionCode: (j['version_code'] as int?) ?? 1,
        downloadUrl: (j['download_url'] as String?) ?? '',
        sha256: (j['sha256'] as String?) ?? '',
        changelog: (j['changelog'] as String?) ?? '',
        forceUpdate: (j['force_update'] as bool?) ?? false,
      );
}
