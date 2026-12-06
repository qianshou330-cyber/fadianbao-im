import 'dart:async';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:local_notifier/local_notifier.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:tray_manager/tray_manager.dart';
import 'package:window_manager/window_manager.dart';

import '../../brand/brand_config.dart';

/// Native Windows desktop integration:
/// - Window bounds persistence + minimum size
/// - Close button -> minimize to 「发电报」 system tray (configurable)
/// - System tray icon with unread tooltip & right-click context menu
/// - Native Windows Toast notifications for incoming messages
///
/// Strictly guarded so non-Windows platforms and headless CI/unit tests
/// safely no-op without throwing.
class DesktopIntegrationService {
  static const _kWinBoundsX = 'fdb_win_bounds_x';
  static const _kWinBoundsY = 'fdb_win_bounds_y';
  static const _kWinBoundsW = 'fdb_win_bounds_w';
  static const _kWinBoundsH = 'fdb_win_bounds_h';

  Window? _window;
  TrayIcon? _trayIcon;
  Menu? _trayMenu;
  MenuItemId? _itemOpenId;
  MenuItemId? _itemLockId;
  MenuItemId? _itemQuitId;
  ListenerId? _windowListenerId;
  ListenerId? _trayListenerId;
  ListenerId? _menuListenerId;

  bool _initialized = false;
  bool _notifierReady = false;
  bool _isFocused = true;
  bool _isQuitting = false;
  bool minimizeToTrayOnClose = true;
  Timer? _saveBoundsTimer;

  VoidCallback? onLockRequested;
  VoidCallback? onQuitRequested;

  bool get isSupported => !kIsWeb && Platform.isWindows;
  bool get isWindowFocused => _isFocused;

  Future<void> initialize({
    required bool minimizeToTray,
    VoidCallback? onLock,
    VoidCallback? onQuit,
  }) async {
    minimizeToTrayOnClose = minimizeToTray;
    onLockRequested = onLock;
    onQuitRequested = onQuit;
    if (!isSupported || _initialized) return;
    _initialized = true;

    try {
      await _setupWindow();
    } catch (e) {
      debugPrint('DesktopIntegration window setup skipped: $e');
    }

    try {
      await _setupTray();
    } catch (e) {
      debugPrint('DesktopIntegration tray setup skipped: $e');
    }

    try {
      await localNotifier.setup(
        appName: BrandConfig.appName,
        shortcutPolicy: ShortcutPolicy.requireCreate,
      );
      _notifierReady = true;
    } catch (e) {
      debugPrint('DesktopIntegration notifier setup skipped: $e');
    }
  }

  Future<void> _setupWindow() async {
    final win = WindowManager.instance.getCurrent();
    if (win == null) return;
    _window = win;

    try {
      win.minimumSize = const Size(920, 620).toNative();
    } catch (_) {}

    // Restore persisted window geometry if valid
    final prefs = await SharedPreferences.getInstance();
    final x = prefs.getDouble(_kWinBoundsX);
    final y = prefs.getDouble(_kWinBoundsY);
    final w = prefs.getDouble(_kWinBoundsW);
    final h = prefs.getDouble(_kWinBoundsH);
    if (x != null &&
        y != null &&
        w != null &&
        h != null &&
        w >= 920 &&
        h >= 620 &&
        w <= 4000 &&
        h <= 2600 &&
        x >= -200 &&
        y >= -100) {
      try {
        win.bounds = Rect.fromLTWH(x, y, w, h).toNative();
      } catch (_) {}
    }

    _windowListenerId = win.addListener((WindowEvent event) {
      if (event is WindowFocusedEvent) {
        _isFocused = true;
      } else if (event is WindowBlurredEvent) {
        _isFocused = false;
      } else if (event is WindowMovedEvent || event is WindowResizedEvent) {
        _scheduleSaveBounds();
      } else if (event is WindowCloseRequestedEvent) {
        if (minimizeToTrayOnClose && !_isQuitting && _trayIcon != null) {
          event.request.cancel();
          try {
            win.hide();
          } catch (_) {}
        }
      }
    });
  }

  Future<void> _setupTray() async {
    final tray = TrayIcon.create();
    if (tray == null) return;
    _trayIcon = tray;

    final iconImg = ImageAsset.fromAsset(BrandConfig.logoAsset);
    if (iconImg != null) {
      tray.icon = iconImg;
    }
    tray.setTooltip(BrandConfig.appName);

    final menu = Menu.create();
    if (menu != null) {
      final openItem =
          MenuItem.createWithLabelAndType('打开 ${BrandConfig.appName}', MenuItemType.normal);
      final lockItem =
          MenuItem.createWithLabelAndType('立即锁定工作区', MenuItemType.normal);
      final quitItem =
          MenuItem.createWithLabelAndType('彻底退出 ${BrandConfig.appName}', MenuItemType.normal);

      if (openItem != null) {
        _itemOpenId = openItem.id;
        menu.addItem(openItem);
      }
      if (lockItem != null) {
        _itemLockId = lockItem.id;
        menu.addItem(lockItem);
      }
      menu.addSeparator();
      if (quitItem != null) {
        _itemQuitId = quitItem.id;
        menu.addItem(quitItem);
      }

      _menuListenerId = menu.addListener((MenuEvent event) {
        if (event is MenuItemClickedEvent) {
          if (event.itemId == _itemOpenId) {
            showAndFocus();
          } else if (event.itemId == _itemLockId) {
            showAndFocus();
            onLockRequested?.call();
          } else if (event.itemId == _itemQuitId) {
            quitApplication();
          }
        }
      });

      _trayMenu = menu;
      tray.setContextMenu(menu);
      tray.setContextMenuTrigger(ContextMenuTrigger.rightClicked);
    }

    _trayListenerId = tray.addListener((TrayIconEvent event) {
      if (event is TrayIconClickedEvent || event is TrayIconDoubleClickedEvent) {
        showAndFocus();
      }
    });

    tray.setVisible(true);
  }

  void _scheduleSaveBounds() {
    _saveBoundsTimer?.cancel();
    _saveBoundsTimer = Timer(const Duration(milliseconds: 500), () async {
      final win = _window;
      if (win == null) return;
      try {
        if (win.isMinimized || win.isMaximized) return;
        final rect = win.bounds.toRect();
        if (rect.width < 920 || rect.height < 620) return;
        final prefs = await SharedPreferences.getInstance();
        await prefs.setDouble(_kWinBoundsX, rect.left);
        await prefs.setDouble(_kWinBoundsY, rect.top);
        await prefs.setDouble(_kWinBoundsW, rect.width);
        await prefs.setDouble(_kWinBoundsH, rect.height);
      } catch (_) {}
    });
  }

  void updateUnreadBadge(int unreadCount) {
    if (!isSupported || _trayIcon == null) return;
    try {
      final tip = unreadCount > 0
          ? '${BrandConfig.appName} · $unreadCount 条未读消息'
          : BrandConfig.appName;
      _trayIcon?.setTooltip(tip);
    } catch (_) {}
  }

  void showAndFocus() {
    if (!isSupported) return;
    try {
      final win = _window ?? WindowManager.instance.getCurrent();
      if (win == null) return;
      if (win.isMinimized) {
        win.restore();
      }
      win.show();
      win.focus();
      _isFocused = true;
    } catch (_) {}
  }

  Future<void> showIncomingNotification({
    required String title,
    required String body,
  }) async {
    if (!isSupported || !_notifierReady) return;
    // Avoid spamming toast when window is actively focused & visible
    try {
      final visible = _window?.isVisible ?? true;
      if (_isFocused && visible) return;
    } catch (_) {}

    try {
      final n = LocalNotification(
        title: title,
        body: body,
      );
      n.onClick = showAndFocus;
      await n.show();
    } catch (_) {}
  }

  void quitApplication() {
    _isQuitting = true;
    onQuitRequested?.call();
    dispose();
    if (isSupported) {
      try {
        _window?.close();
      } catch (_) {}
      exit(0);
    }
  }

  void dispose() {
    _saveBoundsTimer?.cancel();
    try {
      if (_windowListenerId != null) {
        _window?.removeListener(_windowListenerId!);
      }
    } catch (_) {}
    try {
      if (_trayListenerId != null) {
        _trayIcon?.removeListener(_trayListenerId!);
      }
    } catch (_) {}
    try {
      if (_menuListenerId != null) {
        _trayMenu?.removeListener(_menuListenerId!);
      }
    } catch (_) {}
    try {
      _trayIcon?.setVisible(false);
      _trayIcon?.dispose();
    } catch (_) {}
    try {
      _trayMenu?.dispose();
    } catch (_) {}
  }
}
