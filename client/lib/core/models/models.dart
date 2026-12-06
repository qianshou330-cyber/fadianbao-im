import 'dart:convert';

class MsgTypes {
  static const int text = 1;
  static const int image = 2;
  static const int file = 3;
  static const int voice = 4;
  static const int poll = 5;
  static const int mergedForward = 6;
  static const int sticker = 7;
  static const int album = 8;
  static const int editCmd = 101;
  static const int recallCmd = 102;
  static const int readCmd = 103;
  static const int pinCmd = 104;
  static const int reactionCmd = 105;
  static const int pollVoteCmd = 106;
}

class ChannelTypes {
  static const int person = 1;
  static const int group = 2;
}

enum SendImageQuality {
  standard1280('standard_1280', '标准压缩 (1280px)', '省流极速发送'),
  hd2560('hd_2560', '高清图片 (2560px)', '兼顾清晰度与体积'),
  originalFile('original_file', '原图 / 文件 (0 压缩)', '100% 原始无损画质');

  final String key;
  final String label;
  final String subtitle;
  const SendImageQuality(this.key, this.label, this.subtitle);

  static SendImageQuality fromKey(String? raw) {
    for (final v in values) {
      if (v.key == raw) return v;
    }
    return SendImageQuality.standard1280;
  }
}

enum DoubleClickBubbleAction {
  reply('reply', '快捷回复'),
  reactHeart('react_heart', '快速点 ❤️ 表态');

  final String key;
  final String label;
  const DoubleClickBubbleAction(this.key, this.label);

  static DoubleClickBubbleAction fromKey(String? raw) {
    for (final v in values) {
      if (v.key == raw) return v;
    }
    return DoubleClickBubbleAction.reply;
  }
}

enum AppColorSchemePreset {
  tgClassic('tg_classic', 'Telegram 经典', '官方经典蓝白 / 暗夜深海蓝'),
  fdbEmerald('fdb_emerald', '发电报翠绿', '品牌翠绿 / 官方暗夜墨绿');

  final String key;
  final String label;
  final String subtitle;
  const AppColorSchemePreset(this.key, this.label, this.subtitle);

  static AppColorSchemePreset fromKey(String? raw) {
    for (final v in values) {
      if (v.key == raw) return v;
    }
    return AppColorSchemePreset.tgClassic;
  }
}

enum WallpaperPreset {
  tgClassicDoodle('tg_classic_doodle', 'TG 经典暗纹', '官方日间淡绿 / 夜间深蓝'),
  emeraldPattern('emerald_pattern', '翠绿斜纹', '品牌纸飞机矢量纹理'),
  midnightAurora('midnight_aurora', '午夜极光', '深邃渐变光晕'),
  minimalDots('minimal_dots', '极简点阵', '清爽办公格点'),
  pureSolid('pure_solid', '纯净素色', '零干扰纯色画布'),
  customImage('custom_image', '自定义图片', '使用本地图片壁纸');

  final String key;
  final String label;
  final String subtitle;
  const WallpaperPreset(this.key, this.label, this.subtitle);

  static WallpaperPreset fromKey(String? raw) {
    for (final v in values) {
      if (v.key == raw) return v;
    }
    return WallpaperPreset.tgClassicDoodle;
  }
}

class PollOptionModel {
  final int index;
  final String text;
  final List<String> voterUids;
  final int? serverVoteCount;

  const PollOptionModel({
    required this.index,
    required this.text,
    this.voterUids = const [],
    this.serverVoteCount,
  });

  int get voteCount =>
      voterUids.length >= (serverVoteCount ?? 0)
          ? voterUids.length
          : (serverVoteCount ?? 0);

  PollOptionModel copyWith({List<String>? voterUids, int? serverVoteCount}) =>
      PollOptionModel(
        index: index,
        text: text,
        voterUids: voterUids ?? this.voterUids,
        serverVoteCount: serverVoteCount ?? this.serverVoteCount,
      );

  Map<String, dynamic> toJson() => {
        'index': index,
        'text': text,
        'voter_uids': voterUids,
        'vote_count': voteCount,
      };

  factory PollOptionModel.fromJson(Map<String, dynamic> j) => PollOptionModel(
        index: (j['index'] as int?) ?? 0,
        text: (j['text'] as String?) ?? '',
        voterUids: ((j['voter_uids'] as List?) ?? [])
            .map((e) => e.toString())
            .toList(),
        serverVoteCount: j['vote_count'] as int?,
      );
}

class PollModel {
  final String pollId;
  final String messageId;
  final String channelId;
  final int channelType;
  final String creatorUid;
  final String question;
  final bool allowMultiple;
  final bool isAnonymous;
  final bool isClosed;
  final int? serverTotalVoters;
  final List<PollOptionModel> options;

  const PollModel({
    required this.pollId,
    required this.messageId,
    required this.channelId,
    required this.channelType,
    required this.creatorUid,
    required this.question,
    this.allowMultiple = false,
    this.isAnonymous = false,
    this.isClosed = false,
    this.serverTotalVoters,
    required this.options,
  });

  int get totalVotes {
    var count = 0;
    for (final o in options) {
      count += o.voteCount;
    }
    return count;
  }

  int get uniqueVoterCount {
    final voters = <String>{};
    for (final o in options) {
      voters.addAll(o.voterUids);
    }
    final local = voters.length;
    final srv = serverTotalVoters ?? 0;
    return local >= srv ? local : srv;
  }

  Set<int> selectedIndicesBy(String uid) {
    final res = <int>{};
    for (final o in options) {
      if (o.voterUids.contains(uid)) res.add(o.index);
    }
    return res;
  }

  PollModel copyWith({
    bool? isClosed,
    int? serverTotalVoters,
    List<PollOptionModel>? options,
  }) =>
      PollModel(
        pollId: pollId,
        messageId: messageId,
        channelId: channelId,
        channelType: channelType,
        creatorUid: creatorUid,
        question: question,
        allowMultiple: allowMultiple,
        isAnonymous: isAnonymous,
        isClosed: isClosed ?? this.isClosed,
        serverTotalVoters: serverTotalVoters ?? this.serverTotalVoters,
        options: options ?? this.options,
      );

  Map<String, dynamic> toJson() => {
        'poll_id': pollId,
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
        'creator_uid': creatorUid,
        'question': question,
        'allow_multiple': allowMultiple,
        'is_anonymous': isAnonymous,
        'is_closed': isClosed,
        'total_voters': uniqueVoterCount,
        'options': options.map((o) => o.toJson()).toList(),
      };

  factory PollModel.fromJson(Map<String, dynamic> j) => PollModel(
        pollId: (j['poll_id'] as String?) ?? '',
        messageId: (j['message_id'] as String?) ?? '',
        channelId: (j['channel_id'] as String?) ?? '',
        channelType: (j['channel_type'] as int?) ?? ChannelTypes.group,
        creatorUid: (j['creator_uid'] as String?) ?? '',
        question: (j['question'] as String?) ?? '',
        allowMultiple: (j['allow_multiple'] as bool?) ?? false,
        isAnonymous: (j['is_anonymous'] as bool?) ?? false,
        isClosed: (j['is_closed'] as bool?) ?? false,
        serverTotalVoters: j['total_voters'] as int?,
        options: ((j['options'] as List?) ?? [])
            .map((e) => PollOptionModel.fromJson(e as Map<String, dynamic>))
            .toList(),
      );
}

class MergedForwardRecord {
  final String fromName;
  final String text;
  final int msgType;

  const MergedForwardRecord({
    required this.fromName,
    required this.text,
    this.msgType = MsgTypes.text,
  });

  Map<String, dynamic> toJson() => {
        'from_name': fromName,
        'text': text,
        'msg_type': msgType,
      };

  factory MergedForwardRecord.fromJson(Map<String, dynamic> j) =>
      MergedForwardRecord(
        fromName: (j['from_name'] as String?) ?? '',
        text: (j['text'] as String?) ?? '',
        msgType: (j['msg_type'] as int?) ?? MsgTypes.text,
      );
}

class ScheduledMessageItem {
  final String id;
  final String channelId;
  final int channelType;
  final String text;
  final int msgType;
  final DateTime sendAt;
  final String status; // pending, sent, cancelled, failed
  final String errorMessage;
  final DateTime createdAt;

  const ScheduledMessageItem({
    required this.id,
    required this.channelId,
    required this.channelType,
    required this.text,
    this.msgType = MsgTypes.text,
    required this.sendAt,
    this.status = 'pending',
    this.errorMessage = '',
    required this.createdAt,
  });

  String get channelKey => '$channelType:$channelId';

  ScheduledMessageItem copyWith({
    String? status,
    String? errorMessage,
  }) =>
      ScheduledMessageItem(
        id: id,
        channelId: channelId,
        channelType: channelType,
        text: text,
        msgType: msgType,
        sendAt: sendAt,
        status: status ?? this.status,
        errorMessage: errorMessage ?? this.errorMessage,
        createdAt: createdAt,
      );

  Map<String, Object?> toDbMap() => {
        'id': id,
        'channel_id': channelId,
        'channel_type': channelType,
        'text': text,
        'msg_type': msgType,
        'send_at': sendAt.millisecondsSinceEpoch,
        'status': status,
        'error_message': errorMessage,
        'created_at': createdAt.millisecondsSinceEpoch,
      };

  factory ScheduledMessageItem.fromDbMap(Map<String, Object?> m) =>
      ScheduledMessageItem(
        id: m['id'] as String,
        channelId: m['channel_id'] as String,
        channelType: m['channel_type'] as int,
        text: (m['text'] as String?) ?? '',
        msgType: (m['msg_type'] as int?) ?? MsgTypes.text,
        sendAt: DateTime.fromMillisecondsSinceEpoch((m['send_at'] as int?) ?? 0),
        status: (m['status'] as String?) ?? 'pending',
        errorMessage: (m['error_message'] as String?) ?? '',
        createdAt:
            DateTime.fromMillisecondsSinceEpoch((m['created_at'] as int?) ?? 0),
      );

  factory ScheduledMessageItem.fromServerJson(Map<String, dynamic> j) {
    var txt = '';
    var mt = MsgTypes.text;
    final rawPayload = (j['payload_json'] as String?) ?? '';
    if (rawPayload.isNotEmpty) {
      try {
        final p = jsonDecode(rawPayload) as Map<String, dynamic>;
        txt = (p['text'] as String?) ?? '';
        mt = (p['type'] as int?) ?? MsgTypes.text;
      } catch (_) {}
    }
    return ScheduledMessageItem(
      id: (j['id'] as String?) ?? '',
      channelId: (j['channel_id'] as String?) ?? '',
      channelType: (j['channel_type'] as int?) ?? ChannelTypes.person,
      text: txt,
      msgType: mt,
      sendAt: DateTime.tryParse((j['send_at'] as String?) ?? '')?.toLocal() ??
          DateTime.now(),
      status: (j['status'] as String?) ?? 'pending',
      errorMessage: (j['error_msg'] as String?) ?? '',
      createdAt:
          DateTime.tryParse((j['created_at'] as String?) ?? '')?.toLocal() ??
              DateTime.now(),
    );
  }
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
  // v2.2.0: domain-decoupled cluster identity + cached failover edges
  final String clusterId;
  final List<RouteEndpoint> backupEndpoints;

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
    this.clusterId = '',
    this.backupEndpoints = const [],
  });

  bool get isAdmin => role == 'super_admin' || role == 'admin';

  bool get canViewRecalledOriginal =>
      antiRecallPolicy == 'all_users' || isAdmin;

  bool get canBroadcast => broadcastPolicy == 'all_users' || isAdmin;

  AccountProfile copyWith({
    String? nickname,
    String? role,
    String? apiUrl,
    String? wsUrl,
    String? jwtToken,
    String? imToken,
    String? antiRecallPolicy,
    String? broadcastPolicy,
    String? registrationMode,
    String? clusterId,
    List<RouteEndpoint>? backupEndpoints,
  }) {
    return AccountProfile(
      accountId: accountId,
      uid: uid,
      username: username,
      nickname: nickname ?? this.nickname,
      role: role ?? this.role,
      apiUrl: apiUrl ?? this.apiUrl,
      wsUrl: wsUrl ?? this.wsUrl,
      jwtToken: jwtToken ?? this.jwtToken,
      imToken: imToken ?? this.imToken,
      isDemo: isDemo,
      antiRecallPolicy: antiRecallPolicy ?? this.antiRecallPolicy,
      broadcastPolicy: broadcastPolicy ?? this.broadcastPolicy,
      registrationMode: registrationMode ?? this.registrationMode,
      clusterId: clusterId ?? this.clusterId,
      backupEndpoints: backupEndpoints ?? this.backupEndpoints,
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
        'cluster_id': clusterId,
        'backup_endpoints': backupEndpoints.map((e) => e.toJson()).toList(),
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
        clusterId: (j['cluster_id'] as String?) ?? '',
        backupEndpoints: ((j['backup_endpoints'] as List?) ?? const [])
            .whereType<Map<String, dynamic>>()
            .map(RouteEndpoint.fromJson)
            .toList(),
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
  // v2.0.0 fields
  final String draftText;
  final bool isMuted;
  final bool isArchived;
  final bool hasUnreadMention;
  final String pinnedMessageId;
  final String pinnedPreview;
  final bool isSavedMessages;
  // v2.2.0 field
  final bool markedUnread;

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
    this.draftText = '',
    this.isMuted = false,
    this.isArchived = false,
    this.hasUnreadMention = false,
    this.pinnedMessageId = '',
    this.pinnedPreview = '',
    this.isSavedMessages = false,
    this.markedUnread = false,
  });

  String get channelKey => '$channelType:$channelId';
  bool get isGroup => channelType == ChannelTypes.group;
  bool get hasDraft => draftText.trim().isNotEmpty;
  bool get hasPinnedMessage => pinnedMessageId.isNotEmpty;

  ChatConversation copyWith({
    String? title,
    String? subtitle,
    String? lastMessage,
    DateTime? lastMessageAt,
    int? unreadCount,
    bool? isPinned,
    bool? hasRecalled,
    int? memberCount,
    String? draftText,
    bool? isMuted,
    bool? isArchived,
    bool? hasUnreadMention,
    String? pinnedMessageId,
    String? pinnedPreview,
    bool? isSavedMessages,
    bool? markedUnread,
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
      draftText: draftText ?? this.draftText,
      isMuted: isMuted ?? this.isMuted,
      isArchived: isArchived ?? this.isArchived,
      hasUnreadMention: hasUnreadMention ?? this.hasUnreadMention,
      pinnedMessageId: pinnedMessageId ?? this.pinnedMessageId,
      pinnedPreview: pinnedPreview ?? this.pinnedPreview,
      isSavedMessages: isSavedMessages ?? this.isSavedMessages,
      markedUnread: markedUnread ?? this.markedUnread,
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
        'draft_text': draftText,
        'is_muted': isMuted ? 1 : 0,
        'is_archived': isArchived ? 1 : 0,
        'has_unread_mention': hasUnreadMention ? 1 : 0,
        'pinned_message_id': pinnedMessageId,
        'pinned_preview': pinnedPreview,
        'is_saved_messages': isSavedMessages ? 1 : 0,
        'marked_unread': markedUnread ? 1 : 0,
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
        draftText: (m['draft_text'] as String?) ?? '',
        isMuted: ((m['is_muted'] as int?) ?? 0) == 1,
        isArchived: ((m['is_archived'] as int?) ?? 0) == 1,
        hasUnreadMention: ((m['has_unread_mention'] as int?) ?? 0) == 1,
        pinnedMessageId: (m['pinned_message_id'] as String?) ?? '',
        pinnedPreview: (m['pinned_preview'] as String?) ?? '',
        isSavedMessages: ((m['is_saved_messages'] as int?) ?? 0) == 1,
        markedUnread: ((m['marked_unread'] as int?) ?? 0) == 1,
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
  // v2.0.0 fields
  final Map<String, List<String>> reactions;
  final String forwardedFrom;
  final List<MergedForwardRecord> mergedRecords;
  final PollModel? pollData;
  // v2.2.0 fields (stored seamlessly in SQLite `extra_json`)
  final bool hasSpoiler;
  final bool isSilent;
  final String quotedSnippet;
  final Map<String, dynamic>? stickerMeta;
  final List<AlbumMediaItem> albumItems;
  final bool isPendingSend;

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
    this.reactions = const {},
    this.forwardedFrom = '',
    this.mergedRecords = const [],
    this.pollData,
    this.hasSpoiler = false,
    this.isSilent = false,
    this.quotedSnippet = '',
    this.stickerMeta,
    this.albumItems = const [],
    this.isPendingSend = false,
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
      case MsgTypes.poll:
        return '$prefix[投票] ${pollData?.question ?? text}';
      case MsgTypes.mergedForward:
        return '$prefix[聊天记录] ${text.isNotEmpty ? text : '合并转发 (${mergedRecords.length} 条)'}';
      case MsgTypes.sticker:
        final em = (stickerMeta?['emoji'] as String?) ?? '';
        return '$prefix[贴纸] ${em.isNotEmpty ? em : text}'.trim();
      case MsgTypes.album:
        final count = albumItems.length;
        return '$prefix[相册 · $count 张图片] ${text.isNotEmpty ? text : ''}'.trim();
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
    Map<String, List<String>>? reactions,
    String? forwardedFrom,
    List<MergedForwardRecord>? mergedRecords,
    PollModel? pollData,
    bool? hasSpoiler,
    bool? isSilent,
    String? quotedSnippet,
    Map<String, dynamic>? stickerMeta,
    List<AlbumMediaItem>? albumItems,
    bool? isPendingSend,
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
      reactions: reactions ?? this.reactions,
      forwardedFrom: forwardedFrom ?? this.forwardedFrom,
      mergedRecords: mergedRecords ?? this.mergedRecords,
      pollData: pollData ?? this.pollData,
      hasSpoiler: hasSpoiler ?? this.hasSpoiler,
      isSilent: isSilent ?? this.isSilent,
      quotedSnippet: quotedSnippet ?? this.quotedSnippet,
      stickerMeta: stickerMeta ?? this.stickerMeta,
      albumItems: albumItems ?? this.albumItems,
      isPendingSend: isPendingSend ?? this.isPendingSend,
    );
  }

  Map<String, dynamic> _buildExtraMap() {
    final map = <String, dynamic>{};
    if (hasSpoiler) map['has_spoiler'] = true;
    if (isSilent) map['is_silent'] = true;
    if (quotedSnippet.isNotEmpty) map['quoted_snippet'] = quotedSnippet;
    if (stickerMeta != null && stickerMeta!.isNotEmpty) {
      map['sticker_meta'] = stickerMeta;
    }
    if (albumItems.isNotEmpty) {
      map['album_items'] = albumItems.map((e) => e.toJson()).toList();
    }
    if (isPendingSend) map['is_pending_send'] = true;
    return map;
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
        'reactions_json': jsonEncode(reactions),
        'forwarded_from': forwardedFrom,
        'merged_records_json':
            jsonEncode(mergedRecords.map((r) => r.toJson()).toList()),
        'poll_json': pollData != null ? jsonEncode(pollData!.toJson()) : '',
        'extra_json': jsonEncode(_buildExtraMap()),
      };

  static Map<String, List<String>> parseReactionsMap(dynamic raw) {
    final result = <String, List<String>>{};
    if (raw is Map) {
      raw.forEach((key, value) {
        if (value is List) {
          final uids = value.map((e) => e.toString()).toList();
          if (uids.isNotEmpty) {
            result[key.toString()] = uids;
          }
        }
      });
    }
    return result;
  }

  factory ChatMessage.fromDbMap(Map<String, Object?> m) {
    List<String> hist = [];
    final rawHist = m['edit_history'] as String?;
    if (rawHist != null && rawHist.isNotEmpty) {
      try {
        hist = (jsonDecode(rawHist) as List).map((e) => e.toString()).toList();
      } catch (_) {}
    }

    Map<String, List<String>> reactions = {};
    final rawReact = m['reactions_json'] as String?;
    if (rawReact != null && rawReact.isNotEmpty && rawReact != '{}') {
      try {
        reactions = parseReactionsMap(jsonDecode(rawReact));
      } catch (_) {}
    }

    List<MergedForwardRecord> merged = [];
    final rawMerged = m['merged_records_json'] as String?;
    if (rawMerged != null && rawMerged.isNotEmpty && rawMerged != '[]') {
      try {
        merged = (jsonDecode(rawMerged) as List)
            .map((e) => MergedForwardRecord.fromJson(e as Map<String, dynamic>))
            .toList();
      } catch (_) {}
    }

    PollModel? poll;
    final rawPoll = m['poll_json'] as String?;
    if (rawPoll != null && rawPoll.isNotEmpty) {
      try {
        poll = PollModel.fromJson(jsonDecode(rawPoll) as Map<String, dynamic>);
      } catch (_) {}
    }

    bool hasSpoiler = false;
    bool isSilent = false;
    String quotedSnippet = '';
    Map<String, dynamic>? stickerMeta;
    List<AlbumMediaItem> albumItems = [];
    bool isPendingSend = false;

    final rawExtra = m['extra_json'] as String?;
    if (rawExtra != null && rawExtra.isNotEmpty && rawExtra != '{}') {
      try {
        final ex = jsonDecode(rawExtra) as Map<String, dynamic>;
        hasSpoiler = (ex['has_spoiler'] as bool?) ?? false;
        isSilent = (ex['is_silent'] as bool?) ?? false;
        quotedSnippet = (ex['quoted_snippet'] as String?) ?? '';
        if (ex['sticker_meta'] is Map) {
          stickerMeta = Map<String, dynamic>.from(ex['sticker_meta'] as Map);
        }
        if (ex['album_items'] is List) {
          albumItems = (ex['album_items'] as List)
              .whereType<Map<String, dynamic>>()
              .map(AlbumMediaItem.fromJson)
              .toList();
        }
        isPendingSend = (ex['is_pending_send'] as bool?) ?? false;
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
      reactions: reactions,
      forwardedFrom: (m['forwarded_from'] as String?) ?? '',
      mergedRecords: merged,
      pollData: poll,
      hasSpoiler: hasSpoiler,
      isSilent: isSilent,
      quotedSnippet: quotedSnippet,
      stickerMeta: stickerMeta,
      albumItems: albumItems,
      isPendingSend: isPendingSend,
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
    this.iconName = 'folder_custom',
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
        versionName: (j['version_name'] as String?) ?? '2.2.0',
        versionCode: (j['version_code'] as int?) ?? 4,
        downloadUrl: (j['download_url'] as String?) ?? '',
        sha256: (j['sha256'] as String?) ?? '',
        changelog: (j['changelog'] as String?) ?? '',
        forceUpdate: (j['force_update'] as bool?) ?? false,
      );
}

class RouteEndpoint {
  final String id;
  final String name;
  final String apiUrl;
  final String wsUrl;
  final int priority;
  final String region;
  final int lastLatencyMs;
  final bool healthy;

  const RouteEndpoint({
    required this.id,
    required this.name,
    required this.apiUrl,
    required this.wsUrl,
    this.priority = 10,
    this.region = '',
    this.lastLatencyMs = -1,
    this.healthy = true,
  });

  RouteEndpoint copyWith({
    String? name,
    String? apiUrl,
    String? wsUrl,
    int? priority,
    String? region,
    int? lastLatencyMs,
    bool? healthy,
  }) =>
      RouteEndpoint(
        id: id,
        name: name ?? this.name,
        apiUrl: apiUrl ?? this.apiUrl,
        wsUrl: wsUrl ?? this.wsUrl,
        priority: priority ?? this.priority,
        region: region ?? this.region,
        lastLatencyMs: lastLatencyMs ?? this.lastLatencyMs,
        healthy: healthy ?? this.healthy,
      );

  Map<String, dynamic> toJson() => {
        'id': id,
        'name': name,
        'api_url': apiUrl,
        'ws_url': wsUrl,
        'priority': priority,
        'region': region,
      };

  factory RouteEndpoint.fromJson(Map<String, dynamic> j) => RouteEndpoint(
        id: (j['id'] as String?) ?? (j['api_url'] as String? ?? 'ep'),
        name: (j['name'] as String?) ?? '线路节点',
        apiUrl: (j['api_url'] as String?) ?? '',
        wsUrl: (j['ws_url'] as String?) ?? '',
        priority: (j['priority'] as int?) ?? 10,
        region: (j['region'] as String?) ?? '',
      );
}

class StickerItem {
  final String id;
  final String packId;
  final String emoji;
  final String format; // 'tgs' | 'lottie_json' | 'webp' | 'png'
  final String assetPath;
  final String mediaUrl;
  final String localPath;
  final String fileName;
  final String label;

  const StickerItem({
    required this.id,
    required this.packId,
    required this.emoji,
    this.format = 'tgs',
    this.assetPath = '',
    this.mediaUrl = '',
    this.localPath = '',
    this.fileName = '',
    this.label = '',
  });

  Map<String, dynamic> toJson() => {
        'id': id,
        'pack_id': packId,
        'emoji': emoji,
        'format': format,
        'asset_path': assetPath,
        'media_url': mediaUrl,
        'local_path': localPath,
        'file_name': fileName,
        'label': label,
      };

  factory StickerItem.fromJson(Map<String, dynamic> j,
          {String fallbackPackId = ''}) =>
      StickerItem(
        id: (j['id'] as String?) ?? (j['sticker_id'] as String? ?? ''),
        packId: (j['pack_id'] as String?) ?? fallbackPackId,
        emoji: (j['emoji'] as String?) ?? '✨',
        format: (j['format'] as String?) ?? 'tgs',
        assetPath: (j['asset_path'] as String?) ?? '',
        mediaUrl: (j['media_url'] as String?) ?? '',
        localPath: (j['local_path'] as String?) ?? '',
        fileName: (j['file_name'] as String?) ?? '',
        label: (j['label'] as String?) ?? '',
      );
}

class StickerPack {
  final String packId;
  final String title;
  final String iconEmoji;
  final bool isBuiltIn;
  final bool isPublic;
  final List<StickerItem> items;

  const StickerPack({
    required this.packId,
    required this.title,
    this.iconEmoji = '✨',
    this.isBuiltIn = false,
    this.isPublic = true,
    required this.items,
  });

  Map<String, dynamic> toJson() => {
        'pack_id': packId,
        'title': title,
        'icon_emoji': iconEmoji,
        'is_built_in': isBuiltIn,
        'is_public': isPublic,
        'items': items.map((e) => e.toJson()).toList(),
      };

  factory StickerPack.fromJson(Map<String, dynamic> j) {
    final pid = (j['pack_id'] as String?) ?? '';
    return StickerPack(
      packId: pid,
      title: (j['title'] as String?) ?? '自定义贴纸包',
      iconEmoji: (j['icon_emoji'] as String?) ?? '🎨',
      isBuiltIn: (j['is_built_in'] as bool?) ?? false,
      isPublic: (j['is_public'] as bool?) ?? true,
      items: ((j['items'] as List?) ?? const [])
          .whereType<Map<String, dynamic>>()
          .map((e) => StickerItem.fromJson(e, fallbackPackId: pid))
          .toList(),
    );
  }
}

class AlbumMediaItem {
  final String mediaUrl;
  final String localPath;
  final String fileName;
  final int fileSize;
  final int width;
  final int height;
  final bool hasSpoiler;
  final bool isOriginal;

  const AlbumMediaItem({
    this.mediaUrl = '',
    this.localPath = '',
    this.fileName = '',
    this.fileSize = 0,
    this.width = 0,
    this.height = 0,
    this.hasSpoiler = false,
    this.isOriginal = false,
  });

  Map<String, dynamic> toJson() => {
        'media_url': mediaUrl,
        'local_path': localPath,
        'file_name': fileName,
        'file_size': fileSize,
        'width': width,
        'height': height,
        'has_spoiler': hasSpoiler,
        'is_original': isOriginal,
      };

  factory AlbumMediaItem.fromJson(Map<String, dynamic> j) => AlbumMediaItem(
        mediaUrl: (j['media_url'] as String?) ?? '',
        localPath: (j['local_path'] as String?) ?? '',
        fileName: (j['file_name'] as String?) ?? '',
        fileSize: (j['file_size'] as int?) ?? 0,
        width: (j['width'] as int?) ?? 0,
        height: (j['height'] as int?) ?? 0,
        hasSpoiler: (j['has_spoiler'] as bool?) ?? false,
        isOriginal: (j['is_original'] as bool?) ?? false,
      );
}

class OutboxMessage {
  final String messageId;
  final String channelId;
  final int channelType;
  final String payloadJson;
  final int retryCount;
  final String status; // 'pending' | 'delivered' | 'failed'
  final DateTime createdAt;

  const OutboxMessage({
    required this.messageId,
    required this.channelId,
    required this.channelType,
    required this.payloadJson,
    this.retryCount = 0,
    this.status = 'pending',
    required this.createdAt,
  });

  Map<String, Object?> toDbMap() => {
        'message_id': messageId,
        'channel_id': channelId,
        'channel_type': channelType,
        'payload_json': payloadJson,
        'retry_count': retryCount,
        'status': status,
        'created_at': createdAt.millisecondsSinceEpoch,
      };

  factory OutboxMessage.fromDbMap(Map<String, Object?> m) => OutboxMessage(
        messageId: m['message_id'] as String,
        channelId: m['channel_id'] as String,
        channelType: m['channel_type'] as int,
        payloadJson: (m['payload_json'] as String?) ?? '{}',
        retryCount: (m['retry_count'] as int?) ?? 0,
        status: (m['status'] as String?) ?? 'pending',
        createdAt:
            DateTime.fromMillisecondsSinceEpoch((m['created_at'] as int?) ?? 0),
      );
}
