import 'package:fadianbao/brand/brand_config.dart';
import 'package:fadianbao/core/accounts/account_manager.dart';
import 'package:fadianbao/core/models/models.dart';
import 'package:fadianbao/core/storage/account_database.dart';
import 'package:fadianbao/core/storage/app_lock_service.dart';
import 'package:fadianbao/main.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:shared_preferences/shared_preferences.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    AccountDatabase.ensureInitialized();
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

    // Export JSON/TXT/HTML retains recalled annotation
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

  testWidgets('Adaptive layout renders 3-column desktop shell on 1280x800 and mobile shell on 390x844',
      (tester) async {
    final manager = AccountManager();
    final lock = AppLockService();
    await tester.runAsync(() async {
      await manager.startLocalDemoWorkspace(useInMemoryDb: true);
    });

    // Desktop 1280x800
    tester.view.physicalSize = const Size(1280, 800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.resetPhysicalSize);

    await tester.pumpWidget(FaDianBaoApp(
      accountManager: manager,
      lockService: lock,
    ));
    await tester.pump(const Duration(milliseconds: 200));

    expect(find.byKey(const Key('desktop_workspace_shell')), findsOneWidget);
    expect(find.text('林默 · 主号'), findsWidgets);
    expect(find.text('陈安（VIP 客户）'), findsWidgets);

    // Switch to Mobile 390x844
    tester.view.physicalSize = const Size(390, 844);
    await tester.pumpWidget(FaDianBaoApp(
      accountManager: manager,
      lockService: lock,
    ));
    await tester.pump(const Duration(milliseconds: 200));

    expect(find.byKey(const Key('mobile_workspace_shell')), findsOneWidget);
    expect(find.textContaining(BrandConfig.appName), findsWidgets);

    await tester.pumpWidget(const SizedBox.shrink());
    await tester.runAsync(() async {
      for (final s in manager.sessions) {
        await s.db.close();
      }
    });
  });
}
