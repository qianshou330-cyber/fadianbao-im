import 'package:flutter/material.dart';

/// Centralized icon registry for FaDianBao (发电报).
/// All icons load from the isolated `assets/icons/tg_placeholder/` directory so
/// swapping the entire icon pack later requires zero UI code changes.
enum FdbIconName {
  add('add'),
  addAccount('add_account'),
  admin('admin'),
  archive('archive'),
  archiveOpen('archive_open'),
  broadcast('broadcast'),
  cancel('cancel'),
  channel('channel'),
  clear('clear'),
  copy('copy'),
  delete('delete'),
  download('download'),
  edit('edit'),
  emoji('emoji'),
  exportChat('export_chat'),
  file('file'),
  forward('forward'),
  groups('groups'),
  info('info'),
  lock('lock'),
  mute('mute'),
  nightMode('night_mode'),
  pin('pin'),
  unpin('unpin'),
  poll('poll'),
  profile('profile'),
  reply('reply'),
  savedMessages('saved_messages'),
  saveImage('save_image'),
  search('search'),
  select('select'),
  send('send'),
  settings('settings'),
  share('share'),
  shield('shield'),
  star('star'),
  tagFilter('tag_filter'),
  unmute('unmute'),
  addToFolder('add_to_folder'),
  allMedia('all_media'),
  groupLog('group_log'),
  inputAttach('input_attach'),
  inputRecord('input_record'),
  inputRecordFilled('input_record_filled'),
  inputSchedule('input_schedule'),
  inputSave('input_save'),
  inputSmile('input_smile'),
  quickReply('quick_reply'),
  dialogsLockOn('dialogs_lock_on'),
  dialogsLockOff('dialogs_lock_off'),
  dialogsMention('dialogs_mention'),
  dialogsMute('dialogs_mute'),
  dialogsPinned('dialogs_pinned'),
  dialogsSent('dialogs_sent'),
  dialogsReceived('dialogs_received'),
  menu('menu'),
  historyDown('history_down'),
  bubbleTail('bubble_tail'),
  play('play'),
  pause('pause'),
  speed('speed'),
  infoMediaPhoto('info_media_photo'),
  infoMediaFile('info_media_file'),
  infoMediaVoice('info_media_voice'),
  infoMediaLink('info_media_link'),
  infoMembers('info_members'),
  infoPermissions('info_permissions'),
  infoAddMember('info_add_member'),
  infoBack('info_back'),
  infoClose('info_close'),
  settingsPalette('settings_palette'),
  settingsNotifications('settings_notifications'),
  settingsFolders('settings_folders'),
  folderAll('folder_all'),
  folderFavorite('folder_favorite'),
  folderGroup('folder_group'),
  folderChannels('folder_channels'),
  folderPrivate('folder_private'),
  folderWork('folder_work'),
  folderCrown('folder_crown'),
  folderUnread('folder_unread'),
  folderCustom('folder_custom'),
  folderEdit('folder_edit'),
  folderNote('folder_note'),
  folderHome('folder_home');

  final String key;
  const FdbIconName(this.key);

  String get assetPath => 'assets/icons/tg_placeholder/$key.png';

  static const List<FdbIconName> folderCatalog = [
    folderAll,
    folderFavorite,
    folderGroup,
    folderChannels,
    folderPrivate,
    folderWork,
    folderCrown,
    folderUnread,
    folderCustom,
    folderEdit,
    folderNote,
    folderHome,
  ];

  static FdbIconName folderFromKey(String raw) {
    switch (raw) {
      case 'star':
      case 'folder_favorite':
        return folderFavorite;
      case 'groups':
      case 'folder_group':
        return folderGroup;
      case 'folder_channels':
        return folderChannels;
      case 'folder_private':
        return folderPrivate;
      case 'folder_work':
        return folderWork;
      case 'folder_crown':
        return folderCrown;
      case 'folder_unread':
        return folderUnread;
      case 'folder_note':
        return folderNote;
      case 'folder_home':
        return folderHome;
      case 'folder_edit':
        return folderEdit;
      case 'folder_all':
        return folderAll;
      default:
        return folderCustom;
    }
  }
}

class FdbIcon extends StatelessWidget {
  final FdbIconName icon;
  final double size;
  final Color? color;

  const FdbIcon(
    this.icon, {
    super.key,
    this.size = 20,
    this.color,
  });

  @override
  Widget build(BuildContext context) {
    final effectiveColor =
        color ?? IconTheme.of(context).color ?? Theme.of(context).colorScheme.onSurface;
    return Image.asset(
      icon.assetPath,
      width: size,
      height: size,
      color: effectiveColor,
      colorBlendMode: BlendMode.srcIn,
      filterQuality: FilterQuality.medium,
      errorBuilder: (_, __, ___) =>
          Icon(Icons.circle_outlined, size: size, color: effectiveColor),
    );
  }
}
