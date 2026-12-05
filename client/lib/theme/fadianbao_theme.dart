import 'package:flutter/material.dart';
import '../brand/brand_config.dart';

class FaDianBaoColors extends ThemeExtension<FaDianBaoColors> {
  final Color railBg;
  final Color sidebarBg;
  final Color chatCanvasBg;
  final Color outgoingBubble;
  final Color outgoingBubbleText;
  final Color incomingBubble;
  final Color incomingBubbleText;
  final Color recalledBannerBg;
  final Color recalledBannerBorder;
  final Color recalledBannerText;
  final Color dividerColor;
  final Color subtleText;

  const FaDianBaoColors({
    required this.railBg,
    required this.sidebarBg,
    required this.chatCanvasBg,
    required this.outgoingBubble,
    required this.outgoingBubbleText,
    required this.incomingBubble,
    required this.incomingBubbleText,
    required this.recalledBannerBg,
    required this.recalledBannerBorder,
    required this.recalledBannerText,
    required this.dividerColor,
    required this.subtleText,
  });

  static const light = FaDianBaoColors(
    railBg: Color(0xFF0C2418),
    sidebarBg: Color(0xFFFFFFFF),
    chatCanvasBg: Color(0xFFEFF6F1),
    outgoingBubble: Color(0xFFD9F9E2),
    outgoingBubbleText: Color(0xFF0F2417),
    incomingBubble: Color(0xFFFFFFFF),
    incomingBubbleText: Color(0xFF141F18),
    recalledBannerBg: Color(0xFFFFFBEB),
    recalledBannerBorder: Color(0xFFF59E0B),
    recalledBannerText: Color(0xFF92400E),
    dividerColor: Color(0xFFE2EBE5),
    subtleText: Color(0xFF64746B),
  );

  static const dark = FaDianBaoColors(
    railBg: Color(0xFF07110C),
    sidebarBg: Color(0xFF111D17),
    chatCanvasBg: Color(0xFF0A140F),
    outgoingBubble: Color(0xFF14532D),
    outgoingBubbleText: Color(0xFFECFDF5),
    incomingBubble: Color(0xFF182720),
    incomingBubbleText: Color(0xFFE8F3EC),
    recalledBannerBg: Color(0xFF2B2110),
    recalledBannerBorder: Color(0xFFD97706),
    recalledBannerText: Color(0xFFFCD34D),
    dividerColor: Color(0xFF1F3329),
    subtleText: Color(0xFF8AA395),
  );

  @override
  FaDianBaoColors copyWith({
    Color? railBg,
    Color? sidebarBg,
    Color? chatCanvasBg,
    Color? outgoingBubble,
    Color? outgoingBubbleText,
    Color? incomingBubble,
    Color? incomingBubbleText,
    Color? recalledBannerBg,
    Color? recalledBannerBorder,
    Color? recalledBannerText,
    Color? dividerColor,
    Color? subtleText,
  }) {
    return FaDianBaoColors(
      railBg: railBg ?? this.railBg,
      sidebarBg: sidebarBg ?? this.sidebarBg,
      chatCanvasBg: chatCanvasBg ?? this.chatCanvasBg,
      outgoingBubble: outgoingBubble ?? this.outgoingBubble,
      outgoingBubbleText: outgoingBubbleText ?? this.outgoingBubbleText,
      incomingBubble: incomingBubble ?? this.incomingBubble,
      incomingBubbleText: incomingBubbleText ?? this.incomingBubbleText,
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
      railBg: Color.lerp(railBg, other.railBg, t)!,
      sidebarBg: Color.lerp(sidebarBg, other.sidebarBg, t)!,
      chatCanvasBg: Color.lerp(chatCanvasBg, other.chatCanvasBg, t)!,
      outgoingBubble: Color.lerp(outgoingBubble, other.outgoingBubble, t)!,
      outgoingBubbleText:
          Color.lerp(outgoingBubbleText, other.outgoingBubbleText, t)!,
      incomingBubble: Color.lerp(incomingBubble, other.incomingBubble, t)!,
      incomingBubbleText:
          Color.lerp(incomingBubbleText, other.incomingBubbleText, t)!,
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
  static ThemeData lightTheme() {
    final scheme = ColorScheme.fromSeed(
      seedColor: BrandConfig.primaryColor,
      brightness: Brightness.light,
      primary: BrandConfig.primaryColor,
      secondary: BrandConfig.primaryLight,
      surface: Colors.white,
    );
    return ThemeData(
      useMaterial3: true,
      brightness: Brightness.light,
      colorScheme: scheme,
      scaffoldBackgroundColor: const Color(0xFFF3F8F5),
      dividerColor: FaDianBaoColors.light.dividerColor,
      cardTheme: CardThemeData(
        elevation: 0,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(14),
          side: const BorderSide(color: Color(0xFFE2EBE5)),
        ),
        color: Colors.white,
      ),
      inputDecorationTheme: InputDecorationTheme(
        filled: true,
        fillColor: const Color(0xFFF3F7F4),
        border: OutlineInputBorder(
          borderRadius: BorderRadius.circular(12),
          borderSide: BorderSide.none,
        ),
        focusedBorder: OutlineInputBorder(
          borderRadius: BorderRadius.circular(12),
          borderSide: const BorderSide(color: BrandConfig.primaryColor, width: 1.5),
        ),
        contentPadding: const EdgeInsets.symmetric(horizontal: 14, vertical: 12),
      ),
      filledButtonTheme: FilledButtonThemeData(
        style: FilledButton.styleFrom(
          backgroundColor: BrandConfig.primaryColor,
          foregroundColor: Colors.white,
          shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(12)),
          padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 12),
        ),
      ),
      extensions: const [FaDianBaoColors.light],
    );
  }

  static ThemeData darkTheme() {
    final scheme = ColorScheme.fromSeed(
      seedColor: BrandConfig.primaryLight,
      brightness: Brightness.dark,
      primary: const Color(0xFF22C55E),
      secondary: const Color(0xFF4ADE80),
      surface: const Color(0xFF111D17),
    );
    return ThemeData(
      useMaterial3: true,
      brightness: Brightness.dark,
      colorScheme: scheme,
      scaffoldBackgroundColor: const Color(0xFF0A140F),
      dividerColor: FaDianBaoColors.dark.dividerColor,
      cardTheme: CardThemeData(
        elevation: 0,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(14),
          side: const BorderSide(color: Color(0xFF1F3329)),
        ),
        color: const Color(0xFF14231B),
      ),
      inputDecorationTheme: InputDecorationTheme(
        filled: true,
        fillColor: const Color(0xFF182820),
        border: OutlineInputBorder(
          borderRadius: BorderRadius.circular(12),
          borderSide: BorderSide.none,
        ),
        focusedBorder: OutlineInputBorder(
          borderRadius: BorderRadius.circular(12),
          borderSide: const BorderSide(color: Color(0xFF22C55E), width: 1.5),
        ),
        contentPadding: const EdgeInsets.symmetric(horizontal: 14, vertical: 12),
      ),
      filledButtonTheme: FilledButtonThemeData(
        style: FilledButton.styleFrom(
          backgroundColor: const Color(0xFF16A34A),
          foregroundColor: Colors.white,
          shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(12)),
          padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 12),
        ),
      ),
      extensions: const [FaDianBaoColors.dark],
    );
  }
}

extension FaDianBaoThemeX on BuildContext {
  FaDianBaoColors get fdbColors =>
      Theme.of(this).extension<FaDianBaoColors>() ?? FaDianBaoColors.light;
}
