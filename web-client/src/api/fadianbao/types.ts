// Go v3.4 Backend DTOs for FaDianBao (发电报)

export interface GoUser {
  id?: number;
  fdb_id?: number;
  uid: string;
  username: string;
  phone?: string;
  phone_visible?: boolean;
  nickname: string;
  avatar_photo_id?: string;
  avatar_url?: string;
  avatar_video_url?: string;
  video_file_id?: string;
  video_start_ts?: number;
  avatar_video_start_ts?: number;
  has_video_avatar?: boolean;
  bio?: string;
  birthday?: string;
  default_history_ttl_sec?: number;
  default_reaction?: string;
  role: string;
  status?: string;
  online_privacy?: string;
  online?: boolean;
  last_seen_at?: string;
  created_at?: string;
  username_locked?: boolean;
  muted_until?: string | null;
  muted_reason?: string;
  is_contact?: boolean;
  is_mutual_contact?: boolean;
  contact_remark?: string;
  contact_note?: string;
  remark?: string;
  note?: string;
  no_forwards_my_enabled?: boolean;
  no_forwards_peer_enabled?: boolean;
  is_close_friend?: boolean;
  are_stories_hidden?: boolean;
}

export interface GoContact {
  id?: number;
  fdb_id?: number;
  uid: string;
  username: string;
  phone?: string;
  phone_visible?: boolean;
  nickname: string;
  avatar_photo_id?: string;
  avatar_url?: string;
  avatar_video_url?: string;
  video_file_id?: string;
  video_start_ts?: number;
  avatar_video_start_ts?: number;
  has_video_avatar?: boolean;
  bio?: string;
  role?: string;
  is_contact?: boolean;
  is_mutual_contact?: boolean;
  remark?: string;
  note?: string;
  contact_remark?: string;
  contact_note?: string;
  no_forwards_my_enabled?: boolean;
  no_forwards_peer_enabled?: boolean;
  is_close_friend?: boolean;
  are_stories_hidden?: boolean;
  online?: boolean;
  last_seen_at?: string;
}

export interface GoGroup {
  group_id: string;
  name: string;
  kind?: 'group' | 'channel' | 'forum' | string;
  description?: string;
  avatar_photo_id?: string;
  avatar_url?: string;
  avatar_video_url?: string;
  video_file_id?: string;
  video_start_ts?: number;
  avatar_video_start_ts?: number;
  has_video_avatar?: boolean;
  owner_uid: string;
  announcement?: string;
  invite_slug?: string;
  public_username?: string;
  slow_mode_sec?: number;
  is_muted_all?: boolean;
  protect_content?: boolean;
  participants_hidden?: boolean;
  signatures_enabled?: boolean;
  join_request_required?: boolean;
  pre_history_hidden?: boolean;
  enabled_reactions_json?: string;
  linked_discussion_group_id?: string;
  join_to_send?: boolean;
  view_forum_as_messages?: boolean;
  default_banned_rights_json?: string;
  default_banned_rights?: Record<string, any>;
  my_role?: string;
  my_admin_rights?: Record<string, any> | string;
  my_admin_rights_json?: string;
  my_is_muted?: boolean;
  my_banned_rights?: Record<string, any>;
  my_banned_rights_json?: string;
  my_banned_until?: string;
  member_count?: number;
  member_uids?: string[];
  member_titles?: Record<string, string>;
  allow_member_edit_rank?: boolean;
  pending_creator_uid?: string;
  pending_creator_at?: string;
  created_at?: string;
}

export interface GoGroupMemberInfo {
  fdb_id?: number;
  uid: string;
  username: string;
  phone?: string;
  nickname: string;
  avatar_url?: string;
  role: string;
  admin_rights?: Record<string, boolean>;
  title?: string;
  custom_title?: string;
  custom_rank?: string;
  is_muted?: boolean;
  banned_rights_json?: string;
  banned_until?: string;
  online?: boolean;
  joined_at?: string;
}

export interface GoUserDraft {
  channel_id: string;
  channel_type: number;
  text: string;
  reply_to_msg_id?: string;
  updated_at?: string;
}

export interface GoMessageSeenBy {
  uid: string;
  username: string;
  nickname: string;
  avatar_url?: string;
  read_at?: string;
}

export interface GoDialogSummary {
  channel_id: string;
  channel_type: number;
  peer_user?: GoContact;
  group?: GoGroup;
  last_message?: GoAuditMessage;
  last_message_at?: string;
  draft?: GoUserDraft;
  draft_text?: string;
  draft_reply_to?: string;
  is_pinned?: boolean;
  is_archived?: boolean;
  is_muted?: boolean;
  mute_until?: string | null;
  marked_unread?: boolean;
  protect_content?: boolean;
  ttl_sec?: number;
  unread_count?: number;
  unread_mentions_count?: number;
  unread_reactions_count?: number;
  last_read_outbox_msg_id?: string;
  last_read_outbox_msg_at?: string;
  last_read_outbox_tg_msg_id?: number;
  last_read_inbox_msg_id?: string;
  last_read_inbox_msg_at?: string;
  last_read_inbox_tg_msg_id?: number;
  sort_ts?: number;
  ai_style?: Record<string, any>;
}

export interface GoUploadedMedia {
  file_id: string;
  url: string;
  thumb_url?: string;
  preview_url?: string;
  display_url?: string;
  poster_url?: string;
  thumb_data_uri?: string;
  width?: number;
  height?: number;
  faststart_ready?: boolean;
  file_name: string;
  mime_type: string;
  size_bytes: number;
}

export interface GoForumTopic {
  topic_id: string;
  group_id: string;
  title: string;
  icon_emoji?: string;
  icon_color?: string;
  creator_uid?: string;
  is_pinned?: boolean;
  is_closed?: boolean;
  message_count?: number;
  last_message_at?: string;
  created_at?: string;
}

export interface GoAuditMessage {
  message_id: string;
  tg_msg_id?: number;
  channel_id: string;
  channel_type: number;
  topic_id?: string;
  from_uid: string;
  msg_type: number;
  payload_json: string;
  is_edited?: boolean;
  edit_history_json?: string;
  is_recalled?: boolean;
  recalled_by?: string;
  recalled_at?: string;
  expires_at?: string;
  views_count?: number;
  comment_count?: number;
  link_preview_json?: string;
  reactions?: Record<string, string[]>;
  created_at?: string;
}

export interface GoFolderItem {
  channel_id: string;
  channel_type: number;
}

export interface GoFolder {
  id: string;
  owner_uid: string;
  name: string;
  color_hex?: string;
  icon_name?: string;
  sort_order: number;
  items: GoFolderItem[];
  filters_json?: string;
  created_at?: string;
}

export interface GoUserSession {
  session_id: string;
  uid: string;
  device_name: string;
  platform: string;
  ip_addr: string;
  user_agent: string;
  created_at: string;
  last_active_at: string;
  revoked_at?: string;
  unconfirmed?: boolean;
  confirmed_at?: string;
  calls_enabled?: boolean;
  secret_chats_enabled?: boolean;
}

export interface GoPinnedMessage {
  channel_id: string;
  channel_type: number;
  message_id: string;
  tg_msg_id?: number;
  preview_text?: string;
  pinned_by?: string;
  pinned_at?: string;
  from_uid?: string;
  msg_type?: number;
  payload_json?: string;
  created_at?: string;
  message?: GoAuditMessage;
}

export interface GoPollOption {
  index: number;
  text: string;
  voter_uids?: string[];
  vote_count: number;
  added_by?: string;
  added_at?: string | number;
  date?: number;
  link_url?: string;
  media_json?: string;
  entities_json?: string;
  entities?: any[];
  is_chosen?: boolean;
  meta?: Record<string, any>;
}

export interface GoPoll {
  poll_id: string;
  message_id?: string;
  channel_id: string;
  channel_type: number;
  creator_uid: string;
  question: string;
  description?: string;
  options: GoPollOption[];
  multi_select?: boolean;
  anonymous?: boolean;
  closed?: boolean;
  is_quiz?: boolean;
  quiz?: boolean;
  open_answers?: boolean;
  shuffle_answers?: boolean;
  revoting_disabled?: boolean;
  hide_results_until_close?: boolean;
  option_meta_json?: string;
  option_meta?: Record<string, any>;
  correct_option?: number;
  correct_answers?: Array<number | string>;
  solution?: string;
  close_period?: number;
  close_date?: number | string;
  close_at?: string;
  my_votes?: number[];
  total_voters?: number;
  created_at?: string;
}

export interface GoWelcomeMessage {
  group_id?: string;
  msg_seq: number;
  text?: string;
  payload_json?: string;
  payload?: Record<string, any>;
  created_by?: string;
  updated_at?: string;
}

export interface GoGroupCallComment {
  id: number | string;
  call_id: string;
  group_id?: string;
  from_uid: string;
  from_name?: string;
  from_admin?: boolean;
  message_text?: string;
  text?: string;
  entities_json?: string;
  entities?: any[];
  created_at?: string;
  date?: number;
}

export interface GoChannelComment {
  comment_id: string;
  channel_id: string;
  post_msg_id: string;
  from_uid: string;
  from_name: string;
  text: string;
  created_at: string;
}

export interface GoLinkPreview {
  url: string;
  title?: string;
  description?: string;
  site_name?: string;
  image_url?: string;
}

export interface GoWSEvent {
  type: string;
  channel_id?: string;
  channel_type?: number;
  from_uid?: string;
  target_uid?: string;
  payload?: any;
  ts?: number;
}
