import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:url_launcher/url_launcher.dart';

import '../../theme/fadianbao_theme.dart';

class RichTextBlock {
  final bool isCodeBlock;
  final String language;
  final String content;

  const RichTextBlock({
    required this.isCodeBlock,
    this.language = '',
    required this.content,
  });
}

/// 1:1 Telegram Rich Message Text parser & renderer:
/// - Fenced code blocks (` ```lang\n...\n``` `) with language header + 1-click Copy button
/// - Inline `**bold**`, `__italic__`, `~~strike~~`, `` `mono` ``, `||spoiler||` (tap to reveal!)
/// - Clickable URLs & `@mention` highlights
/// - Formatting helpers for Ctrl+B / Ctrl+I / Ctrl+Shift+X / Ctrl+Shift+M / Ctrl+Shift+P
class TgRichText extends StatefulWidget {
  final String text;
  final TextStyle baseStyle;
  final Color accentColor;
  final ValueChanged<String>? onCopied;

  const TgRichText({
    super.key,
    required this.text,
    required this.baseStyle,
    required this.accentColor,
    this.onCopied,
  });

  /// Wraps the current text selection in [ctrl] with Telegram markdown markers.
  static void wrapSelection(
    TextEditingController ctrl,
    String prefix,
    String suffix,
  ) {
    final val = ctrl.value;
    final text = val.text;
    final sel = val.selection;
    if (!sel.isValid) {
      ctrl.text = '$text$prefix$suffix';
      ctrl.selection = TextSelection.collapsed(
        offset: text.length + prefix.length,
      );
      return;
    }
    final start = sel.start;
    final end = sel.end;
    final selected = text.substring(start, end);
    final updated =
        '${text.substring(0, start)}$prefix$selected$suffix${text.substring(end)}';
    ctrl.value = TextEditingValue(
      text: updated,
      selection: TextSelection(
        baseOffset: start + prefix.length,
        extentOffset: start + prefix.length + selected.length,
      ),
    );
  }

  /// Splits raw message into text segments and fenced code blocks.
  static List<RichTextBlock> parseBlocks(String raw) {
    final codeRx = RegExp(r'```([a-zA-Z0-9_+#.-]*)\n?([\s\S]*?)```');
    final blocks = <RichTextBlock>[];
    var cursor = 0;
    for (final m in codeRx.allMatches(raw)) {
      if (m.start > cursor) {
        final before = raw.substring(cursor, m.start).trimRight();
        if (before.isNotEmpty) {
          blocks.add(RichTextBlock(isCodeBlock: false, content: before));
        }
      }
      blocks.add(RichTextBlock(
        isCodeBlock: true,
        language: (m.group(1) ?? '').trim(),
        content: (m.group(2) ?? '').trimRight(),
      ));
      cursor = m.end;
    }
    if (cursor < raw.length) {
      final tail = raw.substring(cursor).trimLeft();
      if (tail.isNotEmpty) {
        blocks.add(RichTextBlock(isCodeBlock: false, content: tail));
      }
    }
    if (blocks.isEmpty) {
      blocks.add(RichTextBlock(isCodeBlock: false, content: raw));
    }
    return blocks;
  }

  /// Checks whether text contains rich markdown tokens beyond plain text.
  static bool hasRichFormatting(String raw) {
    return raw.contains('```') ||
        raw.contains('**') ||
        raw.contains('__') ||
        raw.contains('~~') ||
        raw.contains('||') ||
        raw.contains('`') ||
        raw.contains('http://') ||
        raw.contains('https://');
  }

  @override
  State<TgRichText> createState() => _TgRichTextState();
}

class _TgRichTextState extends State<TgRichText> {
  final Set<int> _revealedSpoilers = {};

  static final _inlineRx = RegExp(
    r'(\*\*[^*]+\*\*)|(__[^_]+__)|(~~[^~]+~~)|(\|\|[^|]+\|\|)|(`[^`]+`)|(https?://[^\s<>"]+)|(@[\u4e00-\u9fa5a-zA-Z0-9_]+)',
  );

  List<InlineSpan> _buildInlineSpans(String text, FaDianBaoColors fdb) {
    final spans = <InlineSpan>[];
    var cursor = 0;
    var spoilerIdx = 0;

    for (final m in _inlineRx.allMatches(text)) {
      if (m.start > cursor) {
        spans.add(TextSpan(text: text.substring(cursor, m.start)));
      }
      final token = m.group(0)!;
      if (m.group(1) != null) {
        // **bold**
        spans.add(TextSpan(
          text: token.substring(2, token.length - 2),
          style: const TextStyle(fontWeight: FontWeight.w700),
        ));
      } else if (m.group(2) != null) {
        // __italic__
        spans.add(TextSpan(
          text: token.substring(2, token.length - 2),
          style: const TextStyle(fontStyle: FontStyle.italic),
        ));
      } else if (m.group(3) != null) {
        // ~~strike~~
        spans.add(TextSpan(
          text: token.substring(2, token.length - 2),
          style: const TextStyle(decoration: TextDecoration.lineThrough),
        ));
      } else if (m.group(4) != null) {
        // ||inline spoiler||
        final idx = spoilerIdx++;
        final revealed = _revealedSpoilers.contains(idx);
        final inner = token.substring(2, token.length - 2);
        spans.add(WidgetSpan(
          alignment: PlaceholderAlignment.middle,
          child: GestureDetector(
            onTap: () => setState(() => _revealedSpoilers.add(idx)),
            child: AnimatedContainer(
              duration: const Duration(milliseconds: 220),
              padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1),
              decoration: BoxDecoration(
                color: revealed
                    ? Colors.transparent
                    : fdb.subtleText.withValues(alpha: 0.42),
                borderRadius: BorderRadius.circular(4),
              ),
              child: Text(
                inner,
                style: widget.baseStyle.copyWith(
                  color: revealed ? widget.baseStyle.color : Colors.transparent,
                ),
              ),
            ),
          ),
        ));
      } else if (m.group(5) != null) {
        // `inline code`
        final code = token.substring(1, token.length - 1);
        spans.add(WidgetSpan(
          alignment: PlaceholderAlignment.middle,
          child: GestureDetector(
            onTap: () {
              Clipboard.setData(ClipboardData(text: code));
              widget.onCopied?.call('已复制行内代码');
            },
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
              decoration: BoxDecoration(
                color: fdb.accent.withValues(alpha: 0.12),
                borderRadius: BorderRadius.circular(4),
              ),
              child: Text(
                code,
                style: widget.baseStyle.copyWith(
                  fontFamily: 'monospace',
                  fontSize: (widget.baseStyle.fontSize ?? 14) - 1,
                  color: widget.accentColor,
                ),
              ),
            ),
          ),
        ));
      } else if (m.group(6) != null) {
        // URL
        spans.add(TextSpan(
          text: token,
          style: TextStyle(
            color: widget.accentColor,
            decoration: TextDecoration.underline,
            decorationColor: widget.accentColor,
          ),
          recognizer: TapGestureRecognizer()
            ..onTap = () {
              final uri = Uri.tryParse(token);
              if (uri != null) {
                launchUrl(uri, mode: LaunchMode.externalApplication);
              }
            },
        ));
      } else if (m.group(7) != null) {
        // @mention
        spans.add(TextSpan(
          text: token,
          style: TextStyle(
            color: widget.accentColor,
            fontWeight: FontWeight.w600,
          ),
        ));
      }
      cursor = m.end;
    }

    if (cursor < text.length) {
      spans.add(TextSpan(text: text.substring(cursor)));
    }
    return spans;
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final blocks = TgRichText.parseBlocks(widget.text);

    if (blocks.length == 1 && !blocks.first.isCodeBlock) {
      return Text.rich(
        TextSpan(
          style: widget.baseStyle,
          children: _buildInlineSpans(blocks.first.content, fdb),
        ),
      );
    }

    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      mainAxisSize: MainAxisSize.min,
      children: blocks.map((b) {
        if (!b.isCodeBlock) {
          return Padding(
            padding: const EdgeInsets.only(bottom: 4),
            child: Text.rich(
              TextSpan(
                style: widget.baseStyle,
                children: _buildInlineSpans(b.content, fdb),
              ),
            ),
          );
        }
        return Container(
          margin: const EdgeInsets.symmetric(vertical: 4),
          width: double.infinity,
          decoration: BoxDecoration(
            color: Theme.of(context).brightness == Brightness.dark
                ? const Color(0xFF0B121A)
                : const Color(0xFFF3F6F9),
            borderRadius: BorderRadius.circular(8),
            border: Border(
              left: BorderSide(color: widget.accentColor, width: 3),
            ),
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Container(
                padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 4),
                decoration: BoxDecoration(
                  color: widget.accentColor.withValues(alpha: 0.10),
                  borderRadius: const BorderRadius.only(
                    topRight: Radius.circular(8),
                  ),
                ),
                child: Row(
                  children: [
                    Text(
                      b.language.isNotEmpty ? b.language : 'code',
                      style: TextStyle(
                        fontSize: 11,
                        fontWeight: FontWeight.w700,
                        color: widget.accentColor,
                      ),
                    ),
                    const Spacer(),
                    InkWell(
                      onTap: () {
                        Clipboard.setData(ClipboardData(text: b.content));
                        widget.onCopied?.call('已复制代码块');
                      },
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Icon(Icons.copy_rounded,
                              size: 13, color: widget.accentColor),
                          const SizedBox(width: 3),
                          Text(
                            '复制',
                            style: TextStyle(
                              fontSize: 11,
                              fontWeight: FontWeight.w600,
                              color: widget.accentColor,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ],
                ),
              ),
              Padding(
                padding: const EdgeInsets.all(10),
                child: SelectableText(
                  b.content,
                  style: TextStyle(
                    fontFamily: 'monospace',
                    fontSize: 12.5,
                    height: 1.4,
                    color: widget.baseStyle.color,
                  ),
                ),
              ),
            ],
          ),
        );
      }).toList(),
    );
  }
}
