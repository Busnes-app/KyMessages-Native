import React, { useState } from 'react';
import {
  Bell,
  BellOff,
  ChevronDown,
  ChevronRight,
  Hash,
  Lock,
  LogOut,
  Menu,
  Phone,
  Plus,
  Search,
  Settings as SettingsIcon,
  UserCheck,
  Video,
  X,
} from 'lucide-react';
import type { PushState } from '../../chat/push';
import type { CallState, ChatRoomSummary, LobbyGuest, WsStatus } from '../../chat/types';
import { initialsFor, sortRooms } from '../../chat/state';
import type { SessionUser } from '../../dto';
import { workspaceTitle } from '../../brand';
import { AppRail, type SuiteApp } from '../AppRail';
import { LicenseFooter, UserBlock, userDisplayName, userRoleLabel } from '../LicenseFooter';

interface ChatSidebarProps {
  appName?: string;
  appVersion?: string;
  tenantId?: string;
  tenantName: string;
  rooms: ChatRoomSummary[];
  activeRoomId: string | null;
  activeCalls?: Record<string, CallState>;
  lobbyByRoom?: Record<string, LobbyGuest[]>;
  suiteApps?: ReadonlyArray<SuiteApp>;
  wsStatus: WsStatus;
  mobileOpen: boolean;
  user?: SessionUser | null;
  creatingMeeting?: boolean;
  pushState?: PushState;
  pushBusy?: boolean;
  onTogglePush?: () => void;
  /** D11: whether notifications on this browser name the room; off unless the user chose it. */
  roomTitles?: boolean;
  onToggleRoomTitles?: () => void;
  onToggleMobile?: () => void;
  onCloseMobile: () => void;
  onSelectRoom: (roomId: string) => void;
  onOpenNewChannel: () => void;
  onOpenNewDM: () => void;
  onOpenSearch: () => void;
  onStartInstantMeeting?: () => void;
  onOpenSettings?: () => void;
  onLogout?: () => void;
}

const isMac =
  typeof navigator !== 'undefined' && /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent);
const SEARCH_SHORTCUT = isMac ? '⌘K' : 'Ctrl+K';

function statusLabel(status: WsStatus): string {
  switch (status) {
    case 'live':
      return 'Live';
    case 'connecting':
      return 'Connecting';
    case 'reconnecting':
      return 'Reconnecting';
    case 'revoked':
      return 'Signed out';
    case 'offline':
      return 'Offline';
    case 'unavailable':
      return 'Unavailable';
    case 'org_not_active':
      return 'Organization not active';
  }
}

function sumUnread(rooms: ChatRoomSummary[], activeRoomId: string | null): number {
  let total = 0;
  for (const r of rooms) {
    if (r.id !== activeRoomId && r.unread_count > 0) total += r.unread_count;
  }
  return total;
}

export const ChatSidebar: React.FC<ChatSidebarProps> = ({
  appName,
  appVersion,
  tenantId,
  tenantName,
  rooms,
  activeRoomId,
  activeCalls,
  lobbyByRoom,
  suiteApps = [],
  wsStatus,
  mobileOpen,
  user,
  creatingMeeting = false,
  pushState,
  pushBusy = false,
  onTogglePush,
  roomTitles = false,
  onToggleRoomTitles,
  onToggleMobile,
  onCloseMobile,
  onSelectRoom,
  onOpenNewChannel,
  onOpenNewDM,
  onOpenSearch,
  onStartInstantMeeting,
  onOpenSettings,
  onLogout,
}) => {
  const [channelsOpen, setChannelsOpen] = useState(true);
  const [meetingsOpen, setMeetingsOpen] = useState(true);
  const [dmsOpen, setDmsOpen] = useState(true);

  const channels = sortRooms(rooms.filter((r) => r.kind === 'channel'));
  const meetings = sortRooms(rooms.filter((r) => r.kind === 'meeting'));
  const dms = sortRooms(rooms.filter((r) => r.kind === 'dm'));

  const channelsUnread = sumUnread(channels, activeRoomId);
  const meetingsUnread = sumUnread(meetings, activeRoomId);
  const dmsUnread = sumUnread(dms, activeRoomId);

  const brandTitle = workspaceTitle(tenantName, tenantId, appName);

  const accountActions = (
    <>
      {onOpenSettings && (
        <button
          type="button"
          className="ky-icon-button"
          onClick={() => {
            onCloseMobile();
            onOpenSettings();
          }}
          title="Settings"
          aria-label="Settings"
        >
          <SettingsIcon size={16} aria-hidden="true" />
        </button>
      )}
      {onLogout && (
        <button
          type="button"
          className="ky-icon-button"
          onClick={onLogout}
          title="Sign out"
          aria-label="Sign out"
        >
          <LogOut size={16} aria-hidden="true" />
        </button>
      )}
    </>
  );

  const renderRoomBadges = (room: ChatRoomSummary, active: boolean) => {
    const unread = !active && room.unread_count > 0;
    const muted = room.notify_mode === 'mute';
    const call = activeCalls?.[room.id];
    const callCount = call && !call.ended ? call.peers.length : 0;
    const lobbyCount = lobbyByRoom?.[room.id]?.length ?? 0;

    return (
      <span className="chat-room-btn-right">
        {muted && (
          <span className="chat-muted-icon" title="Notifications muted">
            <BellOff size={11} aria-hidden="true" />
            <span className="sr-only"> muted</span>
          </span>
        )}
        {lobbyCount > 0 && (
          <span
            className="chat-lobby-pill"
            title={`${lobbyCount} ${lobbyCount === 1 ? 'guest' : 'guests'} waiting in lobby`}
          >
            <UserCheck size={10} aria-hidden="true" />
            <span>{lobbyCount}</span>
            <span className="sr-only"> waiting in lobby</span>
          </span>
        )}
        {callCount > 0 && (
          <span className="chat-live-call-pill" title={`${callCount} in active call`}>
            <Phone size={10} className="chat-live-call-icon" aria-hidden="true" />
            <span>{callCount}</span>
            <span className="sr-only"> in active call</span>
          </span>
        )}
        {unread && (
          <span className="chat-unread-pill">
            {room.unread_count}
            <span className="sr-only"> unread</span>
          </span>
        )}
      </span>
    );
  };

  const showPush =
    Boolean(onTogglePush) &&
    Boolean(pushState) &&
    pushState?.kind !== 'unsupported' &&
    pushState?.kind !== 'unavailable';

  return (
    <aside
      className={mobileOpen ? 'ky-sidebar chat-rail mobile-open' : 'ky-sidebar chat-rail'}
      aria-label="Workspace and conversations"
    >
      <div className="ky-mobile-head">
        <div className="chat-rail-head-start">
          <button
            type="button"
            className="ky-icon-button chat-mobile-menu-toggle"
            onClick={onToggleMobile ?? onCloseMobile}
            aria-label={mobileOpen ? 'Close room list' : 'Open room list'}
            aria-expanded={mobileOpen}
          >
            {mobileOpen ? <X size={16} aria-hidden="true" /> : <Menu size={16} aria-hidden="true" />}
          </button>
          <div className="ky-brand">
            <img src="/app-icon.png" width={28} height={28} alt="" />
            <span title={brandTitle}>{brandTitle}</span>
          </div>
        </div>
        <div className="chat-rail-head-end">
          <span
            className={`chat-conn ${wsStatus}`}
            aria-live="polite"
            title={`Connection: ${statusLabel(wsStatus)}`}
          >
            <span className="chat-conn-dot" aria-hidden="true" />
            <span className={wsStatus === 'live' ? 'chat-conn-label sr-only' : 'chat-conn-label'}>
              {statusLabel(wsStatus)}
            </span>
          </span>
          {user && <div className="ky-mobile-actions">{accountActions}</div>}
        </div>
      </div>

      <div className="chat-rail-body">
        <div className="chat-rail-actions">
          <button type="button" className="chat-search-trigger" onClick={onOpenSearch}>
            <span className="chat-search-trigger-left">
              <Search size={14} aria-hidden="true" />
              <span>Search</span>
            </span>
            <kbd className="chat-kbd">{SEARCH_SHORTCUT}</kbd>
          </button>
          {onStartInstantMeeting && (
            <button
              type="button"
              className="chat-meet-trigger"
              disabled={creatingMeeting}
              onClick={onStartInstantMeeting}
              title="Start an instant meeting with a shareable guest link"
            >
              <Video size={14} aria-hidden="true" />
              <span>Meet</span>
            </button>
          )}
        </div>

        <nav className="chat-rail-list chat-scroll" aria-label="Channels and direct messages">
          <section aria-labelledby="chat-channels-heading">
            <div className="chat-section-head">
              <button
                type="button"
                id="chat-channels-heading"
                className="chat-section-toggle"
                aria-expanded={channelsOpen}
                onClick={() => setChannelsOpen((o) => !o)}
              >
                {channelsOpen ? (
                  <ChevronDown size={13} aria-hidden="true" />
                ) : (
                  <ChevronRight size={13} aria-hidden="true" />
                )}
                <span className="chat-section-label">Channels</span>
                <span className="chat-section-count">{channels.length}</span>
                {!channelsOpen && channelsUnread > 0 && (
                  <span className="chat-unread-pill">{channelsUnread}</span>
                )}
              </button>
              <button
                type="button"
                className="chat-icon-btn"
                onClick={onOpenNewChannel}
                title="New channel"
                aria-label="New channel"
              >
                <Plus size={15} />
              </button>
            </div>

            {channelsOpen && (
              <div className="chat-room-group">
                {channels.length === 0 ? (
                  <p className="chat-rail-empty">No channels yet</p>
                ) : (
                  channels.map((room) => {
                    const active = room.id === activeRoomId;
                    const unread = !active && room.unread_count > 0;
                    return (
                      <button
                        key={room.id}
                        type="button"
                        className={`ky-nav-item chat-room-btn${active ? ' active' : ''}${unread ? ' unread' : ''}`}
                        aria-current={active ? 'page' : undefined}
                        onClick={() => {
                          onSelectRoom(room.id);
                          onCloseMobile();
                        }}
                      >
                        <span className="chat-room-btn-left">
                          {room.is_private ? (
                            <Lock size={14} className="chat-room-icon" aria-hidden="true" />
                          ) : (
                            <Hash size={14} className="chat-room-icon" aria-hidden="true" />
                          )}
                          <span className="chat-room-btn-name">{room.name || 'Untitled'}</span>
                        </span>
                        {renderRoomBadges(room, active)}
                      </button>
                    );
                  })
                )}
              </div>
            )}
          </section>

          {meetings.length > 0 && (
            <section aria-labelledby="chat-meetings-heading">
              <div className="chat-section-head">
                <button
                  type="button"
                  id="chat-meetings-heading"
                  className="chat-section-toggle"
                  aria-expanded={meetingsOpen}
                  onClick={() => setMeetingsOpen((o) => !o)}
                >
                  {meetingsOpen ? (
                    <ChevronDown size={13} aria-hidden="true" />
                  ) : (
                    <ChevronRight size={13} aria-hidden="true" />
                  )}
                  <span className="chat-section-label">Meetings</span>
                  <span className="chat-section-count">{meetings.length}</span>
                  {!meetingsOpen && meetingsUnread > 0 && (
                    <span className="chat-unread-pill">{meetingsUnread}</span>
                  )}
                </button>
              </div>

              {meetingsOpen && (
                <div className="chat-room-group">
                  {meetings.map((room) => {
                    const active = room.id === activeRoomId;
                    const unread = !active && room.unread_count > 0;
                    return (
                      <button
                        key={room.id}
                        type="button"
                        className={`ky-nav-item chat-room-btn${active ? ' active' : ''}${unread ? ' unread' : ''}`}
                        aria-current={active ? 'page' : undefined}
                        onClick={() => {
                          onSelectRoom(room.id);
                          onCloseMobile();
                        }}
                      >
                        <span className="chat-room-btn-left">
                          <Video size={14} className="chat-room-icon" aria-hidden="true" />
                          <span className="chat-room-btn-name">{room.name || 'Meeting'}</span>
                        </span>
                        {renderRoomBadges(room, active)}
                      </button>
                    );
                  })}
                </div>
              )}
            </section>
          )}

          <section aria-labelledby="chat-dms-heading">
            <div className="chat-section-head">
              <button
                type="button"
                id="chat-dms-heading"
                className="chat-section-toggle"
                aria-expanded={dmsOpen}
                onClick={() => setDmsOpen((o) => !o)}
              >
                {dmsOpen ? (
                  <ChevronDown size={13} aria-hidden="true" />
                ) : (
                  <ChevronRight size={13} aria-hidden="true" />
                )}
                <span className="chat-section-label">Direct messages</span>
                <span className="chat-section-count">{dms.length}</span>
                {!dmsOpen && dmsUnread > 0 && (
                  <span className="chat-unread-pill">{dmsUnread}</span>
                )}
              </button>
              <button
                type="button"
                className="chat-icon-btn"
                onClick={onOpenNewDM}
                title="New direct message"
                aria-label="New direct message"
              >
                <Plus size={15} />
              </button>
            </div>

            {dmsOpen && (
              <div className="chat-room-group">
                {dms.length === 0 ? (
                  <p className="chat-rail-empty">No direct messages yet</p>
                ) : (
                  dms.map((room) => {
                    const active = room.id === activeRoomId;
                    const unread = !active && room.unread_count > 0;
                    const label = room.name || 'Direct message';
                    return (
                      <button
                        key={room.id}
                        type="button"
                        className={`ky-nav-item chat-room-btn${active ? ' active' : ''}${unread ? ' unread' : ''}`}
                        aria-current={active ? 'page' : undefined}
                        onClick={() => {
                          onSelectRoom(room.id);
                          onCloseMobile();
                        }}
                      >
                        <span className="chat-room-btn-left">
                          <span className="chat-dm-avatar" aria-hidden="true">
                            {initialsFor(label)}
                          </span>
                          <span className="chat-room-btn-name">{label}</span>
                        </span>
                        {renderRoomBadges(room, active)}
                      </button>
                    );
                  })
                )}
              </div>
            )}
          </section>
        </nav>

        {showPush && pushState && (
          <div className="chat-push-row">
            <button
              type="button"
              className="ky-nav-item chat-push-btn"
              disabled={pushBusy || pushState.kind === 'denied'}
              onClick={onTogglePush}
              title={
                pushState.kind === 'enabled'
                  ? 'Desktop notifications enabled — click to disable'
                  : pushState.kind === 'denied'
                    ? 'Notifications are blocked in your browser settings'
                    : 'Enable desktop notifications'
              }
              aria-label={
                pushState.kind === 'enabled'
                  ? 'Disable desktop notifications'
                  : pushState.kind === 'denied'
                    ? 'Desktop notifications blocked in browser settings'
                    : 'Enable desktop notifications'
              }
              aria-pressed={pushState.kind === 'enabled'}
            >
              {pushState.kind === 'enabled' ? <Bell size={16} aria-hidden="true" /> : <BellOff size={16} aria-hidden="true" />}
              <span>{pushState.kind === 'enabled' ? 'Notifications on' : 'Notifications'}</span>
            </button>
            {onToggleRoomTitles && pushState.kind === 'enabled' && (
              <button
                type="button"
                className="ky-icon-button"
                onClick={onToggleRoomTitles}
                title={roomTitles ? 'Notifications name the room — click to hide it' : 'Notifications hide the room name — click to show it'}
                aria-label="Show room names in notifications"
                aria-pressed={roomTitles}
              >
                <Hash size={16} aria-hidden="true" />
              </button>
            )}
          </div>
        )}
      </div>

      <div className="ky-sidebar-foot">
        <AppRail apps={suiteApps} />
        {user && (
          <UserBlock
            name={userDisplayName(user)}
            role={userRoleLabel(user.role)}
            actions={accountActions}
          />
        )}
        <LicenseFooter version={appVersion} />
      </div>
    </aside>
  );
};
