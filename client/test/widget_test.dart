import 'dart:convert';
import 'dart:io';

import 'package:fadianbao/brand/brand_config.dart';
import 'package:fadianbao/core/accounts/account_manager.dart';
import 'package:fadianbao/core/models/models.dart';
import 'package:fadianbao/core/storage/account_database.dart';
import 'package:fadianbao/core/storage/app_lock_service.dart';
import 'package:fadianbao/features/updater/update_service.dart';
import 'package:fadianbao/main.dart';
import 'package:fadianbao/theme/fdb_icons.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:path/path.dart' as p;
import 'package:shared_preferences/shared_preferences.dart';
import 'package:sqflite_common_ffi/sqflite_ffi.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    AccountDatabase.ensureInitialized();
  });

  test('SQLite v1 -> v2 schema migration preserves existing v1 records without data loss', () async {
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

      // 2. Reopen with v2 AccountDatabase (triggers onUpgrade 1 -> 2)
      final v2Db = AccountDatabase('legacy_acc');
      await v2Db.open(customPath: dbFile);

      final convs = await v2Db.listConversations();
      expect(convs.length, 1);
      expect(convs.first.title, 'v1 老用户会话');
      expect(convs.first.draftText, '');
      expect(convs.first.isArchived, isFalse);

      // Test writing v2 fields onto migrated v1 rows
      await v2Db.updateDraft('u_legacy', 1, '迁移后的新草稿');
      await v2Db.setPinnedMessage('u_legacy', 1, 'legacy_m1', 'v1 历史消息不能丢');
      final reactions = await v2Db.toggleLocalReaction('legacy_m1', 'u_me', '🔥');
      expect(reactions['🔥'], contains('u_me'));

      final migratedMsgs = await v2Db.listMessages('u_legacy', 1);
      expect(migratedMsgs.length, 1);
      expect(migratedMsgs.first.text, 'v1 历史消息不能丢');
      expect(migratedMsgs.first.reactions['🔥'], contains('u_me'));

      final migratedConvs = await v2Db.listConversations();
      expect(migratedConvs.first.draftText, '迁移后的新草稿');
      expect(migratedConvs.first.pinnedMessageId, 'legacy_m1');

      await v2Db.upsertScheduledMessage(ScheduledMessageItem(
        id: 'sch_mig_1',
        channelId: 'u_legacy',
        channelType: 1,
        text: '迁移后的定时消息',
        sendAt: DateTime.now().add(const Duration(hours: 1)),
        createdAt: DateTime.now(),
      ));
      final scheduled = await v2Db.listScheduledMessages(pendingOnly: true);
      expect(scheduled.length, 1);

      await v2Db.close();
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

    await tester.pumpWidget(const SizedBox.shrink());
    manager.dispose();
    await tester.runAsync(() async {
      for (final s in manager.sessions) {
        await s.db.close();
      }
    });
  });
}
