import 'dart:async';

import 'package:flutter/material.dart';

import 'brand/brand_config.dart';
import 'core/accounts/account_manager.dart';
import 'core/desktop/desktop_integration_service.dart';
import 'core/storage/account_database.dart';
import 'core/storage/app_lock_service.dart';
import 'features/auth/login_screen.dart';
import 'features/lock/pin_lock_screen.dart';
import 'features/shell/workspace_shell.dart';
import 'theme/fadianbao_theme.dart';

Future<void> main() async {
  WidgetsFlutterBinding.ensureInitialized();
  AccountDatabase.ensureInitialized();

  final accountManager = AccountManager();
  final lockService = AppLockService();
  final desktopService = DesktopIntegrationService();

  await Future.wait([
    accountManager.initialize(),
    lockService.load(),
  ]);

  // Wire Windows-native window bounds, system tray, and toast notifications.
  // Safely no-ops on Android / Linux / macOS or headless environments.
  accountManager.onMinimizeToTrayChanged = (enabled) {
    desktopService.minimizeToTrayOnClose = enabled;
  };
  accountManager.onUnreadChanged = desktopService.updateUnreadBadge;
  accountManager.onDesktopNotify = (title, body) {
    unawaited(desktopService.showIncomingNotification(
      title: title,
      body: body,
    ));
  };
  runApp(FaDianBaoApp(
    accountManager: accountManager,
    lockService: lockService,
  ));

  // Initialize Windows-native window bounds, system tray, and toast notifications
  // after first frame so the Win32 HWND is already created and visible.
  WidgetsBinding.instance.addPostFrameCallback((_) {
    unawaited(desktopService
        .initialize(
      minimizeToTray: accountManager.minimizeToTrayOnClose,
      onLock: () {
        if (lockService.isEnabled) {
          lockService.lockNow();
        }
      },
    )
        .then((_) {
      desktopService.updateUnreadBadge(accountManager.grandTotalUnread);
    }));
  });
}

class FaDianBaoApp extends StatefulWidget {
  final AccountManager accountManager;
  final AppLockService lockService;

  const FaDianBaoApp({
    super.key,
    required this.accountManager,
    required this.lockService,
  });

  @override
  State<FaDianBaoApp> createState() => _FaDianBaoAppState();
}

class _FaDianBaoAppState extends State<FaDianBaoApp> {
  Timer? _autoLockTimer;

  @override
  void initState() {
    super.initState();
    _autoLockTimer = Timer.periodic(
      const Duration(seconds: 30),
      (_) => widget.lockService.checkAutoLock(),
    );
  }

  @override
  void dispose() {
    _autoLockTimer?.cancel();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: Listenable.merge([widget.accountManager, widget.lockService]),
      builder: (context, _) {
        Widget home;
        if (widget.lockService.isLocked) {
          home = PinLockScreen(lockService: widget.lockService);
        } else if (!widget.accountManager.hasAccounts) {
          home = LoginScreen(accountManager: widget.accountManager);
        } else {
          home = WorkspaceShell(
            manager: widget.accountManager,
            lockService: widget.lockService,
          );
        }

        return Listener(
          behavior: HitTestBehavior.translucent,
          onPointerDown: (_) => widget.lockService.recordActivity(),
          child: MaterialApp(
            title: BrandConfig.appName,
            debugShowCheckedModeBanner: false,
            theme: FaDianBaoTheme.lightTheme(),
            darkTheme: FaDianBaoTheme.darkTheme(),
            themeMode: widget.accountManager.themeMode,
            home: home,
          ),
        );
      },
    );
  }
}
