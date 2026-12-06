import 'dart:convert';
import 'dart:io';

import 'package:cryptography/cryptography.dart';
import 'package:fadianbao/brand/brand_config.dart';
import 'package:fadianbao/core/accounts/account_manager.dart';
import 'package:fadianbao/core/models/models.dart';
import 'package:fadianbao/core/network/api_client.dart';
import 'package:fadianbao/core/network/endpoint_router.dart';
import 'package:fadianbao/core/storage/account_database.dart';
import 'package:fadianbao/core/storage/app_lock_service.dart';
import 'package:fadianbao/features/chat/image_compressor.dart';
import 'package:fadianbao/features/chat/tg_animations.dart';
import 'package:fadianbao/features/chat/tg_rich_text.dart';
import 'package:fadianbao/features/chat/tg_send_files_dialog.dart';
import 'package:fadianbao/features/stickers/sticker_registry.dart';
import 'package:fadianbao/features/updater/update_service.dart';
import 'package:fadianbao/main.dart';
import 'package:fadianbao/theme/fadianbao_theme.dart';
import 'package:fadianbao/theme/fdb_icons.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:image/image.dart' as img;
import 'package:path/path.dart' as p;
import 'package:shared_preferences/shared_preferences.dart';
import 'package:sqflite_common_ffi/sqflite_ffi.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    AccountDatabase.ensureInitialized();
  });

  test('SQLite v1 -> v3 schema migration preserves existing v1 records and enables outbox & custom stickers', () async {
    final tmpDir = await Directory.systemTemp.createTemp('fdb_mig_test_');
    final dbFile = p.join(tmpDir.path, 'legacy_v1.db');
    try {
      // 1. Create an authentic v1.0.0 schema database
      final rawV1 = await openDatabase(
        dbFile,
        version: 1,
        onCreate: (db, _) async {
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
              created_at INTEGER NOT NULL
            )
          ''');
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
        },
      );

      final nowMs = DateTime.now().millisecondsSinceEpoch;
      await rawV1.insert('conversations', {
        'channel_id': 'u_legacy',
        'channel_type': 1,
        'title': 'v1 老用户会话',
        'last_message': 'v1 历史消息不能丢',
        'last_message_at': nowMs,
      });
      await rawV1.insert('messages', {
        'message_id': 'legacy_m1',
        'channel_id': 'u_legacy',
        'channel_type': 1,
        'from_uid': 'u_legacy',
        'from_name': '老客户',
        'text': 'v1 历史消息不能丢',
        'created_at': nowMs,
      });
      await rawV1.close();

      // 2. Reopen with v3 AccountDatabase (triggers onUpgrade 1 -> 2 -> 3)
      final v3Db = AccountDatabase('legacy_acc');
      await v3Db.open(customPath: dbFile);

      final convs = await v3Db.listConversations();
      expect(convs.length, 1);
      expect(convs.first.title, 'v1 老用户会话');
      expect(convs.first.draftText, '');
      expect(convs.first.isArchived, isFalse);
      expect(convs.first.markedUnread, isFalse);

      // Test writing v2 + v3 fields onto migrated v1 rows
      await v3Db.updateDraft('u_legacy', 1, '迁移后的新草稿');
      await v3Db.setPinnedMessage('u_legacy', 1, 'legacy_m1', 'v1 历史消息不能丢');
      await v3Db.setMarkedUnread('u_legacy', 1, true);
      final reactions = await v3Db.toggleLocalReaction('legacy_m1', 'u_me', '🔥');
      expect(reactions['🔥'], contains('u_me'));

      final migratedMsgs = await v3Db.listMessages('u_legacy', 1);
      expect(migratedMsgs.length, 1);
      expect(migratedMsgs.first.text, 'v1 历史消息不能丢');
      expect(migratedMsgs.first.reactions['🔥'], contains('u_me'));

      final migratedConvs = await v3Db.listConversations();
      expect(migratedConvs.first.draftText, '迁移后的新草稿');
      expect(migratedConvs.first.pinnedMessageId, 'legacy_m1');
      expect(migratedConvs.first.markedUnread, isTrue);

      await v3Db.upsertScheduledMessage(ScheduledMessageItem(
        id: 'sch_mig_1',
        channelId: 'u_legacy',
        channelType: 1,
        text: '迁移后的定时消息',
        sendAt: DateTime.now().add(const Duration(hours: 1)),
        createdAt: DateTime.now(),
      ));
      final scheduled = await v3Db.listScheduledMessages(pendingOnly: true);
      expect(scheduled.length, 1);

      // Test v3 outbox_messages idempotent offline queue + delivery
      await v3Db.insertMessage(ChatMessage(
        messageId: 'outbox_m1',
        channelId: 'u_legacy',
        channelType: 1,
        fromUid: 'u_me',
        text: '断网补发测试',
        isPendingSend: true,
        isSilent: true,
        createdAt: DateTime.now(),
      ));
      await v3Db.enqueueOutbox(OutboxMessage(
        messageId: 'outbox_m1',
        channelId: 'u_legacy',
        channelType: 1,
        payloadJson: '{"text":"断网补发测试"}',
        createdAt: DateTime.now(),
      ));
      expect((await v3Db.listPendingOutbox()).length, 1);
      await v3Db.markOutboxDelivered('outbox_m1');
      expect(await v3Db.listPendingOutbox(), isEmpty);
      final afterDeliver = (await v3Db.listMessages('u_legacy', 1))
          .firstWhere((m) => m.messageId == 'outbox_m1');
      expect(afterDeliver.isPendingSend, isFalse);
      expect(afterDeliver.isSilent, isTrue);

      // Test v3 custom sticker packs table
      await v3Db.upsertCustomStickerPack(const StickerPack(
        packId: 'custom_local_1',
        title: '我的自定义贴纸',
        iconEmoji: '🎨',
        items: [
          StickerItem(
            id: 'cs_1',
            packId: 'custom_local_1',
            emoji: '🔥',
            format: 'tgs',
            localPath: '/tmp/custom.tgs',
          ),
        ],
      ));
      final packs = await v3Db.listCustomStickerPacks();
      expect(packs.length, 1);
      expect(packs.first.items.first.id, 'cs_1');

      await v3Db.close();
    } finally {
      if (await tmpDir.exists()) {
        await tmpDir.delete(recursive: true);
      }
    }
  });

  test('Anti-recall DB retains original text under all_users and redacts when disabled', () async {
    final db = AccountDatabase('test_acc_1');
    await db.open(customPath: ':memory:');

    final now = DateTime.now();
    await db.upsertConversation(ChatConversation(
      channelId: 'u_peer',
      channelType: ChannelTypes.person,
      title: '测试好友',
      lastMessageAt: now,
    ));
    await db.insertMessage(ChatMessage(
      messageId: 'm_keep',
      channelId: 'u_peer',
      channelType: ChannelTypes.person,
      fromUid: 'u_peer',
      fromName: '测试好友',
      text: '绝密合同报价 99800',
      createdAt: now,
    ));
    await db.insertMessage(ChatMessage(
      messageId: 'm_redact',
      channelId: 'u_peer',
      channelType: ChannelTypes.person,
      fromUid: 'u_peer',
      fromName: '测试好友',
      text: '应该被普通成员隐藏',
      createdAt: now,
    ));

    final kept = await db.applyRecallSignal(
      messageId: 'm_keep',
      recalledBy: 'u_peer',
      retainOriginal: true,
    );
    expect(kept, isNotNull);
    expect(kept!.isRecalled, isTrue);
    expect(kept.isRedacted, isFalse);
    expect(kept.text, equals('绝密合同报价 99800'));

    final redacted = await db.applyRecallSignal(
      messageId: 'm_redact',
      recalledBy: 'u_peer',
      retainOriginal: false,
    );
    expect(redacted!.isRecalled, isTrue);
    expect(redacted.isRedacted, isTrue);
    expect(redacted.text, isNot(contains('应该被普通成员隐藏')));

    final recalledList =
        await db.listMessages('u_peer', ChannelTypes.person, recalledOnly: true);
    expect(recalledList.length, 2);

    final txt = AccountDatabase.formatExport(
      conversationTitle: '测试好友',
      messages: [kept],
      format: 'txt',
    );
    expect(txt, contains('绝密合同报价 99800'));
    expect(txt, contains('已撤回'));

    final html = AccountDatabase.formatExport(
      conversationTitle: '测试好友',
      messages: [kept],
      format: 'html',
    );
    expect(html, contains('发电报'));
    expect(html, contains('绝密合同报价 99800'));

    await db.close();
  });

  test('v2.0.0 workflows: Saved Messages, Drafts, Pin, Reactions, Merged Forward, Polls, Scheduled, Shared Media & Wallpapers', () async {
    final manager = AccountManager();
    await manager.startLocalDemoWorkspace(useInMemoryDb: true);

    final session = manager.activeSession!;
    // Saved Messages auto-created & pinned
    final saved = session.conversations.firstWhere((c) => c.isSavedMessages);
    expect(saved.isPinned, isTrue);

    final targetConv = manager.selectedConversation!;
    // Draft persistence
    await manager.saveDraft(targetConv, '草稿内容测试');
    expect(manager.selectedConversation!.draftText, '草稿内容测试');

    // Pin & Unpin
    final firstMsg = manager.activeMessages.first;
    await manager.pinMessage(targetConv, firstMsg);
    expect(manager.selectedConversation!.pinnedMessageId, firstMsg.messageId);
    await manager.unpinMessage(targetConv);
    expect(manager.selectedConversation!.hasPinnedMessage, isFalse);

    // Reactions toggle
    await manager.toggleReaction(firstMsg, '🎉');
    final afterReact = manager.activeMessages
        .firstWhere((m) => m.messageId == firstMsg.messageId);
    expect(afterReact.reactions['🎉'], contains(session.profile.uid));

    // Merged Forward Card to Saved Messages
    await manager.forwardMessages(
      messages: manager.activeMessages.take(2).toList(),
      targets: [saved],
      hideSender: true,
      mergeCard: true,
      sourceTitle: targetConv.title,
    );
    final savedMsgs = await session.db.listMessages(saved.channelId, saved.channelType);
    final mergedCard = savedMsgs.last;
    expect(mergedCard.msgType, MsgTypes.mergedForward);
    expect(mergedCard.mergedRecords.length, 2);
    expect(mergedCard.mergedRecords.first.fromName, '匿名成员');

    // Group Poll create, vote, close
    final groupConv =
        session.conversations.firstWhere((c) => c.channelId == 'g_core_ops');
    await manager.selectConversation(groupConv);
    await manager.createPoll(
      conv: groupConv,
      question: '测试发布投票？',
      options: ['方案 A', '方案 B'],
      allowMultiple: false,
      isAnonymous: true,
    );
    final pollMsg = manager.activeMessages.last;
    expect(pollMsg.msgType, MsgTypes.poll);
    await manager.votePoll(pollMsg, [1]);
    final votedMsg = manager.activeMessages.last;
    expect(votedMsg.pollData!.options[1].voteCount, 1);
    await manager.closePoll(votedMsg);
    expect(manager.activeMessages.last.pollData!.isClosed, isTrue);

    // Scheduled Messages queue + cancel
    final sch = await manager.scheduleMessage(
      conv: groupConv,
      text: '明日上午同步报告',
      sendAt: DateTime.now().add(const Duration(hours: 2)),
    );
    expect(sch, isNotNull);
    expect(manager.pendingScheduledFor(groupConv).length, 1);
    await manager.cancelScheduledMessage(sch!.id);
    expect(manager.pendingScheduledFor(groupConv), isEmpty);

    // Shared Media queries (Links & Recalled on VIP client)
    final vipConv =
        session.conversations.firstWhere((c) => c.channelId == 'u_chenan');
    final linkMsgs = await manager.listSharedMedia(vipConv, 'links');
    expect(linkMsgs, isNotEmpty);
    final recalledMsgs = await manager.listSharedMedia(vipConv, 'recalled');
    expect(recalledMsgs, isNotEmpty);

    // Mute & Archive toggle
    await manager.toggleMuteConversation(vipConv);
    expect(
      session.conversations.firstWhere((c) => c.channelId == 'u_chenan').isMuted,
      isTrue,
    );

    // Color scheme, Wallpaper & Tray preference persistence (v2.1.0 defaults)
    expect(manager.colorSchemePreset, AppColorSchemePreset.tgClassic);
    expect(manager.wallpaperPreset, WallpaperPreset.tgClassicDoodle);
    await manager.setColorSchemePreset(AppColorSchemePreset.fdbEmerald);
    expect(manager.colorSchemePreset, AppColorSchemePreset.fdbEmerald);
    await manager.setWallpaper(WallpaperPreset.midnightAurora);
    expect(manager.wallpaperPreset, WallpaperPreset.midnightAurora);
    await manager.setMinimizeToTrayOnClose(false);
    expect(manager.minimizeToTrayOnClose, isFalse);

    // Verify all 85 FdbIconName definitions (incl. menu) resolve cleanly
    expect(FdbIconName.values.length, 85);
    expect(FdbIconName.folderCatalog.length, 12);

    manager.dispose();
    for (final s in manager.sessions) {
      await s.db.close();
    }
  });

  test('v2.1.0 Public GitHub Release auto-update manifest parsing, mirror acceleration & fallback check', () async {
    const rawGitHubUrl =
        'https://github.com/qianshou330-cyber/fadianbao-im/releases/download/v2.2.0/FaDianBao-Setup-2.2.0.exe';
    expect(
      UpdateService.applyMirror(rawGitHubUrl, 'https://ghfast.top'),
      equals('https://ghfast.top/$rawGitHubUrl'),
    );
    expect(
      UpdateService.applyMirror(rawGitHubUrl, 'https://ghfast.top/'),
      equals('https://ghfast.top/$rawGitHubUrl'),
    );
    // Already-mirrored URL is not double-prefixed
    expect(
      UpdateService.applyMirror('https://ghfast.top/$rawGitHubUrl', 'https://ghfast.top'),
      equals('https://ghfast.top/$rawGitHubUrl'),
    );
    // Private server URL is untouched by GitHub mirror
    expect(
      UpdateService.applyMirror('https://im.example.com/pkg.exe', 'https://ghfast.top'),
      equals('https://im.example.com/pkg.exe'),
    );

    final manifest = <String, dynamic>{
      'app_name': '发电报',
      'version_name': '2.2.0',
      'version_code': BrandConfig.versionCode + 1,
      'changelog': 'v2.2.0 测试更新说明',
      'windows': {
        'filename': 'FaDianBao-Setup-2.2.0.exe',
        'download_url': rawGitHubUrl,
        'sha256': 'deadbeef',
      },
      'android': {
        'filename': 'FaDianBao-Android-2.2.0.apk',
        'download_url':
            'https://github.com/qianshou330-cyber/fadianbao-im/releases/download/v2.2.0/FaDianBao-Android-2.2.0.apk',
        'sha256': 'cafebabe',
      },
    };

    final winRel = UpdateService.parsePublicManifestJson(
      manifest,
      platform: 'windows',
      mirrorPrefix: 'https://ghfast.top',
    );
    expect(winRel, isNotNull);
    expect(winRel!.versionName, '2.2.0');
    expect(winRel.versionCode, BrandConfig.versionCode + 1);
    expect(winRel.downloadUrl, startsWith('https://ghfast.top/https://github.com/'));
    expect(winRel.sha256, 'deadbeef');

    final mockClient = MockClient((req) async {
      if (req.url.toString() == BrandConfig.publicReleaseManifestUrl) {
        return http.Response(
          utf8.encode(jsonEncode(manifest)).map((b) => String.fromCharCode(b)).join(),
          200,
          headers: {'content-type': 'application/json; charset=utf-8'},
        );
      }
      return http.Response('not found', 404);
    });
    final checkRes = await UpdateService.checkForUpdates(
      '',
      isDemo: true,
      client: mockClient,
    );
    expect(checkRes.hasUpdate, isTrue);
    expect(checkRes.source, 'public_github');
    expect(checkRes.latest!.versionName, '2.2.0');
  });

  test('PIN lock hashes, verifies, and locks properly', () async {
    final lock = AppLockService();
    await lock.load();
    expect(lock.isEnabled, isFalse);

    await lock.setPin('2468');
    expect(lock.isEnabled, isTrue);
    expect(lock.isLocked, isFalse);

    lock.lockNow();
    expect(lock.isLocked, isTrue);
    expect(lock.verifyAndUnlock('1111'), isFalse);
    expect(lock.isLocked, isTrue);
    expect(lock.verifyAndUnlock('2468'), isTrue);
    expect(lock.isLocked, isFalse);
  });

  test('Broadcast template substitutes {nickname} and {昵称}', () {
    final rendered = AccountManager.renderBroadcastTemplate(
      '你好 {nickname}，欢迎使用发电报（{昵称}）！',
      '陈安',
    );
    expect(rendered, equals('你好 陈安，欢迎使用发电报（陈安）！'));
  });

  testWidgets('1:1 Telegram Desktop (1280x800) & Telegram Android (390x844) layout renders cleanly with 0 overflow',
      (tester) async {
    final manager = AccountManager();
    final lock = AppLockService();
    await tester.runAsync(() async {
      await manager.startLocalDemoWorkspace(useInMemoryDb: true);
    });

    // Desktop 1280x800 (TG Desktop: 72px folder rail + slide-out 274px drawer + conversation list + chat pane + 300px info drawer)
    tester.view.physicalSize = const Size(1280, 800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.resetPhysicalSize);

    await tester.pumpWidget(FaDianBaoApp(
      accountManager: manager,
      lockService: lock,
    ));
    await tester.pump(const Duration(milliseconds: 250));

    expect(find.byKey(const Key('desktop_workspace_shell')), findsOneWidget);
    expect(find.byKey(const Key('tg_folder_rail')), findsOneWidget);
    expect(find.byKey(const Key('tg_compose_bar')), findsOneWidget);
    expect(find.text('陈安（VIP 客户）'), findsWidgets);
    expect(find.textContaining('已归档会话'), findsOneWidget);
    expect(find.text('置顶消息'), findsOneWidget);

    // Verify 274px TG slide-out Main Menu Drawer starts offscreen (-280px)
    final drawerFinder = find.byKey(const Key('tg_desktop_main_drawer'));
    expect(drawerFinder, findsOneWidget);
    expect(tester.getTopLeft(drawerFinder).dx, equals(-280.0));

    // Open left 274px TG slide-out Main Menu Drawer via ☰ hamburger button
    await tester.tap(find.byKey(const Key('tg_hamburger_btn')));
    await tester.pumpAndSettle();
    expect(tester.getTopLeft(drawerFinder).dx, equals(0.0));
    expect(find.text('林默 · 主号'), findsWidgets);

    // Close slide-out drawer by tapping backdrop scrim on right side
    await tester.tapAt(const Offset(900, 400));
    await tester.pumpAndSettle();
    expect(tester.getTopLeft(drawerFinder).dx, equals(-280.0));

    // Open right 300px Info & 5-Tab Shared Media Drawer
    await tester.tap(find.byKey(const Key('toggle_info_drawer_btn')));
    await tester.pump(const Duration(milliseconds: 250));
    expect(find.byKey(const Key('desktop_info_media_drawer')), findsOneWidget);
    expect(find.text('会话资料与媒体'), findsOneWidget);

    // Close right drawer so chat pane has full width, then open 345px floating Emoji & .tgs Sticker Panel
    await tester.tap(find.byKey(const Key('toggle_info_drawer_btn')));
    await tester.pump(const Duration(milliseconds: 250));
    await tester.tap(find.byKey(const Key('tg_emoji_sticker_btn')));
    await tester.pump(const Duration(milliseconds: 260));
    expect(find.byKey(const Key('tg_emoji_sticker_panel')), findsOneWidget);

    // Send a 60fps .tgs animated sticker and verify bubbleless sticker renders cleanly
    await tester.tap(find.byKey(const Key('sticker_tile_tg_greeting')));
    await tester.runAsync(() => Future<void>.delayed(const Duration(milliseconds: 120)));
    await tester.pump(const Duration(milliseconds: 300));
    expect(find.byKey(const Key('tg_emoji_sticker_panel')), findsNothing);
    expect(
      manager.activeMessages.any((m) => m.msgType == MsgTypes.sticker),
      isTrue,
    );

    // Mark a read conversation (unreadCount == 0) as unread and verify solid TG blue dot appears
    final readConv = manager.activeSession!.conversations
        .firstWhere((c) => !c.isArchived && c.unreadCount == 0);
    await tester.runAsync(() async {
      await manager.toggleMarkConversationUnread(readConv);
    });
    await tester.pump(const Duration(milliseconds: 120));
    expect(
      find.byKey(Key('marked_unread_dot_${readConv.channelKey}')),
      findsOneWidget,
    );

    // Switch to Mobile 390x844 (TG Android: solid AppBar + folder TabBar + circular Compose FAB)
    tester.view.physicalSize = const Size(390, 844);
    await tester.pumpWidget(FaDianBaoApp(
      accountManager: manager,
      lockService: lock,
    ));
    await tester.pump(const Duration(milliseconds: 250));

    expect(find.byKey(const Key('mobile_workspace_shell')), findsOneWidget);
    expect(find.byKey(const Key('tg_mobile_compose_fab')), findsOneWidget);
    expect(find.textContaining(BrandConfig.appName), findsWidgets);

    TgAnimatedToast.dismiss();
    await tester.pumpWidget(const SizedBox.shrink());
    manager.dispose();
    await tester.runAsync(() async {
      for (final s in manager.sessions) {
        await s.db.close();
      }
    });
  });

  test('v2.2.0 Anti-DDoS EndpointRouter: Ed25519 sign/verify, tamper/rollback rejection, DoH TXT, ApiClient failover & cluster-bound accountId', () async {
    final algo = Ed25519();
    final keyPair = await algo.newKeyPair();
    final pubKey = await keyPair.extractPublicKey();
    final pubKeyB64 = base64Encode(pubKey.bytes);
    final wrongKeyPair = await algo.newKeyPair();
    final wrongPubB64 = base64Encode((await wrongKeyPair.extractPublicKey()).bytes);

    final validPayload = <String, dynamic>{
      'cluster_id': 'fdb-cluster-prod-01',
      'revision': 12,
      'expires_at': DateTime.now().toUtc().add(const Duration(days: 7)).toIso8601String(),
      'endpoints': [
        {
          'id': 'edge-1',
          'name': '主线 CF Tunnel',
          'api_url': 'https://edge1.fadianbao.test',
          'ws_url': 'wss://edge1.fadianbao.test/ws',
          'priority': 1,
        },
        {
          'id': 'edge-2',
          'name': '备用香港边缘',
          'api_url': 'https://edge2.fadianbao.test',
          'ws_url': 'wss://edge2.fadianbao.test/ws',
          'priority': 2,
        },
      ],
    };

    final signed = await EndpointRouter.signManifestForTest(
      payload: validPayload,
      keyPair: keyPair,
    );

    // 1. Valid Ed25519 manifest passes verification
    final verified = await EndpointRouter.verifySignedManifest(
      signed,
      publicKeyB64: pubKeyB64,
      minRevision: 10,
    );
    expect(verified, isNotNull);
    expect(verified!.clusterId, 'fdb-cluster-prod-01');
    expect(verified.revision, 12);
    expect(verified.endpoints.length, 2);

    // 2. Anti-rollback rejects older revision (< minRevision)
    final rolledBack = await EndpointRouter.verifySignedManifest(
      signed,
      publicKeyB64: pubKeyB64,
      minRevision: 13,
    );
    expect(rolledBack, isNull);

    // 3. Wrong public key rejected
    final wrongKeyRes = await EndpointRouter.verifySignedManifest(
      signed,
      publicKeyB64: wrongPubB64,
    );
    expect(wrongKeyRes, isNull);

    // 4. Tampered payload_b64 rejected
    final tampered = Map<String, dynamic>.from(signed);
    final evilBytes = utf8.encode(jsonEncode({...validPayload, 'revision': 99}));
    tampered['payload_b64'] = base64Encode(evilBytes);
    expect(
      await EndpointRouter.verifySignedManifest(tampered, publicKeyB64: pubKeyB64),
      isNull,
    );

    // 5. Expired manifest rejected
    final expiredSigned = await EndpointRouter.signManifestForTest(
      payload: {
        ...validPayload,
        'expires_at': DateTime.now().toUtc().subtract(const Duration(minutes: 5)).toIso8601String(),
      },
      keyPair: keyPair,
    );
    expect(
      await EndpointRouter.verifySignedManifest(expiredSigned, publicKeyB64: pubKeyB64),
      isNull,
    );

    // 6. DoH TXT record parsing (Cloudflare / AliDNS format)
    final dohValues = EndpointRouter.extractTxtValuesFromDohJson({
      'Answer': [
        {'type': 16, 'data': '"fdb-url:https://beacon.example.com/routes.json"'},
        {'type': 1, 'data': '1.2.3.4'},
      ],
    });
    expect(dohValues, equals(['fdb-url:https://beacon.example.com/routes.json']));

    // 7. ApiClient automatic transparent 503 failover from edge-1 to edge-2
    final hitUrls = <String>[];
    final mockHttp = MockClient((req) async {
      hitUrls.add(req.url.toString());
      if (req.url.host == 'edge1.fadianbao.test') {
        return http.Response('{"error":"under attack"}', 503);
      }
      if (req.url.host == 'edge2.fadianbao.test') {
        if (req.url.path == '/api/v1/health') {
          return http.Response('{"status":"ok","cluster_id":"fdb-cluster-prod-01"}', 200);
        }
        return http.Response('{"status":"ok","cluster_id":"fdb-cluster-prod-01"}', 200);
      }
      return http.Response('not found', 404);
    });
    final router = EndpointRouter(
      initialEndpoints: verified.endpoints,
      publicKeyB64: pubKeyB64,
      client: mockHttp,
    );
    final api = ApiClient(
      'https://edge1.fadianbao.test',
      client: mockHttp,
      router: router,
    );
    final health = await api.checkHealth();
    expect(health['cluster_id'], 'fdb-cluster-prod-01');
    expect(router.activeEndpoint?.id, 'edge-2');
    expect(hitUrls.any((u) => u.contains('edge1.fadianbao.test')), isTrue);
    expect(hitUrls.any((u) => u.contains('edge2.fadianbao.test')), isTrue);

    // 8. Domain-decoupled stableAccountId remains identical across backup domains!
    final accOnPrimary = AccountManager.stableAccountId(
      uid: 'u_vip_001',
      clusterId: 'fdb-cluster-prod-01',
      fallbackApiUrl: 'https://primary-blocked.example.com',
    );
    final accOnBackup = AccountManager.stableAccountId(
      uid: 'u_vip_001',
      clusterId: 'fdb-cluster-prod-01',
      fallbackApiUrl: 'https://new-domain-edge.backup.net',
    );
    expect(accOnPrimary, equals(accOnBackup));
  });

  test('v2.2.0 ImageCompressor (0-loss Original vs 1280/2560 JPEG) & TgRichText parsing/shortcuts', () async {
    final tmpDir = await Directory.systemTemp.createTemp('fdb_img_test_');
    try {
      // Synthesize a real 2000x1200 PNG image
      final sourceImage = img.Image(width: 2000, height: 1200);
      img.fill(sourceImage, color: img.ColorRgb8(64, 167, 227));
      final pngBytes = img.encodePng(sourceImage);
      final srcFile = File(p.join(tmpDir.path, 'contract_scan.png'));
      await srcFile.writeAsBytes(pngBytes, flush: true);

      // 1. Original 0-loss mode keeps exact file & exact bytes
      final orig = await ImageCompressor.prepareFile(
        srcFile,
        quality: SendImageQuality.originalFile,
        tempDirOverride: tmpDir,
      );
      expect(orig.isOriginal, isTrue);
      expect(orig.file.path, srcFile.path);
      expect(orig.finalBytes, orig.originalBytes);
      expect(orig.width, 2000);
      expect(orig.height, 1200);

      // 2. Standard 1280px mode resizes longest side to 1280 & encodes JPEG
      final std = await ImageCompressor.prepareFile(
        srcFile,
        quality: SendImageQuality.standard1280,
        tempDirOverride: tmpDir,
      );
      expect(std.isOriginal, isFalse);
      expect(std.width, 1280);
      expect(std.height, 768);
      expect(std.fileName, endsWith('_compressed.jpg'));
      expect(await std.file.exists(), isTrue);

      // 3. HD 2560px mode preserves 2000x1200 (< 2560) and encodes JPEG
      final hd = await ImageCompressor.prepareFile(
        srcFile,
        quality: SendImageQuality.hd2560,
        tempDirOverride: tmpDir,
      );
      expect(hd.isOriginal, isFalse);
      expect(hd.width, 2000);
      expect(hd.height, 1200);

      // 4. TgRichText block parsing & markdown shortcut wrapping
      final blocks = TgRichText.parseBlocks(
        '请检查 **配置**：\n```go\nfmt.Println("ok")\n```\n完成后通知 @管理员',
      );
      expect(blocks.length, 3);
      expect(blocks[0].isCodeBlock, isFalse);
      expect(blocks[1].isCodeBlock, isTrue);
      expect(blocks[1].language, 'go');
      expect(blocks[1].content, contains('fmt.Println'));
      expect(blocks[2].content, contains('@管理员'));

      final ctrl = TextEditingController(text: 'hello world');
      ctrl.selection = const TextSelection(baseOffset: 6, extentOffset: 11);
      TgRichText.wrapSelection(ctrl, '**', '**');
      expect(ctrl.text, 'hello **world**');
      ctrl.dispose();
    } finally {
      if (await tmpDir.exists()) {
        await tmpDir.delete(recursive: true);
      }
    }
  });

  test('v2.2.0 AccountManager workflows: 30 .tgs stickers, grouped album + spoiler, original file batch, global search & preferences', () async {
    final tmpDir = await Directory.systemTemp.createTemp('fdb_batch_test_');
    final manager = AccountManager();
    try {
      await manager.startLocalDemoWorkspace(useInMemoryDb: true);
      final conv = manager.selectedConversation!;

      // Verify all 30 isolated .tgs assets are registered (20 pack stickers + 10 toast/effect .tgs)
      final packStickerCount = StickerRegistry.builtInPacks
          .fold<int>(0, (s, p) => s + p.items.length);
      expect(packStickerCount, 20);
      expect(StickerRegistry.greetingTgs, contains('assets/stickers/tg_placeholder/'));

      // Send a .tgs sticker & favorite it
      final st = StickerRegistry.dailyPack.items.first;
      await manager.sendSticker(conv: conv, sticker: st);
      expect(manager.recentStickerIds.first, st.id);
      await manager.toggleFavoriteSticker(st);
      expect(manager.favoriteStickerIds, contains(st.id));

      // Create 2 real test PNGs and send as Grouped Album with Spoiler
      final img1 = File(p.join(tmpDir.path, 'pic1.png'));
      final img2 = File(p.join(tmpDir.path, 'pic2.png'));
      final tinyPng = img.encodePng(img.Image(width: 64, height: 64));
      await img1.writeAsBytes(tinyPng);
      await img2.writeAsBytes(tinyPng);

      await manager.sendMediaBatch(
        conv: conv,
        result: SendFilesResult(
          entries: [
            SendFilesEntry(file: img1, fileName: 'pic1.png', fileSize: tinyPng.length, isImage: true, hasSpoiler: true),
            SendFilesEntry(file: img2, fileName: 'pic2.png', fileSize: tinyPng.length, isImage: true, hasSpoiler: true),
          ],
          quality: SendImageQuality.standard1280,
          groupAsAlbum: true,
          spoilerAll: true,
          isSilent: false,
          scheduleAfter: false,
          caption: '测试相册防剧透',
        ),
      );
      final albumMsg = manager.activeMessages.last;
      expect(albumMsg.msgType, MsgTypes.album);
      expect(albumMsg.albumItems.length, 2);
      expect(albumMsg.hasSpoiler, isTrue);
      expect(albumMsg.text, '测试相册防剧透');
      expect(manager.preferredImageQuality, SendImageQuality.standard1280);

      // Send as 0-loss Original Files (MsgTypes.file)
      await manager.sendMediaBatch(
        conv: conv,
        result: SendFilesResult(
          entries: [
            SendFilesEntry(file: img1, fileName: 'pic1.png', fileSize: tinyPng.length, isImage: true),
          ],
          quality: SendImageQuality.originalFile,
          groupAsAlbum: false,
          spoilerAll: false,
          isSilent: true,
          scheduleAfter: false,
          caption: '',
        ),
      );
      final origMsg = manager.activeMessages.last;
      expect(origMsg.msgType, MsgTypes.file);
      expect(origMsg.isSilent, isTrue);
      expect(origMsg.fileSize, tinyPng.length);
      expect(manager.preferredImageQuality, SendImageQuality.originalFile);

      // Global cross-conversation search
      final hits = await manager.searchGlobalMessages('测试相册防剧透');
      expect(hits.any((m) => m.messageId == albumMsg.messageId), isTrue);

      // Desktop habits & animation preference toggles
      await manager.setDoubleClickAction(DoubleClickBubbleAction.reactHeart);
      expect(manager.doubleClickAction, DoubleClickBubbleAction.reactHeart);
      await manager.setSendWithCtrlEnter(true);
      expect(manager.sendWithCtrlEnter, isTrue);
      await manager.setAnimationsEnabled(false);
      expect(manager.animationsEnabled, isFalse);
      await manager.setLoopAnimatedStickers(false);
      expect(manager.loopAnimatedStickers, isFalse);
    } finally {
      manager.dispose();
      for (final s in manager.sessions) {
        await s.db.close();
      }
      if (await tmpDir.exists()) {
        await tmpDir.delete(recursive: true);
      }
    }
  });

  testWidgets('v2.2.0 TgSendFilesDialog allows switching Compressed <-> Original 0-loss, Spoiler & Caption cleanly',
      (tester) async {
    final tmpDir = Directory.systemTemp.createTempSync('fdb_dialog_test_');
    final f1 = File(p.join(tmpDir.path, 'design_a.png'));
    final f2 = File(p.join(tmpDir.path, 'design_b.png'));
    final rawPng = img.encodePng(img.Image(width: 80, height: 60));
    f1.writeAsBytesSync(rawPng);
    f2.writeAsBytesSync(rawPng);

    SendFilesResult? dialogResult;
    tester.view.physicalSize = const Size(1280, 800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(() {
      tester.view.resetPhysicalSize();
      if (tmpDir.existsSync()) {
        tmpDir.deleteSync(recursive: true);
      }
    });

    await tester.pumpWidget(
      MaterialApp(
        theme: FaDianBaoTheme.lightTheme(),
        home: Scaffold(
          body: Builder(
            builder: (ctx) => Center(
              child: ElevatedButton(
                onPressed: () async {
                  dialogResult = await TgSendFilesDialog.show(
                    ctx,
                    files: [f1, f2],
                    targetTitle: '陈安（VIP 客户）',
                    initialQuality: SendImageQuality.standard1280,
                  );
                },
                child: const Text('OPEN_SEND_BOX'),
              ),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('OPEN_SEND_BOX'));
    await tester.pumpAndSettle();

    expect(find.byKey(const Key('tg_send_files_dialog')), findsOneWidget);
    // Switch to 0-loss Original File mode
    await tester.tap(find.byKey(const Key('quality_original_file')));
    await tester.pumpAndSettle();

    // Enter caption and confirm send
    await tester.enterText(find.byType(TextField), '高清原图直发');
    await tester.tap(find.byKey(const Key('send_files_confirm_btn')));
    await tester.pumpAndSettle();

    expect(dialogResult, isNotNull);
    expect(dialogResult!.entries.length, 2);
    expect(dialogResult!.quality, SendImageQuality.originalFile);
    expect(dialogResult!.caption, '高清原图直发');
  });
}
