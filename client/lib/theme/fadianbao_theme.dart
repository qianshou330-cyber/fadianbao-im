import 'package:flutter/material.dart';

import '../core/models/models.dart';

/// Pixel-accurate color tokens extracted directly from official
/// `telegramdesktop/tdesktop` themes (`day-custom-base`, `night`, `night-green`)
/// plus FaDianBao's emerald brand variant.
class FaDianBaoColors extends ThemeExtension<FaDianBaoColors> {
  final Color accent;
  final Color railBg;
  final Color railActiveBg;
  final Color railIconFg;
  final Color railIconActiveFg;
  final Color sidebarBg;
  final Color dialogHoverBg;
  final Color dialogActiveBg;
  final Color filterInputBg;
  final Color draftFg;
  final Color unreadBg;
  final Color unreadMutedBg;
  final Color drawerCoverBg;
  final Color chatCanvasBg;
  final Color outgoingBubble;
  final Color outgoingBubbleText;
  final Color outgoingMetaFg;
  final Color incomingBubble;
  final Color incomingBubbleText;
  final Color incomingMetaFg;
  final Color servicePillBg;
  final Color composeBg;
  final Color recalledBannerBg;
  final Color recalledBannerBorder;
  final Color recalledBannerText;
  final Color dividerColor;
  final Color subtleText;

  const FaDianBaoColors({
    required this.accent,
    required this.railBg,
    required this.railActiveBg,
    required this.railIconFg,
    required this.railIconActiveFg,
    required this.sidebarBg,
    required this.dialogHoverBg,
    required this.dialogActiveBg,
    required this.filterInputBg,
    required this.draftFg,
    required this.unreadBg,
    required this.unreadMutedBg,
    required this.drawerCoverBg,
    required this.chatCanvasBg,
    required this.outgoingBubble,
    required this.outgoingBubbleText,
    required this.outgoingMetaFg,
    required this.incomingBubble,
    required this.incomingBubbleText,
    required this.incomingMetaFg,
    required this.servicePillBg,
    required this.composeBg,
    required this.recalledBannerBg,
    required this.recalledBannerBorder,
    required this.recalledBannerText,
    required this.dividerColor,
    required this.subtleText,
  });

  /// Alias for [filterInputBg] used by search bars, media preview chips, and sticker grids.
  Color get searchBg => filterInputBg;

  /// Official Telegram Desktop Day Classic (`day-custom-base.tdesktop-theme`)
  static const tgClassicLight = FaDianBaoColors(
    accent: Color(0xFF40A7E3),
    railBg: Color(0xFF293A4C),
    railActiveBg: Color(0xFF17212B),
    railIconFg: Color(0xFF8393A3),
    railIconActiveFg: Color(0xFF5EB5F7),
    sidebarBg: Color(0xFFFFFFFF),
    dialogHoverBg: Color(0xFFF1F1F1),
    dialogActiveBg: Color(0xFF419FD9),
    filterInputBg: Color(0xFFF1F1F1),
    draftFg: Color(0xFFDD4B39),
    unreadBg: Color(0xFF40A7E3),
    unreadMutedBg: Color(0xFFBBBBBB),
    drawerCoverBg: Color(0xFF419FD9),
    chatCanvasBg: Color(0xFFD5E6CE),
    outgoingBubble: Color(0xFFEFFDDE),
    outgoingBubbleText: Color(0xFF000000),
    outgoingMetaFg: Color(0xFF6FAB69),
    incomingBubble: Color(0xFFFFFFFF),
    incomingBubbleText: Color(0xFF000000),
    incomingMetaFg: Color(0xFFA0ACB6),
    servicePillBg: Color(0x90527C41),
    composeBg: Color(0xFFFFFFFF),
    recalledBannerBg: Color(0xFFFFFBEB),
    recalledBannerBorder: Color(0xFFF59E0B),
    recalledBannerText: Color(0xFF92400E),
    dividerColor: Color(0xFFE7E7E7),
    subtleText: Color(0xFF8E959B),
  );

  /// Official Telegram Desktop Night Blue (`night.tdesktop-theme`)
  static const tgClassicDark = FaDianBaoColors(
    accent: Color(0xFF5288C1),
    railBg: Color(0xFF0E1621),
    railActiveBg: Color(0xFF25303E),
    railIconFg: Color(0xFF768C9E),
    railIconActiveFg: Color(0xFF5EB5F7),
    sidebarBg: Color(0xFF17212B),
    dialogHoverBg: Color(0xFF202B36),
    dialogActiveBg: Color(0xFF2B5278),
    filterInputBg: Color(0xFF242F3D),
    draftFg: Color(0xFFFF525D),
    unreadBg: Color(0xFF4082BC),
    unreadMutedBg: Color(0xFF3E546A),
    drawerCoverBg: Color(0xFF276899),
    chatCanvasBg: Color(0xFF0E1621),
    outgoingBubble: Color(0xFF2B5278),
    outgoingBubbleText: Color(0xFFF5F5F5),
    outgoingMetaFg: Color(0xFF7DA8D3),
    incomingBubble: Color(0xFF182533),
    incomingBubbleText: Color(0xFFF5F5F5),
    incomingMetaFg: Color(0xFF6D7F8F),
    servicePillBg: Color(0xD5213040),
    composeBg: Color(0xFF17212B),
    recalledBannerBg: Color(0xFF2B2110),
    recalledBannerBorder: Color(0xFFD97706),
    recalledBannerText: Color(0xFFFCD34D),
    dividerColor: Color(0xFF101921),
    subtleText: Color(0xFF7F91A4),
  );

  /// FaDianBao Emerald Light (1:1 TG geometry with Emerald brand highlight)
  static const fdbEmeraldLight = FaDianBaoColors(
    accent: Color(0xFF16A34A),
    railBg: Color(0xFF0F261A),
    railActiveBg: Color(0xFF193C2A),
    railIconFg: Color(0xFF8AA898),
    railIconActiveFg: Color(0xFF4ADE80),
    sidebarBg: Color(0xFFFFFFFF),
    dialogHoverBg: Color(0xFFF2F6F3),
    dialogActiveBg: Color(0xFF16A34A),
    filterInputBg: Color(0xFFF1F5F2),
    draftFg: Color(0xFFDD4B39),
    unreadBg: Color(0xFF16A34A),
    unreadMutedBg: Color(0xFFBBBBBB),
    drawerCoverBg: Color(0xFF15803D),
    chatCanvasBg: Color(0xFFE1F2E7),
    outgoingBubble: Color(0xFFEFFDDE),
    outgoingBubbleText: Color(0xFF0D2116),
    outgoingMetaFg: Color(0xFF5D9E59),
    incomingBubble: Color(0xFFFFFFFF),
    incomingBubbleText: Color(0xFF111A14),
    incomingMetaFg: Color(0xFF9AA8A0),
    servicePillBg: Color(0x90356B45),
    composeBg: Color(0xFFFFFFFF),
    recalledBannerBg: Color(0xFFFFFBEB),
    recalledBannerBorder: Color(0xFFF59E0B),
    recalledBannerText: Color(0xFF92400E),
    dividerColor: Color(0xFFE5ECE7),
    subtleText: Color(0xFF7D8C83),
  );

  /// Official Telegram Desktop Tinted Night Green (`night-green.tdesktop-theme`)
  static const fdbEmeraldDark = FaDianBaoColors(
    accent: Color(0xFF3FC1B0),
    railBg: Color(0xFF18191D),
    railActiveBg: Color(0xFF282E33),
    railIconFg: Color(0xFF8D939E),
    railIconActiveFg: Color(0xFF25DBCA),
    sidebarBg: Color(0xFF282E33),
    dialogHoverBg: Color(0xFF353C43),
    dialogActiveBg: Color(0xFF009687),
    filterInputBg: Color(0xFF3D444B),
    draftFg: Color(0xFFEC6657),
    unreadBg: Color(0xFF05A091),
    unreadMutedBg: Color(0xFF495159),
    drawerCoverBg: Color(0xFF009687),
    chatCanvasBg: Color(0xFF1D2226),
    outgoingBubble: Color(0xFF2A3D3B),
    outgoingBubbleText: Color(0xFFF5F5F5),
    outgoingMetaFg: Color(0xFF78B3AC),
    incomingBubble: Color(0xFF33393F),
    incomingBubbleText: Color(0xFFF5F5F5),
    incomingMetaFg: Color(0xFF828D94),
    servicePillBg: Color(0xC8363C43),
    composeBg: Color(0xFF282E33),
    recalledBannerBg: Color(0xFF2B2110),
    recalledBannerBorder: Color(0xFFD97706),
    recalledBannerText: Color(0xFFFCD34D),
    dividerColor: Color(0xFF1E2327),
    subtleText: Color(0xFF8D939E),
  );

  // Backwards-compatible aliases
  static const light = tgClassicLight;
  static const dark = tgClassicDark;

  @override
  FaDianBaoColors copyWith({
    Color? accent,
    Color? railBg,
    Color? railActiveBg,
    Color? railIconFg,
    Color? railIconActiveFg,
    Color? sidebarBg,
    Color? dialogHoverBg,
    Color? dialogActiveBg,
    Color? filterInputBg,
    Color? draftFg,
    Color? unreadBg,
    Color? unreadMutedBg,
    Color? drawerCoverBg,
    Color? chatCanvasBg,
    Color? outgoingBubble,
    Color? outgoingBubbleText,
    Color? outgoingMetaFg,
    Color? incomingBubble,
    Color? incomingBubbleText,
    Color? incomingMetaFg,
    Color? servicePillBg,
    Color? composeBg,
    Color? recalledBannerBg,
    Color? recalledBannerBorder,
    Color? recalledBannerText,
    Color? dividerColor,
    Color? subtleText,
  }) {
    return FaDianBaoColors(
      accent: accent ?? this.accent,
      railBg: railBg ?? this.railBg,
      railActiveBg: railActiveBg ?? this.railActiveBg,
      railIconFg: railIconFg ?? this.railIconFg,
      railIconActiveFg: railIconActiveFg ?? this.railIconActiveFg,
      sidebarBg: sidebarBg ?? this.sidebarBg,
      dialogHoverBg: dialogHoverBg ?? this.dialogHoverBg,
      dialogActiveBg: dialogActiveBg ?? this.dialogActiveBg,
      filterInputBg: filterInputBg ?? this.filterInputBg,
      draftFg: draftFg ?? this.draftFg,
      unreadBg: unreadBg ?? this.unreadBg,
      unreadMutedBg: unreadMutedBg ?? this.unreadMutedBg,
      drawerCoverBg: drawerCoverBg ?? this.drawerCoverBg,
      chatCanvasBg: chatCanvasBg ?? this.chatCanvasBg,
      outgoingBubble: outgoingBubble ?? this.outgoingBubble,
      outgoingBubbleText: outgoingBubbleText ?? this.outgoingBubbleText,
      outgoingMetaFg: outgoingMetaFg ?? this.outgoingMetaFg,
      incomingBubble: incomingBubble ?? this.incomingBubble,
      incomingBubbleText: incomingBubbleText ?? this.incomingBubbleText,
      incomingMetaFg: incomingMetaFg ?? this.incomingMetaFg,
      servicePillBg: servicePillBg ?? this.servicePillBg,
      composeBg: composeBg ?? this.composeBg,
      recalledBannerBg: recalledBannerBg ?? this.recalledBannerBg,
      recalledBannerBorder: recalledBannerBorder ?? this.recalledBannerBorder,
      recalledBannerText: recalledBannerText ?? this.recalledBannerText,
      dividerColor: dividerColor ?? this.dividerColor,
      subtleText: subtleText ?? this.subtleText,
    );
  }

  @override
  FaDianBaoColors lerp(ThemeExtension<FaDianBaoColors>? other, double t) {
    if (other is! FaDianBaoColors) return this;
    return FaDianBaoColors(
      accent: Color.lerp(accent, other.accent, t)!,
      railBg: Color.lerp(railBg, other.railBg, t)!,
      railActiveBg: Color.lerp(railActiveBg, other.railActiveBg, t)!,
      railIconFg: Color.lerp(railIconFg, other.railIconFg, t)!,
      railIconActiveFg:
          Color.lerp(railIconActiveFg, other.railIconActiveFg, t)!,
      sidebarBg: Color.lerp(sidebarBg, other.sidebarBg, t)!,
      dialogHoverBg: Color.lerp(dialogHoverBg, other.dialogHoverBg, t)!,
      dialogActiveBg: Color.lerp(dialogActiveBg, other.dialogActiveBg, t)!,
      filterInputBg: Color.lerp(filterInputBg, other.filterInputBg, t)!,
      draftFg: Color.lerp(draftFg, other.draftFg, t)!,
      unreadBg: Color.lerp(unreadBg, other.unreadBg, t)!,
      unreadMutedBg: Color.lerp(unreadMutedBg, other.unreadMutedBg, t)!,
      drawerCoverBg: Color.lerp(drawerCoverBg, other.drawerCoverBg, t)!,
      chatCanvasBg: Color.lerp(chatCanvasBg, other.chatCanvasBg, t)!,
      outgoingBubble: Color.lerp(outgoingBubble, other.outgoingBubble, t)!,
      outgoingBubbleText:
          Color.lerp(outgoingBubbleText, other.outgoingBubbleText, t)!,
      outgoingMetaFg: Color.lerp(outgoingMetaFg, other.outgoingMetaFg, t)!,
      incomingBubble: Color.lerp(incomingBubble, other.incomingBubble, t)!,
      incomingBubbleText:
          Color.lerp(incomingBubbleText, other.incomingBubbleText, t)!,
      incomingMetaFg: Color.lerp(incomingMetaFg, other.incomingMetaFg, t)!,
      servicePillBg: Color.lerp(servicePillBg, other.servicePillBg, t)!,
      composeBg: Color.lerp(composeBg, other.composeBg, t)!,
      recalledBannerBg:
          Color.lerp(recalledBannerBg, other.recalledBannerBg, t)!,
      recalledBannerBorder:
          Color.lerp(recalledBannerBorder, other.recalledBannerBorder, t)!,
      recalledBannerText:
          Color.lerp(recalledBannerText, other.recalledBannerText, t)!,
      dividerColor: Color.lerp(dividerColor, other.dividerColor, t)!,
      subtleText: Color.lerp(subtleText, other.subtleText, t)!,
    );
  }
}

class FaDianBaoTheme {
  static ThemeData lightTheme(
      [AppColorSchemePreset preset = AppColorSchemePreset.tgClassic]) {
    final ext = preset == AppColorSchemePreset.fdbEmerald
        ? FaDianBaoColors.fdbEmeraldLight
        : FaDianBaoColors.tgClassicLight;
    final scheme = ColorScheme.fromSeed(
      seedColor: ext.accent,
      brightness: Brightness.light,
      primary: ext.accent,
      secondary: ext.dialogActiveBg,
      surface: Colors.white,
    );
    return ThemeData(
      useMaterial3: true,
      brightness: Brightness.light,
      colorScheme: scheme,
      scaffoldBackgroundColor: Colors.white,
      dividerColor: ext.dividerColor,
      appBarTheme: AppBarTheme(
        backgroundColor: ext.drawerCoverBg,
        foregroundColor: Colors.white,
        elevation: 0,
        scrolledUnderElevation: 0,
      ),
      cardTheme: CardThemeData(
        elevation: 0,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(10),
          side: BorderSide(color: ext.dividerColor),
        ),
        color: Colors.white,
      ),
      inputDecorationTheme: InputDecorationTheme(
        filled: true,
        fillColor: ext.filterInputBg,
        border: OutlineInputBorder(
          borderRadius: BorderRadius.circular(10),
          borderSide: BorderSide.none,
        ),
        focusedBorder: OutlineInputBorder(
          borderRadius: BorderRadius.circular(10),
          borderSide: BorderSide(color: ext.accent, width: 1.5),
        ),
        contentPadding:
            const EdgeInsets.symmetric(horizontal: 14, vertical: 11),
      ),
      filledButtonTheme: FilledButtonThemeData(
        style: FilledButton.styleFrom(
          backgroundColor: ext.accent,
          foregroundColor: Colors.white,
          shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(8)),
          padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 12),
        ),
      ),
      extensions: [ext],
    );
  }

  static ThemeData darkTheme(
      [AppColorSchemePreset preset = AppColorSchemePreset.tgClassic]) {
    final ext = preset == AppColorSchemePreset.fdbEmerald
        ? FaDianBaoColors.fdbEmeraldDark
        : FaDianBaoColors.tgClassicDark;
    final scheme = ColorScheme.fromSeed(
      seedColor: ext.accent,
      brightness: Brightness.dark,
      primary: ext.accent,
      secondary: ext.railIconActiveFg,
      surface: ext.sidebarBg,
    );
    return ThemeData(
      useMaterial3: true,
      brightness: Brightness.dark,
      colorScheme: scheme,
      scaffoldBackgroundColor: ext.sidebarBg,
      dividerColor: ext.dividerColor,
      appBarTheme: AppBarTheme(
        backgroundColor: ext.sidebarBg,
        foregroundColor: Colors.white,
        elevation: 0,
        scrolledUnderElevation: 0,
      ),
      cardTheme: CardThemeData(
        elevation: 0,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(10),
          side: BorderSide(color: ext.dividerColor),
        ),
        color: ext.incomingBubble,
      ),
      inputDecorationTheme: InputDecorationTheme(
        filled: true,
        fillColor: ext.filterInputBg,
        border: OutlineInputBorder(
          borderRadius: BorderRadius.circular(10),
          borderSide: BorderSide.none,
        ),
        focusedBorder: OutlineInputBorder(
          borderRadius: BorderRadius.circular(10),
          borderSide: BorderSide(color: ext.accent, width: 1.5),
        ),
        contentPadding:
            const EdgeInsets.symmetric(horizontal: 14, vertical: 11),
      ),
      filledButtonTheme: FilledButtonThemeData(
        style: FilledButton.styleFrom(
          backgroundColor: ext.dialogActiveBg,
          foregroundColor: Colors.white,
          shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(8)),
          padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 12),
        ),
      ),
      extensions: [ext],
    );
  }
}

extension FaDianBaoThemeX on BuildContext {
  FaDianBaoColors get fdbColors =>
      Theme.of(this).extension<FaDianBaoColors>() ??
      FaDianBaoColors.tgClassicLight;
}
