import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Bot,
  Check,
  ChevronDown,
  Copy,
  Download,
  FileText,
  Hash,
  Loader2,
  Lock,
  MessageSquarePlus,
  Mic,
  MicOff,
  PanelRightClose,
  PanelRightOpen,
  Paperclip,
  Phone,
  PhoneOff,
  Search,
  Send,
  ShieldCheck,
  Video,
  X,
} from 'lucide-react';
import '../styles/chat.css';
import type { SessionUser } from '../dto';
import { adoptSignIn, type Mark } from '../localData';
import { sessionState, type Unavailable } from '../orgActive';
import {
  ChatRequestError,
  ChatSocket,
  createChannel,
  createInstantMeeting,
  createRoomGuestLink,
  decideRoomLobby,
  deleteMessage,
  editMessage,
  fetchBootstrap,
  fetchDirectoryUsers,
  fetchMessage,
  fetchMessageStates,
  fetchMessages,
  fetchRoomDetail,
  fetchRoomLobby,
  fetchRooms,
  joinRoomCall,
  leaveRoomCall,
  markRoomRead,
  newIdempotencyKey,
  deleteAttachment,
  listStagedAttachments,
  openDirectMessage,
  sendMessage,
  setReaction,
} from '../chat/client';
import { discardUploads, uploadEncryptedFile } from '../chat/files';
import { ciphertextSize, sealedIds, type FileDescriptor } from '../crypto/attachments';
import { Lightbox, SealedLightbox, previewable } from '../components/chat/Attachments';
import {
  applyReactionDelta,
  confirmsSend,
  formatDayDivider,
  isGroupedWithPrevious,
  mergeMessageBatch,
  forgetDeleted,
  rememberDeleted,
  replaceMessageHistory,
  resolvePending,
  sameCalendarDay,
  searchSignature,
  tombstone,
  upsertMessage,
} from '../chat/state';
import {
  disableBrowserPush,
  enableBrowserPush,
  syncExistingPushSubscription,
  roomTitlesInNotifications,
  setRoomTitlesInNotifications,
  type PushState,
} from '../chat/push';
import {
  DEFAULT_ATTACHMENT_LIMITS,
  LOCAL_SEND_PREFIX,
  attachmentUrl,
  formatBytes,
  withOpened,
  type CallSignalData,
  type CallState,
  type ChatAttachmentLimits,
  type ChatCurrentUser,
  type ChatDirectoryUser,
  type ChatMessage,
  type ChatMessagesPage,
  type ChatPushConfig,
  type ChatRoomDetail,
  type ChatRoomSummary,
  type LobbyGuest,
  type NotifyMode,
  type WsServerEvent,
  type WsStatus,
} from '../chat/types';
import { ChatSidebar } from '../components/chat/ChatSidebar';
import { MessageRow, attachmentSummary, attachmentView, editProvenance } from '../components/chat/MessageRow';
import { RoomDetailsDrawer, type DrawerTab } from '../components/chat/RoomDetailsDrawer';
import { addressTold, CreateChannelModal, FirstCallModal, rememberAddressTold, SearchModal, StartDMModal } from '../components/chat/ChatModals';
import { encryptionOff } from '../chat/keyring';
import { EncryptionIdentityGate, IdentityChangedBanner, useFirstTimeCover, useIdentityStatus, VerifyAnotherDevice } from '../components/chat/EncryptionIdentity';
import { BotDevices } from '../components/chat/BotDevices';
import { searchIndexFor } from '../chat/searchIndex';
import { callCrypto, changedMembers, checkRoomIdentities, dropUnsent, encryptionReadyFor, keyGeneration, keysArrivedFor, listUnsent, onEncryptionPending, onRoomKeys, openMessages, readUnsent, receiveRoomKeys, refuseUnsent, retryable, roomMemberLeft, saveUnsent, SignedOut, startE2EE } from '../chat/e2ee';
import { holdPage, releasePage, sendsHeld } from '../chat/leaveGuard';
import { canResend, isFresh, limitSend, lockSend, refused } from '../chat/unsentSends';
import { NoRecipient } from '../crypto/engine';
import { AddedSince, type UnsentMessage } from '../crypto/unsent';
import { CallAudioLayer, CallStage } from '../components/chat/CallStage';
import { HybridCallController, type HybridCallSnapshot } from '../rtc/hybridCall';
import { framesSupported, UNSUPPORTED_BROWSER } from '../rtc/callE2EE';
import { names, profile, workspaceTitle } from '../brand';
import { AppRail, type SuiteApp } from '../components/AppRail';
import { LegalFooter } from '../components/LegalFooter';
import { LicenseFooter } from '../components/LicenseFooter';

export interface ActiveCallSummary {
  roomId: string;
  roomName: string;
  participantCount: number;
  audio: boolean;
  onToggleAudio: () => void;
  onReturn: () => void;
  onLeave: () => void;
}

interface ChatProps {
  appName?: string;
  appVersion?: string;
  user?: SessionUser | null;
  suiteApps?: ReadonlyArray<SuiteApp>;
  isActive?: boolean;
  onOpenSettings?: () => void;
  onLogout?: () => void;
  /** A sign-out is under way: nothing new is sent, because it could be deleted unsent. */
  signingOut?: boolean;
  /** The session is over; `keep` when it only ran out, so this browser keeps what it stored. */
  onAuthRevoked?: (keep?: boolean, seen?: Mark) => void;
  onActiveCallChange?: (summary: ActiveCallSummary | null) => void;
  /** The socket is (or is no longer) closed as unavailable: App hides every signed-in view. */
  onUnavailableChange?: (unavailable: Unavailable) => void;
}

const CALL_UNAVAILABLE = 'The call ended because the service is temporarily unavailable.';

type ActiveModal = 'none' | 'new-channel' | 'new-dm' | 'search' | 'verify-device' | 'bots';

// What a row says about its encryption state; a retry replaces the row only when this changes.
const e2eeLabel = (m: ChatMessage) =>
  m.e2ee?.kind === 'failed' ? `failed:${m.e2ee.reason}` : m.e2ee?.kind === 'decrypted' ? `decrypted:${m.e2ee.trust ?? ''}` : m.e2ee?.kind ?? '';
// A read message whose files' key had not arrived: opened again only once the key to that files'
// session may have arrived since it was opened.
const filesRetry = (m: ChatMessage) =>
  m.e2ee?.kind === 'decrypted' && m.filesState?.gen !== undefined && keysArrivedFor(m.filesState.session, m.filesState.gen);

interface RoomMessageBucket {
  messages: ChatMessage[];
  hasMore: boolean;
  loaded: boolean;
  hasGapAfter?: boolean;
}

/** The newest stored message a list holds, whatever is missing before it. */
const newestSeq = (bucket: RoomMessageBucket | undefined): number =>
  (bucket?.messages ?? []).reduce((max, m) => (m.delivery.kind === 'synced' && m.seq > max ? m.seq : max), 0);

/** Runs fn once what was just set is on the page. */
const onceDrawn = (fn: () => void) => requestAnimationFrame(() => requestAnimationFrame(fn));

/** Pages of missed messages added to a list; a room that missed more starts again at its newest page. */
const CATCH_UP_PAGES = 5;

// `ready` holds the encrypted file's descriptor, key included; an `error` with an attachmentId is a
// staged upload whose key this tab never had (a reload, another tab), which can only be removed.
type StagedAttachment =
  | { kind: 'uploading'; localId: string; filename: string; sizeBytes: number; previewUrl?: string }
  | { kind: 'ready'; localId: string; file: FileDescriptor; previewUrl?: string }
  | { kind: 'error'; localId: string; filename: string; error: string; attachmentId?: string };

// A preview names its file by row, and shows only what that row offers now: it closes when the
// message, its room, the view of it or the file's place in it goes.
type LightboxTarget = { kind: 'plain' | 'sealed'; roomId: string; messageId: string; attachmentId: string };

const isMac =
  typeof navigator !== 'undefined' && /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent);
const SEARCH_HINT = isMac ? '⌘K' : 'Ctrl+K';

/** After this long "Connecting" says that it takes longer than usual, and offers Retry. */
const NEWCOMER_WAIT_MS = 10_000;

const E2EE_START_ERROR = 'Encryption could not start in this browser, so messages cannot be sent or read.';

export const Chat: React.FC<ChatProps> = ({
  appName,
  appVersion,
  user,
  suiteApps = [],
  isActive: shown = true,
  onOpenSettings,
  onLogout,
  signingOut = false,
  onAuthRevoked,
  onActiveCallChange,
  onUnavailableChange,
}) => {
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [bannerError, setBannerError] = useState('');
  // This browser's encryption device started: the identity screens may ask the server.
  const [e2eeReady, setE2eeReady] = useState(false);
  const [startFailed, setStartFailed] = useState(false);
  const identityGate = useIdentityStatus(e2eeReady);
  const identity = identityGate.gate;
  // The server lists no encryption identity for this person: they are about to be asked.
  const [newcomer, setNewcomer] = useState(false);
  const firstTime = useFirstTimeCover(identityGate, newcomer);
  const [slow, setSlow] = useState(false);
  useEffect(() => {
    if (!newcomer) return;
    const timer = setTimeout(() => setSlow(true), NEWCOMER_WAIT_MS);
    return () => clearTimeout(timer);
  }, [newcomer]);
  const [currentUser, setCurrentUser] = useState<ChatCurrentUser | null>(null);
  // Readiness follows the signed-in user's device, however it got running: the first start, a
  // retry after a failed one, or a replacement. Once it runs, the start-up error goes (only it).
  useEffect(() => {
    const userId = currentUser?.id;
    if (!userId) return;
    const check = () => {
      const ready = encryptionReadyFor(userId);
      setE2eeReady(ready);
      if (!ready) return;
      setStartFailed(false);
      setBannerError((b) => (b === E2EE_START_ERROR ? '' : b));
    };
    check();
    const offKeys = onRoomKeys(check);
    const offRetry = onEncryptionPending(check);
    return () => { offKeys(); offRetry(); };
  }, [currentUser?.id]);
  const [tenantId, setTenantId] = useState('');
  const [tenantName, setTenantName] = useState('');
  const [allowMeetingGuests, setAllowMeetingGuests] = useState(false);
  const title = workspaceTitle(tenantName, tenantId, appName);
  const [rooms, setRooms] = useState<ChatRoomSummary[]>([]);
  const [directory, setDirectory] = useState<ChatDirectoryUser[]>([]);
  const [activeRoomId, setActiveRoomId] = useState<string | null>(null);
  const [buckets, setBuckets] = useState<Record<string, RoomMessageBucket>>({});
  const [loadingMessages, setLoadingMessages] = useState(false);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [wsStatus, setWsStatus] = useState<WsStatus>('connecting');
  const [draftsByRoom, setDraftsByRoom] = useState<Record<string, string>>({});
  const [replyByRoom, setReplyByRoom] = useState<Record<string, ChatMessage | null>>({});
  const [stagedByRoom, setStagedByRoom] = useState<Record<string, StagedAttachment[]>>({});
  const [attachmentLimits, setAttachmentLimits] = useState<ChatAttachmentLimits>(DEFAULT_ATTACHMENT_LIMITS);
  const [lightboxAttachment, setLightboxAttachment] = useState<LightboxTarget | null>(null);
  const [dragActive, setDragActive] = useState(false);
  const [modal, setModal] = useState<ActiveModal>('none');
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [requestedDrawerTab, setRequestedDrawerTab] = useState<{ tab: DrawerTab; seq: number } | null>(null);
  const [roomDetail, setRoomDetail] = useState<ChatRoomDetail | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [mobileRailOpen, setMobileRailOpen] = useState(false);
  const [showJumpLatest, setShowJumpLatest] = useState(false);
  const [missedCount, setMissedCount] = useState(0);
  const [unreadDividerSeq, setUnreadDividerSeq] = useState<number | null>(null);
  const [highlightedSeq, setHighlightedSeq] = useState<number | null>(null);
  const [pendingJump, setPendingJump] = useState<{ roomId: string; seq: number } | null>(null);
  const [editTrigger, setEditTrigger] = useState<{ messageId: string; seq: number } | null>(null);
  const [srAnnouncement, setSrAnnouncement] = useState('');
  const [creatingGeneral, setCreatingGeneral] = useState(false);
  const [creatingMeeting, setCreatingMeeting] = useState(false);
  const [lobbyBusy, setLobbyBusy] = useState(false);
  // Map of roomId -> Map<userId, expiryTimestampMs>
  const [typingByRoom, setTypingByRoom] = useState<Record<string, Record<string, number>>>({});
  // Phase 3: hybrid calls, SFU availability, waiting room lobby, guest invite banner
  const [activeCalls, setActiveCalls] = useState<Record<string, CallState>>({});
  const [sfuAvailable, setSfuAvailable] = useState(false);
  const [lobbyByRoom, setLobbyByRoom] = useState<Record<string, LobbyGuest[]>>({});
  const [callSnap, setCallSnap] = useState<HybridCallSnapshot | null>(null);
  // Until a new person answered, nobody can write to them: the page stays out of sight, and
  // counts as not looked at, until then. A call's controls are never covered.
  const cover = callSnap ? null : firstTime;
  const isActive = shown && !cover;
  const [lostCall, setLostCall] = useState<{ roomId: string; video: boolean; why: string; left: boolean } | null>(null);
  const [callExpanded, setCallExpanded] = useState(false);
  const [joiningCall, setJoiningCall] = useState(false);
  // Before the first call in this browser: what a direct call shows the others (FirstCallModal).
  const [firstCall, setFirstCall] = useState<{ roomId: string; withVideo: boolean } | null>(null);
  const [guestLinkBanner, setGuestLinkBanner] = useState<{ roomId: string; url: string; copied: boolean } | null>(null);
  const [pushConfig, setPushConfig] = useState<ChatPushConfig>({ available: false, vapid_public_key: '' });
  const [pushState, setPushState] = useState<PushState>({ kind: 'unavailable' });
  const [roomTitles, setRoomTitles] = useState(false);
  useEffect(() => {
    void roomTitlesInNotifications().then(setRoomTitles, () => undefined);
  }, []);
  const [pushBusy, setPushBusy] = useState(false);

  const activeCallsRef = useRef(activeCalls);
  const callRevisionsRef = useRef<Record<string, number>>({});
  const socketRef = useRef<ChatSocket | null>(null);
  const callCtrlRef = useRef<HybridCallController | null>(null);
  const callJoinRef = useRef<{ roomId: string; signals: CallSignalData[] } | null>(null);
  // Raised each time the socket turns unavailable (endCallUnavailable).
  const unavailableEpochRef = useRef(0);
  const callStageRef = useRef<HTMLElement | null>(null);
  const timelineRef = useRef<HTMLDivElement | null>(null);
  const composerRef = useRef<HTMLTextAreaElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const previewUrlsRef = useRef<Set<string>>(new Set());
  const dragDepthRef = useRef(0);
  const stagedByRoomRef = useRef<Record<string, StagedAttachment[]>>({});
  const cancelledUploadsRef = useRef<Set<string>>(new Set());
  const uploadControllersRef = useRef<Map<string, AbortController>>(new Map());
  const nearBottomRef = useRef(true);
  const activeRoomIdRef = useRef<string | null>(null);
  const currentUserRef = useRef<ChatCurrentUser | null>(null);
  const signedInAs = useRef(user?.id);
  const bucketsRef = useRef<Record<string, RoomMessageBucket>>({});
  // Loaded rooms that may have missed messages since the one at `after`; `mark` counts the times.
  const behindRef = useRef<Record<string, { after: number; mark: number }>>({});
  const catchingUpRef = useRef(new Map<string, { divider: boolean }>());
  // Loaded rooms whose messages may have been edited or deleted while the socket was gone.
  const uncheckedRef = useRef(new Map<string, { running: boolean }>());
  const [connection, setConnection] = useState(0); // counts the times the socket said hello
  const interruptionsRef = useRef(0); // and the times it went or came back
  const historyLoadsRef = useRef(new Set<{ roomId: string; missed: boolean }>());
  const socketLiveRef = useRef(false);
  const memberTimerRef = useRef<number | undefined>(undefined);
  const pendingEdits = useRef(new Map<string, string>());
  const editReads = useRef<AbortController | undefined>(undefined);
  useEffect(() => {
    const ctrl = new AbortController();
    editReads.current = ctrl;
    return () => ctrl.abort();
  }, []);
  const roomsRef = useRef<ChatRoomSummary[]>([]);
  // This tab's sends the server has not confirmed, each kept in this browser if it could be.
  const openSendsRef = useRef(new Set<string>());
  useEffect(() => {
    const open = openSendsRef.current;
    return () => { for (const key of open) releasePage(key); };
  }, []);
  /** The send is confirmed or dismissed: nothing is kept of it any more. */
  const settleSend = useCallback((key: string) => {
    if (!openSendsRef.current.delete(key)) return;
    releasePage(key);
    void dropUnsent(key).catch(() => undefined); // sent again at the next start, and taken once
  }, []);
  useEffect(() => {
    // Whichever way the message arrives (the answer, the socket, a page of history).
    if (openSendsRef.current.size === 0) return;
    for (const b of Object.values(buckets)) {
      for (const m of b.messages) {
        if (m.ref && m.delivery.kind === 'synced' && m.sender_id === currentUserRef.current?.id) settleSend(m.ref);
      }
    }
  }, [buckets, settleSend]);
  // Kept messages for conversations this person is no longer in.
  const [strandedSends, setStrandedSends] = useState<UnsentMessage[]>([]);
  const drawerOpenRef = useRef(false);
  const highlightTimerRef = useRef<number | null>(null);
  // The room whose list is on its way to a message: until it is there, nothing else scrolls it.
  const jumpingRef = useRef<string | null>(null);
  const isActiveRef = useRef(isActive);
  const onAuthRevokedRef = useRef(onAuthRevoked);
  const onActiveCallChangeRef = useRef(onActiveCallChange);
  const onUnavailableChangeRef = useRef(onUnavailableChange);
  const pendingJumpRef = useRef(pendingJump);
  const callRoomIdRef = useRef<string | null>(null);

  activeRoomIdRef.current = activeRoomId;
  currentUserRef.current = currentUser;
  activeCallsRef.current = activeCalls;

  const updateCallState = useCallback((roomId: string, state: CallState | null) => {
    const next = { ...activeCallsRef.current };
    if (!state || state.ended || state.active === false || state.peers.length === 0) delete next[roomId];
    else next[roomId] = state;
    // Advance synchronously with the event, before a pending bootstrap can complete.
    callRevisionsRef.current[roomId] = (callRevisionsRef.current[roomId] ?? 0) + 1;
    activeCallsRef.current = next;
    setActiveCalls(next);
  }, []);

  // Search runs on this device: index every message as it is read, edited or deleted. Only
  // messages whose text or state changed since they were last indexed are written again.
  const indexedRef = useRef(new Map<string, string>());
  const forgetIndexed = useCallback((id: string | undefined) => {
    const user = currentUserRef.current;
    if (!id || !user) return;
    indexedRef.current.delete(id);
    void searchIndexFor(user.id)
      .then((index) => index.remove([id]))
      .catch(() => undefined);
  }, []);
  useEffect(() => {
    if (!currentUser) return;
    const changed: ChatMessage[] = [];
    for (const bucket of Object.values(buckets)) {
      for (const m of bucket.messages) {
        const sig = searchSignature(m);
        if (indexedRef.current.get(m.id) !== sig) {
          indexedRef.current.set(m.id, sig);
          changed.push(m);
        }
      }
    }
    if (changed.length === 0) return;
    void searchIndexFor(currentUser.id)
      .then((index) => index.put(changed))
      .catch(() => {
        // Search is best effort: a browser without IndexedDB still chats.
        for (const m of changed) indexedRef.current.delete(m.id);
      });
  }, [buckets, currentUser]);
  // A message whose key had not arrived (or whose device had not started) is opened again
  // when keys arrive.
  const reopen = useCallback((retry: ChatMessage[]) => {
    void openMessages(retry).then((list) => {
      const opened = new Map(list.map((m) => [m.id, m]));
      setBuckets((prev) => {
        let changed = false;
        const next: Record<string, RoomMessageBucket> = {};
        for (const [rid, b] of Object.entries(prev)) {
          next[rid] = {
            ...b,
            // Only fill in what is still unopened and not deleted: an edit or a deletion may
            // have landed meanwhile. Merge just what opening sets, so the row keeps its later
            // state (deletion, reactions, pins). A row still waiting takes the newer generation.
            // A late key can reveal a send's sealed ref: the one confirmation rule applies here too.
            messages: resolvePending(b.messages.map((m) => {
              const o = opened.get(m.id);
              if (!o || m.deleted_at || m.envelope !== o.envelope || (m.e2ee?.kind === 'decrypted' && !filesRetry(m))) return m;
              const gen = (e: ChatMessage['e2ee']) => (e && e.kind !== 'decrypted' ? e.gen : undefined);
              const filesSig = (x: ChatMessage) => (x.files ? 'files' : `${x.filesState?.reason ?? ''}\u0000${x.filesState?.gen ?? ''}`);
              if (e2eeLabel(m) === e2eeLabel(o) && gen(m.e2ee) === gen(o.e2ee) && filesSig(m) === filesSig(o)) return m;
              changed = true;
              return withOpened(m, o);
            })),
          };
        }
        return changed ? next : prev;
      });
    });
  }, []);
  useEffect(
    () =>
      onRoomKeys(() => {
        const retry = Object.values(bucketsRef.current).flatMap((b) =>
          b.messages.filter((m) => m.e2ee?.kind === 'waiting' || (m.e2ee?.kind === 'failed' && retryable(m.e2ee.reason)) || filesRetry(m)),
        );
        if (retry.length > 0) reopen(retry);
      }),
    [reopen],
  );
  // Keys (or the device's start) can land between a message's open and its display, when no row
  // was there to retry: a waiting or retryable row opened before the latest generation is opened again.
  useEffect(() => {
    const now = keyGeneration();
    const stale = Object.values(buckets).flatMap((b) =>
      b.messages.filter((m) => {
        const e = m.e2ee;
        const again = e?.kind === 'waiting' || (e?.kind === 'failed' && retryable(e.reason));
        if (filesRetry(m)) return true;
        return again && e.gen !== undefined && e.gen < now;
      }),
    );
    if (stale.length > 0) reopen(stale);
  }, [buckets, reopen]);
  bucketsRef.current = buckets;
  roomsRef.current = rooms;
  stagedByRoomRef.current = stagedByRoom;
  drawerOpenRef.current = drawerOpen;
  isActiveRef.current = isActive;
  onAuthRevokedRef.current = onAuthRevoked;
  onActiveCallChangeRef.current = onActiveCallChange;
  onUnavailableChangeRef.current = onUnavailableChange;
  pendingJumpRef.current = pendingJump;
  callRoomIdRef.current = callSnap?.roomId ?? null;

  useEffect(() => {
    const urls = previewUrlsRef.current;
    const controllers = uploadControllersRef.current;
    const cancelled = cancelledUploadsRef.current;
    return () => {
      for (const [id, ctrl] of controllers) {
        cancelled.add(id);
        ctrl.abort();
      }
      controllers.clear();
      forgetDeleted();
      for (const u of urls) {
        URL.revokeObjectURL(u);
      }
      urls.clear();
    };
  }, []);

  // Rebuild the tray from the server once per room: a reload or another tab may have left
  // staged uploads that still count against the pending quota. Their keys never left the tab that
  // encrypted them, so here they can only be removed.
  const stagedFetchedRef = useRef<Set<string>>(new Set());
  // Uploads of messages this browser kept, whichever tab sends them.
  const keptUploadsRef = useRef<Set<string>>(new Set());
  useEffect(() => {
    if (!activeRoomId || stagedFetchedRef.current.has(activeRoomId)) return;
    const roomId = activeRoomId;
    stagedFetchedRef.current.add(roomId);
    listStagedAttachments(roomId)
      .then((list) => {
        setStagedByRoom((prev) => {
          const current = prev[roomId] ?? [];
          // Uploads this tab holds: its chips, and those named by its own sends still unconfirmed.
          const unsent = (bucketsRef.current[roomId]?.messages ?? []).flatMap((m) => (m.delivery.kind !== 'synced' ? sealedIds(m.files ?? []) : []));
          const known = new Set([
            ...unsent,
            ...keptUploadsRef.current,
            ...current.flatMap((item) => (item.kind === 'ready' ? sealedIds([item.file]) : item.kind === 'error' && item.attachmentId ? [item.attachmentId] : [])),
          ]);
          const restored: StagedAttachment[] = list
            .filter((a) => !known.has(a.id))
            .map((a) => ({
              kind: 'error',
              localId: a.id,
              filename: a.filename,
              attachmentId: a.id,
              error: 'Uploaded in another tab or before a reload; remove it',
            }));
          return restored.length ? { ...prev, [roomId]: [...restored, ...current] } : prev;
        });
      })
      .catch(() => {
        stagedFetchedRef.current.delete(roomId);
      });
  }, [activeRoomId]);

  const lightbox = useMemo(() => {
    if (!lightboxAttachment) return null;
    const { kind, roomId, messageId, attachmentId } = lightboxAttachment;
    const source = buckets[roomId]?.messages.find((m) => m.id === messageId);
    if (activeRoomId !== roomId || !rooms.some((r) => r.id === roomId) || !source || source.deleted_at) return null;
    const view = attachmentView(source);
    if (kind === 'sealed') {
      const file = view.sealed.find((f) => f.attachment_id === attachmentId && previewable(f));
      return file ? { kind, file } : null;
    }
    const attachment = view.plain.find((a) => a.id === attachmentId);
    return attachment ? { kind, attachment } : null;
  }, [lightboxAttachment, activeRoomId, rooms, buckets]);
  useEffect(() => {
    if (lightboxAttachment && !lightbox) setLightboxAttachment(null);
  }, [lightboxAttachment, lightbox]);

  useEffect(() => {
    if (!lightboxAttachment) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setLightboxAttachment(null);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [lightboxAttachment]);

  const activeRoom = useMemo(
    () => rooms.find((r) => r.id === activeRoomId) ?? null,
    [rooms, activeRoomId],
  );

  const activeBucket = activeRoomId ? buckets[activeRoomId] : undefined;
  const activeMessages = activeBucket?.messages ?? [];
  const draft = activeRoomId ? draftsByRoom[activeRoomId] ?? '' : '';
  const replyTo = activeRoomId ? replyByRoom[activeRoomId] ?? null : null;
  const activeStaged = activeRoomId ? stagedByRoom[activeRoomId] ?? [] : [];
  const hasUploadingAttachments = activeStaged.some((item) => item.kind === 'uploading');
  const readyStagedAttachments = activeStaged
    .filter((item): item is Extract<StagedAttachment, { kind: 'ready' }> => item.kind === 'ready')
    .map((item) => item.file);

  const setActiveDraft = useCallback((value: string) => {
    const rid = activeRoomIdRef.current;
    if (!rid) return;
    setDraftsByRoom((prev) => ({ ...prev, [rid]: value }));
  }, []);

  const setActiveReplyTo = useCallback((target: ChatMessage | null) => {
    const rid = activeRoomIdRef.current;
    if (!rid) return;
    setReplyByRoom((prev) => ({ ...prev, [rid]: target }));
  }, []);

  const directoryById = useMemo(
    () => new Map(directory.map((u) => [u.id, u])),
    [directory],
  );

  const lastSentReadSeqRef = useRef<Record<string, number>>({});
  const pendingReadSeqRef = useRef<Record<string, number>>({});
  const readCursorTimersRef = useRef<Record<string, number>>({});

  const noteReadCursorSynced = useCallback((roomId: string, seq: number) => {
    if (seq <= 0) return;
    if (seq > (lastSentReadSeqRef.current[roomId] ?? 0)) {
      lastSentReadSeqRef.current[roomId] = seq;
    }
    if ((pendingReadSeqRef.current[roomId] ?? 0) <= seq) {
      delete pendingReadSeqRef.current[roomId];
      const timer = readCursorTimersRef.current[roomId];
      if (timer !== undefined) {
        window.clearTimeout(timer);
        delete readCursorTimersRef.current[roomId];
      }
    }
  }, []);

  const flushReadCursor = useCallback(async (roomId: string) => {
    const timer = readCursorTimersRef.current[roomId];
    if (timer !== undefined) {
      window.clearTimeout(timer);
      delete readCursorTimersRef.current[roomId];
    }
    const seq = pendingReadSeqRef.current[roomId] ?? 0;
    delete pendingReadSeqRef.current[roomId];
    const sent = lastSentReadSeqRef.current[roomId] ?? 0;
    if (seq <= 0 || seq <= sent) return;
    lastSentReadSeqRef.current[roomId] = seq;
    try {
      const updated = await markRoomRead(roomId, seq);
      if (updated > (lastSentReadSeqRef.current[roomId] ?? 0)) {
        lastSentReadSeqRef.current[roomId] = updated;
      }
      setRooms((prev) =>
        prev.map((r) =>
          r.id === roomId
            ? {
                ...r,
                last_read_seq: Math.max(r.last_read_seq, updated),
                unread_count: Math.max(0, r.last_seq - Math.max(r.last_read_seq, updated)),
              }
            : r,
        ),
      );
    } catch {
      // Non-fatal; roll back optimistic watermark if nothing newer superseded it.
      if (lastSentReadSeqRef.current[roomId] === seq) {
        lastSentReadSeqRef.current[roomId] = sent;
      }
    }
  }, []);

  const flushAllReadCursors = useCallback(() => {
    for (const rid of Object.keys(pendingReadSeqRef.current)) {
      void flushReadCursor(rid);
    }
  }, [flushReadCursor]);

  const syncReadCursor = useCallback(
    (roomId: string, seq: number, immediate = false) => {
      if (seq <= 0) return;
      const sent = lastSentReadSeqRef.current[roomId] ?? 0;
      const pending = pendingReadSeqRef.current[roomId] ?? 0;
      if (seq <= Math.max(sent, pending)) return;
      pendingReadSeqRef.current[roomId] = seq;
      if (immediate) {
        void flushReadCursor(roomId);
        return;
      }
      if (readCursorTimersRef.current[roomId] === undefined) {
        readCursorTimersRef.current[roomId] = window.setTimeout(() => {
          delete readCursorTimersRef.current[roomId];
          void flushReadCursor(roomId);
        }, 1500);
      }
    },
    [flushReadCursor],
  );

  useEffect(() => {
    const onVisibilityChange = () => {
      if (document.visibilityState === 'hidden') flushAllReadCursors();
    };
    const onPageHide = () => flushAllReadCursors();
    document.addEventListener('visibilitychange', onVisibilityChange);
    window.addEventListener('pagehide', onPageHide);
    return () => {
      document.removeEventListener('visibilitychange', onVisibilityChange);
      window.removeEventListener('pagehide', onPageHide);
      flushAllReadCursors();
    };
  }, [flushAllReadCursors]);

  /** Whether the list holds everything up to the room's newest message: only then may its read mark move. */
  const isCurrent = useCallback((roomId: string) => {
    const bucket = bucketsRef.current[roomId];
    return Boolean(bucket?.loaded && !bucket.hasGapAfter && !behindRef.current[roomId]);
  }, []);

  /** Nothing is read while the page is out of sight, whatever moved it (a scroll, a resize, news). */
  const readToNewest = useCallback(
    (roomId: string) => {
      if (isActiveRef.current && isCurrent(roomId)) syncReadCursor(roomId, newestSeq(bucketsRef.current[roomId]));
    },
    [isCurrent, syncReadCursor],
  );

  const scrollToBottom = useCallback(() => {
    const el = timelineRef.current;
    if (el) {
      el.scrollTop = el.scrollHeight;
    }
    nearBottomRef.current = true;
    jumpingRef.current = null;
    setShowJumpLatest(false);
    setMissedCount(0);
    const rid = activeRoomIdRef.current;
    if (rid) readToNewest(rid);
  }, [readToNewest]);

  const highlightAndScrollSeq = useCallback((seq: number): boolean => {
    const root = timelineRef.current;
    if (!root) return false;
    const target = root.querySelector<HTMLElement>(`[data-seq="${seq}"]`);
    if (!target) return false;
    const reduceMotion =
      typeof window !== 'undefined' && window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    target.scrollIntoView({ behavior: reduceMotion ? 'auto' : 'smooth', block: 'center' });
    setHighlightedSeq(seq);
    if (highlightTimerRef.current) window.clearTimeout(highlightTimerRef.current);
    highlightTimerRef.current = window.setTimeout(() => {
      setHighlightedSeq(null);
      jumpingRef.current = null; // where the reader is now, the scroll position says
    }, 1900);
    return true;
  }, []);

  /** Reads a page; when the socket was not there all the while, its messages may have changed unseen. */
  const fetchPage = useCallback(async (roomId: string, opts: Parameters<typeof fetchMessages>[1]) => {
    const before = interruptionsRef.current;
    const page = await fetchMessages(roomId, opts);
    if (before !== interruptionsRef.current || !socketLiveRef.current) uncheckedRef.current.set(roomId, { running: false });
    return page;
  }, []);

  const jumpToMessageSeq = useCallback(
    async (roomId: string, seq: number) => {
      jumpingRef.current = roomId;
      const run = catchingUpRef.current.get(roomId);
      if (run) run.divider = false;
      if (highlightAndScrollSeq(seq)) return;
      try {
        const page = await fetchPage(roomId, { before: seq + 25, limit: 50 });
        if (activeRoomIdRef.current !== roomId) return;
        let hasGap = false;
        setBuckets((prev) => {
          const existing = prev[roomId]?.messages ?? [];
          const syncedExisting = existing.filter((m) => m.delivery.kind === 'synced');
          const minExistingSeq = syncedExisting.length > 0 ? syncedExisting[0].seq : 0;
          const maxPageSeq = page.messages.length > 0 ? page.messages[page.messages.length - 1].seq : 0;
          const minPageSeq = page.messages.length > 0 ? page.messages[0].seq : 0;
          const isContiguous =
            syncedExisting.length === 0 ||
            (maxPageSeq >= minExistingSeq - 1 && minPageSeq <= syncedExisting[syncedExisting.length - 1].seq + 1);
          hasGap = !isContiguous && syncedExisting.length > 0;
          return {
            ...prev,
            [roomId]: isContiguous
              ? {
                  messages: mergeMessageBatch(existing, page.messages),
                  hasMore: prev[roomId]?.hasMore || page.has_more,
                  loaded: true,
                  hasGapAfter: prev[roomId]?.hasGapAfter ?? false,
                }
              : {
                  messages: replaceMessageHistory(existing, page.messages),
                  hasMore: page.has_more,
                  loaded: true,
                  hasGapAfter: true,
                },
          };
        });
        if (hasGap) {
          setShowJumpLatest(true);
        }
        requestAnimationFrame(() => {
          requestAnimationFrame(() => {
            if (!highlightAndScrollSeq(seq)) {
              jumpingRef.current = null;
              setBannerError('Referenced message is no longer available.');
            }
          });
        });
      } catch {
        jumpingRef.current = null;
        setBannerError('Could not load referenced message.');
      }
    },
    [fetchPage, highlightAndScrollSeq],
  );

  const refreshRoomsList = useCallback(async () => {
    try {
      const next = await fetchRooms();
      setRooms(next);
    } catch {
      // Keep current list on transient failure.
    }
  }, []);

  /** quiet: for the identity check alone, with the panel closed; the next event asks again. */
  const refreshRoomDetail = useCallback(async (roomId: string, quiet = false) => {
    if (!quiet) setLoadingDetail(true);
    try {
      const detail = await fetchRoomDetail(roomId);
      if (activeRoomIdRef.current === roomId) {
        setRoomDetail(detail);
        // A reader who never sends still sees a member's identity change.
        checkRoomIdentities(roomId);
      }
    } catch (e) {
      if (!quiet) setBannerError(e instanceof Error ? e.message : 'Could not load room details');
    } finally {
      if (!quiet) setLoadingDetail(false);
    }
  }, []);

  /** The members changed: at once for the open panel, else once for a burst of changes. */
  const membersChanged = useCallback(
    (roomId: string) => {
      if (activeRoomIdRef.current !== roomId) return;
      if (drawerOpenRef.current) {
        void refreshRoomDetail(roomId);
        return;
      }
      if (memberTimerRef.current !== undefined) return;
      memberTimerRef.current = window.setTimeout(() => {
        memberTimerRef.current = undefined;
        const active = activeRoomIdRef.current;
        if (active) void refreshRoomDetail(active, !drawerOpenRef.current);
      }, 500);
    },
    [refreshRoomDetail],
  );
  useEffect(() => () => window.clearTimeout(memberTimerRef.current), []);

  /** Shows a room at its newest messages, or at the first unread one. */
  const showNewest = useCallback(
    (roomId: string, divider: boolean) => {
      const el = timelineRef.current;
      if (!el || activeRoomIdRef.current !== roomId || pendingJumpRef.current?.roomId === roomId || jumpingRef.current === roomId) return;
      const first = divider ? el.querySelector<HTMLElement>('.chat-unread-divider') : null;
      if (first) {
        first.scrollIntoView({ behavior: 'auto', block: 'center' });
        nearBottomRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
        if (!nearBottomRef.current) {
          setShowJumpLatest(true);
          return;
        }
      }
      el.scrollTop = el.scrollHeight;
      nearBottomRef.current = true;
      setShowJumpLatest(false);
      readToNewest(roomId);
    },
    [readToNewest],
  );

  /** From here on a loaded room may miss messages; it stays so until catchUpRoom has run. */
  const markBehind = useCallback((roomId: string) => {
    for (const load of historyLoadsRef.current) if (load.roomId === roomId) load.missed = true;
    const bucket = bucketsRef.current[roomId];
    if (!bucket?.loaded || bucket.hasGapAfter) return;
    const known = behindRef.current[roomId];
    if (known) known.mark++;
    else behindRef.current[roomId] = { after: newestSeq(bucket), mark: 0 };
  }, []);

  /** Loads what a room behind missed, in order; it is current again once nothing newer is left. Returns what it read. */
  const catchUpRoom = useCallback(
    async (roomId: string, divider = false): Promise<ChatMessage[]> => {
      const read: ChatMessage[] = [];
      const running = catchingUpRef.current.get(roomId);
      if (running) {
        running.divider ||= divider;
        return read;
      }
      const run = { divider };
      catchingUpRef.current.set(roomId, run);
      const signal = editReads.current?.signal;
      let pages = 0;
      let failures = 0;
      let found = false;
      try {
        for (let behind = behindRef.current[roomId]; behind && !signal?.aborted; behind = behindRef.current[roomId]) {
          const { after, mark } = behind;
          const restart = after === 0 || pages >= CATCH_UP_PAGES;
          let page: ChatMessagesPage;
          try {
            page = await fetchPage(roomId, restart ? { limit: 50, primary: true } : { after, limit: 100 });
          } catch (e) {
            if (signal?.aborted || (e instanceof ChatRequestError && (e.status === 403 || e.status === 404))) return read;
            if (++failures >= 3) {
              // Still behind: the next connection, message or visit tries again.
              if (activeRoomIdRef.current === roomId) setBannerError('Could not load the newest messages');
              return read;
            }
            await new Promise((r) => setTimeout(r, 1000 * 2 ** (failures - 1)));
            continue;
          }
          // The history was loaded again, or a jump left it, meanwhile.
          if (behindRef.current[roomId] !== behind) continue;
          failures = 0;
          read.push(...page.messages);
          const newest = page.messages.at(-1)?.seq ?? 0;
          found ||= newest > after;
          setBuckets((prev) => {
            const current = prev[roomId];
            if (!current?.loaded || current.hasGapAfter) return prev;
            const messages = restart
              ? replaceMessageHistory(current.messages, page.messages)
              : mergeMessageBatch(current.messages, page.messages);
            // What arrived live after the page was read stays.
            const live = restart ? current.messages.filter((m) => m.delivery.kind === 'synced' && m.seq > newest) : [];
            return {
              ...prev,
              [roomId]: { ...current, messages: mergeMessageBatch(messages, live), hasMore: restart ? page.has_more : current.hasMore },
            };
          });
          behind.after = Math.max(after, newest);
          pages = restart ? 0 : pages + 1;
          if (!restart && page.has_more) continue;
          if (!socketLiveRef.current) break; // more may be missed until the socket is back
          if (behind.mark === mark) delete behindRef.current[roomId];
        }
      } finally {
        catchingUpRef.current.delete(roomId);
      }
      onceDrawn(() => {
        if (activeRoomIdRef.current !== roomId || bucketsRef.current[roomId]?.hasGapAfter) return;
        if (run.divider) showNewest(roomId, true);
        else if (nearBottomRef.current && jumpingRef.current !== roomId) {
          if (isActiveRef.current && document.visibilityState === 'visible') scrollToBottom();
        } else if (found) setShowJumpLatest(true);
      });
      return read;
    },
    [fetchPage, scrollToBottom, showNewest],
  );

  /** One stored message by ID, from the primary; undefined when it is gone or cannot be read now. */
  const readRow = useCallback(async (roomId: string, id: string): Promise<ChatMessage | undefined> => {
    const signal = editReads.current?.signal;
    for (let attempt = 0; attempt < 3 && !signal?.aborted; attempt++) {
      try {
        const deadline = AbortSignal.timeout(8_000);
        const row = await fetchMessage(roomId, id, signal ? AbortSignal.any([signal, deadline]) : deadline);
        return signal?.aborted ? undefined : row;
      } catch (e) {
        if (signal?.aborted || (e instanceof ChatRequestError && (e.status === 403 || e.status === 404))) return undefined;
        if (attempt < 2) await new Promise((r) => setTimeout(r, 1000 * 2 ** attempt));
      }
    }
    return undefined;
  }, []);

  // Read slim edits from the primary. Keep the invalidation until an in-flight history page
  // installs the affected row, without inserting rows outside the visible history slice.
  // False when the message in the list could not be read.
  const refetchRow = useCallback(
    async (roomId: string, id?: string) => {
      if (!id) {
        markBehind(roomId);
        void catchUpRoom(roomId);
        return true;
      }
      if (!bucketsRef.current[roomId]?.messages.some((m) => m.id === id)) {
        forgetIndexed(id);
        const pending = pendingEdits.current;
        pending.delete(id);
        pending.set(id, roomId);
        if (pending.size > 1000) {
          const oldest = pending.keys().next().value;
          if (oldest !== undefined) pending.delete(oldest);
        }
        return true;
      }
      const row = await readRow(roomId, id);
      if (!row) return false;
      setBuckets((prev) => {
        const current = prev[roomId];
        if (!current?.messages.some((m) => m.id === id)) return prev;
        return { ...prev, [roomId]: { ...current, messages: upsertMessage(current.messages, row) } };
      });
      return true;
    },
    [catchUpRoom, forgetIndexed, markBehind, readRow],
  );

  /** Asks what became of the messages held in a room while the socket was gone: deleted ones go, edited ones are read again. */
  const checkHeld = useCallback(
    async (roomId: string) => {
      const check = uncheckedRef.current.get(roomId);
      if (!check || check.running) return;
      check.running = true;
      const signal = editReads.current?.signal;
      const valid = () => !signal?.aborted && uncheckedRef.current.get(roomId) === check;
      try {
        let complete = true;
        const held = (bucketsRef.current[roomId]?.messages ?? []).filter((m) => m.delivery.kind === 'synced' && !m.deleted_at).reverse();
        let answered = held.length === 0; // nothing about any of them: the user is not in the room for now
        for (let i = 0; i < held.length; i += 50) {
          const part = new Map(held.slice(i, i + 50).map((m) => [m.id, m]));
          const states = await fetchMessageStates([...part.keys()]);
          if (!valid()) return;
          answered ||= states.length > 0;
          const gone = new Set(states.filter((s) => s.deleted).map((s) => s.id));
          if (gone.size > 0) {
            const at = Date.now();
            for (const id of gone) {
              forgetIndexed(id);
              rememberDeleted(id, at);
            }
            setBuckets((prev) => {
              const current = prev[roomId];
              if (!current) return prev;
              return { ...prev, [roomId]: { ...current, messages: current.messages.map((m) => (gone.has(m.id) && !m.deleted_at ? tombstone(m, at) : m)) } };
            });
          }
          for (const s of states) {
            if (s.deleted || s.edited_at <= (part.get(s.id)?.edited_at ?? 0)) continue;
            if (!(await refetchRow(roomId, s.id))) complete = false;
            if (!valid()) return;
          }
        }
        if (complete && answered) uncheckedRef.current.delete(roomId);
      } catch {
        // Not checked yet: the next connection, visit or change of the list asks again.
      } finally {
        check.running = false;
      }
    },
    [forgetIndexed, refetchRow],
  );

  // Once drawn, so that the check sees every message that is in the open room's list by then.
  useEffect(() => {
    if (activeRoomId && activeBucket?.loaded && socketLiveRef.current) void checkHeld(activeRoomId);
  }, [activeBucket, activeRoomId, checkHeld, connection]);

  const loadRoomHistory = useCallback(
    async (roomId: string, hasUnreadDivider = false) => {
      setLoadingMessages(true);
      setBannerError('');
      const load = { roomId, missed: false };
      historyLoadsRef.current.add(load);
      try {
        const page = await fetchPage(roomId, { limit: 50 });
        setBuckets((prev) => {
          const prevBucket = prev[roomId];
          const messages = prevBucket?.hasGapAfter
            ? replaceMessageHistory(prevBucket.messages, page.messages)
            : mergeMessageBatch(prevBucket?.messages ?? [], page.messages);
          return {
            ...prev,
            [roomId]: {
              messages,
              hasMore: page.has_more,
              loaded: true,
              hasGapAfter: false,
            },
          };
        });
        delete behindRef.current[roomId];
        // A message came, or the socket went, while the page was on its way: ask for what followed it.
        if (load.missed || !socketLiveRef.current) {
          behindRef.current[roomId] = { after: page.messages.at(-1)?.seq ?? 0, mark: 0 };
          if (activeRoomIdRef.current === roomId) void catchUpRoom(roomId, hasUnreadDivider);
        }
        onceDrawn(() => showNewest(roomId, hasUnreadDivider));
      } catch (e) {
        if (activeRoomIdRef.current === roomId) {
          setBannerError(e instanceof Error ? e.message : 'Could not load messages');
        }
      } finally {
        historyLoadsRef.current.delete(load);
        setLoadingMessages(false);
      }
    },
    [catchUpRoom, fetchPage, showNewest],
  );

  /** The socket is down, or up again: every loaded room may have missed messages, and so may every load under way. */
  const markAllBehind = useCallback(() => {
    interruptionsRef.current++;
    for (const roomId of Object.keys(bucketsRef.current)) {
      markBehind(roomId);
      uncheckedRef.current.set(roomId, { running: false });
    }
    for (const load of historyLoadsRef.current) load.missed = true;
  }, [markBehind]);

  useEffect(() => {
    for (const [id, roomId] of pendingEdits.current) {
      if (buckets[roomId]?.messages.some((m) => m.id === id)) {
        pendingEdits.current.delete(id);
        void refetchRow(roomId, id);
      }
    }
  }, [buckets, refetchRow]);

  /** A new message, from the socket or, for one too long for it, read by its ID. */
  const messageArrived = useCallback(
    (roomId: string, incoming: ChatMessage) => {
      const isOpen = activeRoomIdRef.current === roomId;
      const held = bucketsRef.current[roomId];
      const gap = Boolean(held?.hasGapAfter);
      if (gap || (!held?.loaded && !isOpen)) {
        for (const load of historyLoadsRef.current) if (load.roomId === roomId) load.missed = true;
      }
      setBuckets((prev) => {
        const current = prev[roomId];
        if (!current?.loaded && !isOpen) return prev;
        // If the user is viewing a non-contiguous historical jump slice, keep it
        // untouched until they click "Jump to latest" so we never create a silent gap.
        if (current?.hasGapAfter) return prev;
        return {
          ...prev,
          [roomId]: {
            messages: upsertMessage(current?.messages ?? [], incoming),
            hasMore: current?.hasMore ?? false,
            hasGapAfter: false,
            loaded: current?.loaded ?? false,
          },
        };
      });
      // Clear typing state for sender immediately on message receipt.
      setTypingByRoom((prev) => {
        const roomTyping = prev[roomId];
        if (!roomTyping || !(incoming.sender_id in roomTyping)) return prev;
        const copy = { ...roomTyping };
        delete copy[incoming.sender_id];
        return { ...prev, [roomId]: copy };
      });

      const isViewing =
        isActiveRef.current && (typeof document === 'undefined' || document.visibilityState === 'visible') && isOpen;
      const isSelf = incoming.sender_id === currentUserRef.current?.id;
      const markAsReadNow = isSelf || (isViewing && nearBottomRef.current && isCurrent(roomId));

      setRooms((prev) =>
        prev.map((r) => {
          if (r.id !== roomId) return r;
          const nextLastSeq = Math.max(r.last_seq, incoming.seq);
          const nextReadSeq = markAsReadNow ? Math.max(r.last_read_seq, incoming.seq) : r.last_read_seq;
          return {
            ...r,
            last_seq: nextLastSeq,
            last_read_seq: nextReadSeq,
            unread_count: Math.max(0, nextLastSeq - nextReadSeq),
          };
        }),
      );

      if (isViewing && !isSelf) {
        setSrAnnouncement(`${incoming.sender_name || 'Member'}: ${incoming.body}`);
      }

      if (isSelf) {
        // CreateMessage already advances the sender's read cursor server-side.
        noteReadCursorSynced(roomId, incoming.seq);
      } else if (markAsReadNow) {
        syncReadCursor(roomId, incoming.seq);
      }
      if (isViewing && nearBottomRef.current && !gap) {
        requestAnimationFrame(scrollToBottom);
      } else if (isViewing && !isSelf) {
        setShowJumpLatest(true);
        setMissedCount((c) => c + 1);
      }
    },
    [isCurrent, noteReadCursorSynced, scrollToBottom, syncReadCursor],
  );

  const handleWsEvent = useCallback(
    (event: WsServerEvent) => {
      switch (event.kind) {
        case 'hello': {
          // The server sends this connection every event from here on.
          markAllBehind();
          setConnection((n) => n + 1);
          const open = activeRoomIdRef.current;
          if (!open) return;
          if (behindRef.current[open]) void catchUpRoom(open);
          else if (![...historyLoadsRef.current].some((l) => l.roomId === open) && !bucketsRef.current[open]?.loaded) void loadRoomHistory(open);
          membersChanged(open);
          return;
        }
        case 'pong':
          return;
        case 'auth.revoked':
          setBannerError('Your session has been revoked. Please sign in again.');
          onAuthRevokedRef.current?.();
          return;
        case 'unavailable':
          return; // a hint: the socket's status (set by this event or by close code 1013) acts
        case 'to_device':
          receiveRoomKeys();
          return;
        case 'message.new': {
          if (event.message) {
            messageArrived(event.roomId, event.message);
            // An earlier try to catch up failed.
            if (behindRef.current[event.roomId] && activeRoomIdRef.current === event.roomId) void catchUpRoom(event.roomId);
            return;
          }
          // Too long for the socket. Until it is here, nothing after it may move the read mark.
          const { roomId, messageId } = event;
          markBehind(roomId);
          void (async () => {
            const read = activeRoomIdRef.current === roomId ? await catchUpRoom(roomId) : [];
            const row = read.find((m) => m.id === messageId) ?? (messageId ? await readRow(roomId, messageId) : undefined);
            if (row) messageArrived(roomId, row);
            else void refreshRoomsList();
          })();
          return;
        }
        case 'message.edit': {
          // Not loaded here: the indexed copy is out of date, so drop it (re-indexed when viewed).
          if (!bucketsRef.current[event.roomId]) forgetIndexed(event.message?.id ?? event.messageId);
          if (event.refetch || !event.message) {
            void refetchRow(event.roomId, event.messageId);
            return;
          }
          const edited = event.message;
          setBuckets((prev) => {
            const current = prev[event.roomId];
            if (!current) return prev;
            return {
              ...prev,
              [event.roomId]: {
                ...current,
                messages: upsertMessage(current.messages, edited),
              },
            };
          });
          return;
        }
        case 'message.delete': {
          forgetIndexed(event.messageId);
          // Remembered even when the message is not loaded here, so a page or response still on
          // its way never shows it again.
          const at = event.deletedAt ?? Date.now();
          rememberDeleted(event.messageId, at);
          setBuckets((prev) => {
            const current = prev[event.roomId];
            if (!current) return prev;
            return {
              ...prev,
              [event.roomId]: {
                ...current,
                messages: current.messages.map((m) => (m.id === event.messageId ? tombstone(m, at) : m)),
              },
            };
          });
          return;
        }
        case 'reaction.set': {
          setBuckets((prev) => {
            const current = prev[event.roomId];
            if (!current) return prev;
            return {
              ...prev,
              [event.roomId]: {
                ...current,
                messages: applyReactionDelta(
                  current.messages,
                  event.messageId,
                  event.userId,
                  event.emoji,
                  event.added,
                ),
              },
            };
          });
          return;
        }
        case 'room.member': {
          const self = event.userId === currentUserRef.current?.id;
          // Every send lists the room's devices afresh; a departure also starts a new session.
          if (event.action === 'removed') roomMemberLeft(event.roomId);
          if (self && event.action === 'removed') {
            markBehind(event.roomId); // should they come back
            uncheckedRef.current.set(event.roomId, { running: false });
            updateCallState(event.roomId, null);
            setRooms((prev) => prev.filter((r) => r.id !== event.roomId));
            if (activeRoomIdRef.current === event.roomId) {
              setActiveRoomId(null);
              setDrawerOpen(false);
            }
            return;
          }
          if (self) void refreshRoomsList();
          membersChanged(event.roomId);
          return;
        }
        case 'room.updated': {
          if (!event.room) {
            void refreshRoomsList();
            return;
          }
          const updated = event.room;
          setRooms((prev) =>
            prev.map((r) => (r.id === updated.id ? { ...r, name: updated.name, topic: updated.topic } : r)),
          );
          setRoomDetail((prev) => (prev?.room.id === updated.id ? { ...prev, room: updated } : prev));
          return;
        }
        case 'room.closed': {
          updateCallState(event.roomId, null);
          setRooms((prev) =>
            prev.map((r) => (r.id === event.roomId ? { ...r, closed_at: r.closed_at ?? Date.now() } : r)),
          );
          if (activeRoomIdRef.current === event.roomId && drawerOpenRef.current) {
            void refreshRoomDetail(event.roomId);
          }
          return;
        }
        case 'typing': {
          if (event.userId === currentUserRef.current?.id) return;
          setTypingByRoom((prev) => {
            const current = { ...(prev[event.roomId] ?? {}) };
            if (event.active) {
              current[event.userId] = Date.now() + 4500;
            } else {
              delete current[event.userId];
            }
            return { ...prev, [event.roomId]: current };
          });
          return;
        }
        case 'read.sync': {
          noteReadCursorSynced(event.roomId, event.lastReadSeq);
          setRooms((prev) =>
            prev.map((r) =>
              r.id === event.roomId
                ? {
                    ...r,
                    last_read_seq: Math.max(r.last_read_seq, event.lastReadSeq),
                    unread_count: Math.max(0, r.last_seq - Math.max(r.last_read_seq, event.lastReadSeq)),
                  }
                : r,
            ),
          );
          return;
        }
        case 'call.state': {
          const st = event.state;
          const isEnded = Boolean(st.ended || st.active === false);
          updateCallState(st.room_id, st);
          callCtrlRef.current?.handleCallState(st);
          if (isEnded && callRoomIdRef.current === st.room_id) {
            callCtrlRef.current?.dispose();
            callCtrlRef.current = null;
            setCallSnap(null);
            setCallExpanded(false);
          }
          return;
        }
        case 'call.signal': {
          const join = callJoinRef.current;
          if (join?.roomId === event.roomId) {
            if (join.signals.length < 128) join.signals.push(event.signal);
          } else if (!callCtrlRef.current?.isRoomRouted()) {
            void callCtrlRef.current?.handleSignal(event.signal);
          }
          return;
        }
        case 'call.migrate': {
          if (!callCtrlRef.current?.isRoomRouted()) void callCtrlRef.current?.handleMigrate(event.migrate);
          return;
        }
        case 'lobby.knock': {
          const g = event.guest;
          setLobbyByRoom((prev) => {
            const list = prev[event.roomId] ?? [];
            const filtered = list.filter((x) => x.guest_id !== g.guest_id);
            if (g.status !== 'waiting') {
              return { ...prev, [event.roomId]: filtered };
            }
            return { ...prev, [event.roomId]: [...filtered, g] };
          });
          return;
        }
        case 'lobby.decision': {
          if (event.roomId && event.guestId) {
            setLobbyByRoom((prev) => {
              const list = prev[event.roomId!];
              if (!list) return prev;
              return { ...prev, [event.roomId!]: list.filter((x) => x.guest_id !== event.guestId) };
            });
          }
          return;
        }
        default: {
          const _exhaustive: never = event;
          void _exhaustive;
        }
      }
    },
    [catchUpRoom, forgetIndexed, loadRoomHistory, markAllBehind, markBehind, membersChanged, messageArrived, noteReadCursorSynced, readRow, refetchRow, refreshRoomDetail, refreshRoomsList, updateCallState],
  );

  // Initial bootstrap + WebSocket connection.
  useEffect(() => {
    let cancelled = false;
    // A suite link (POST /api/suite/chat) opens the app on #dm=<user id>; read it before the
    // room hash replaces it.
    const dmTarget = window.location.hash.match(/^#dm=([A-Za-z0-9_-]{1,128})$/)?.[1];
    // Somebody else has signed in in another tab: this one leaves, and what is stored here is theirs.
    const somebodyElse = (id: string) => {
      const mine = signedInAs.current ?? currentUserRef.current?.id;
      if (mine === undefined || mine === id) return false;
      onAuthRevokedRef.current?.(true);
      return true;
    };
    const init = async () => {
      try {
        const [boot, users] = await Promise.all([
          fetchBootstrap(() => ({ calls: activeCallsRef.current, revisions: callRevisionsRef.current })),
          fetchDirectoryUsers().catch(() => [] as ChatDirectoryUser[]),
        ]);
        if (cancelled || somebodyElse(boot.user.id)) return;
        // Start this browser's encryption device before any room's messages are opened.
        if (!encryptionOff()) void startE2EE(boot.user.id).then(() => {
          if (!cancelled) setE2eeReady(true);
        }, (e: unknown) => {
          if (cancelled) return;
          const failed = () => { setStartFailed(true); setBannerError(E2EE_START_ERROR); };
          if (e instanceof SignedOut) {
            void sessionState().then(({ state, mark }) => {
              if (cancelled) return;
              if (state === 'ended' || state === 'expired') onAuthRevokedRef.current?.(state === 'expired', mark);
              else failed(); // another tab signed in, for example: the reconnect starts it
            });
          } else if (!encryptionReadyFor(boot.user.id)) failed();
        });
        setCurrentUser(boot.user);
        setNewcomer(!boot.encryption_set_up);
        setTenantId(boot.tenant?.id || '');
        setTenantName(boot.tenant?.display_name || '');
        setAllowMeetingGuests(Boolean(boot.tenant?.allow_meeting_guests));
        for (const r of boot.rooms) noteReadCursorSynced(r.id, r.last_read_seq);
        setRooms(boot.rooms);
        setDirectory(users);
        setSfuAvailable(boot.rtc.sfu_available);
        setAttachmentLimits(boot.attachments);
        setPushConfig(boot.push);
        void syncExistingPushSubscription(boot.push).then((state) => {
          if (!cancelled) setPushState(state);
        });
        const callMap: Record<string, CallState> = {};
        for (const [rid, c] of Object.entries(boot.active_calls)) {
          if (!c.ended && c.active !== false && c.peers.length > 0) callMap[rid] = c;
        }
        activeCallsRef.current = callMap;
        setActiveCalls(callMap);
        if (boot.rooms.length > 0) {
          const queryRoom = new URLSearchParams(window.location.search).get('room');
          const hashMatch = window.location.hash.match(/^#room=([^&]+)/);
          let hashRoom: string | null = null;
          if (hashMatch) {
            try {
              hashRoom = decodeURIComponent(hashMatch[1]);
            } catch {
              hashRoom = null;
            }
          }
          const requestedRoom = hashRoom || queryRoom;
          const matched = requestedRoom ? boot.rooms.find((r) => r.id === requestedRoom) : undefined;
          setActiveRoomId(matched ? matched.id : boot.rooms[0].id);
        }
        if (dmTarget) {
          try {
            const { room } = await openDirectMessage(dmTarget);
            if (cancelled) return;
            await refreshRoomsList();
            setActiveRoomId(room.id);
          } catch (e) {
            if (!cancelled) setBannerError(e instanceof Error ? e.message : 'Could not open direct message');
          }
        }
      } catch (e) {
        if (!cancelled) {
          setLoadError(e instanceof Error ? e.message : 'Could not connect to chat');
        }
      } finally {
        if (!cancelled) setLoading(false);
      }
    };
    void init();

    const sock = new ChatSocket({
      sessionState,
      onSignedOut: (ended, mark) => {
        if (!cancelled) onAuthRevokedRef.current?.(!ended, mark);
      },
      onStatus: (status) => {
        if (cancelled) return;
        socketLiveRef.current = status === 'live';
        if (status !== 'live') markAllBehind();
        setWsStatus(status);
      },
      onEvent: (ev) => {
        if (!cancelled) handleWsEvent(ev);
      },
      onReconnect: () => {
        if (cancelled) return;
        void (async () => {
          try {
            const boot = await fetchBootstrap(() => ({ calls: activeCallsRef.current, revisions: callRevisionsRef.current }));
            if (cancelled) return;
            if (somebodyElse(boot.user.id)) return;
            adoptSignIn(boot.user.id);
            // Mail may have arrived while offline, or the device may not have started.
            if (!encryptionOff()) void startE2EE(boot.user.id).then(receiveRoomKeys, () => undefined);
            for (const r of boot.rooms) noteReadCursorSynced(r.id, r.last_read_seq);
            setRooms(boot.rooms);
            const callMap: Record<string, CallState> = {};
            for (const [rid, c] of Object.entries(boot.active_calls)) {
              if (!c.ended && c.active !== false && c.peers.length > 0) callMap[rid] = c;
            }
            activeCallsRef.current = callMap;
            setActiveCalls(callMap);
            const activeCallRoom = callRoomIdRef.current;
            const myUid = currentUserRef.current?.id;
            if (activeCallRoom && myUid && !callCtrlRef.current?.isRoomRouted()) {
              const serverCall = callMap[activeCallRoom];
              const stillJoined = Boolean(serverCall?.peers.some((p) => p.user_id === myUid));
              if (!stillJoined) {
                callCtrlRef.current?.dispose();
                callCtrlRef.current = null;
                setCallSnap(null);
                setCallExpanded(false);
                setBannerError('Call connection was interrupted while offline — click Join to rejoin.');
              }
            }
          } catch {
            void refreshRoomsList();
          }
        })();
      },
    });
    socketRef.current = sock;
    sock.connect();

    return () => {
      cancelled = true;
      if (highlightTimerRef.current) window.clearTimeout(highlightTimerRef.current);
      callJoinRef.current = null;
      callCtrlRef.current?.dispose();
      callCtrlRef.current = null;
      sock.close();
      socketRef.current = null;
    };
  }, [handleWsEvent, markAllBehind, refreshRoomsList]);

  // Periodically expire stale typing indicators.
  useEffect(() => {
    const timer = setInterval(() => {
      const now = Date.now();
      setTypingByRoom((prev) => {
        let changed = false;
        const next: Record<string, Record<string, number>> = {};
        for (const [roomId, entries] of Object.entries(prev)) {
          const active: Record<string, number> = {};
          for (const [uid, exp] of Object.entries(entries)) {
            if (exp > now) active[uid] = exp;
            else changed = true;
          }
          if (Object.keys(active).length > 0) next[roomId] = active;
        }
        return changed ? next : prev;
      });
    }, 1500);
    return () => clearInterval(timer);
  }, []);

  // Close chat modals when navigating to Settings/Admin, and preserve unread divider when returning.
  useEffect(() => {
    if (!isActive) {
      setModal('none');
      return;
    }
    const rid = activeRoomIdRef.current;
    if (!rid) return;
    const room = roomsRef.current.find((r) => r.id === rid);
    if (room && room.unread_count > 0) {
      setUnreadDividerSeq((prev) => (prev === null ? room.last_read_seq : prev));
      setShowJumpLatest(true);
      return;
    }
    if (nearBottomRef.current) readToNewest(rid);
  }, [isActive, readToNewest]);

  // Global keyboard shortcuts (Cmd/Ctrl+K for Search, Esc to dismiss drawers/reply).
  useEffect(() => {
    if (!isActive) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setModal((m) => (m === 'search' ? 'none' : 'search'));
      } else if (e.key === 'Escape' && modal === 'none') {
        if (mobileRailOpen) setMobileRailOpen(false);
        else if (drawerOpen) setDrawerOpen(false);
        else if (replyTo) setActiveReplyTo(null);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [isActive, modal, mobileRailOpen, drawerOpen, replyTo, setActiveReplyTo]);

  // Load room history when switching active room.
  useEffect(() => {
    if (!activeRoomId) return;
    setShowJumpLatest(false);
    setMissedCount(0);
    jumpingRef.current = null;

    const entering = roomsRef.current.find((r) => r.id === activeRoomId);
    const hasUnreadDivider = Boolean(entering && entering.unread_count > 0 && entering.last_read_seq > 0);
    if (hasUnreadDivider && entering) {
      setUnreadDividerSeq(entering.last_read_seq);
    } else {
      setUnreadDividerSeq(null);
    }

    // Re-fit composer height for the newly selected room's draft.
    if (composerRef.current) {
      composerRef.current.style.height = 'auto';
      composerRef.current.style.height = `${Math.min(composerRef.current.scrollHeight, 144)}px`;
    }

    const existing = bucketsRef.current[activeRoomId];
    if (!existing?.loaded) {
      void loadRoomHistory(activeRoomId, hasUnreadDivider);
    } else {
      if (behindRef.current[activeRoomId]) void catchUpRoom(activeRoomId, hasUnreadDivider);
      else readToNewest(activeRoomId);
      if (pendingJumpRef.current?.roomId !== activeRoomId) {
        requestAnimationFrame(() => {
          const el = timelineRef.current;
          if (!el) return;
          if (hasUnreadDivider) {
            const divider = el.querySelector<HTMLElement>('.chat-unread-divider');
            if (divider) {
              divider.scrollIntoView({ behavior: 'auto', block: 'center' });
              nearBottomRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
              return;
            }
          }
          el.scrollTop = el.scrollHeight;
          nearBottomRef.current = true;
        });
      }
    }
    void fetchRoomLobby(activeRoomId)
      .then((guests) => {
        setLobbyByRoom((prev) => ({ ...prev, [activeRoomId]: guests }));
      })
      .catch(() => {
        // Non-meeting rooms or transient failures simply show empty lobby.
      });
    return () => {
      void flushReadCursor(activeRoomId);
    };
  }, [activeRoomId, catchUpRoom, flushReadCursor, loadRoomHistory, readToNewest]);

  // The members, for the open panel and to say above the messages whose identity changed.
  useEffect(() => {
    if (activeRoomId && (drawerOpenRef.current || e2eeReady)) void refreshRoomDetail(activeRoomId, !drawerOpenRef.current);
  }, [activeRoomId, e2eeReady, refreshRoomDetail]);

  // Fulfill pending search-result message jump once target room messages render.
  useEffect(() => {
    if (!pendingJump || pendingJump.roomId !== activeRoomId) return;
    if (!activeBucket?.loaded) return;
    const { roomId, seq } = pendingJump;
    setPendingJump(null);
    jumpingRef.current = roomId;
    requestAnimationFrame(() => {
      void jumpToMessageSeq(roomId, seq);
    });
  }, [pendingJump, activeRoomId, activeBucket?.loaded, activeMessages.length, jumpToMessageSeq]);

  const handleLoadOlder = async () => {
    if (!activeRoomId || loadingOlder || !activeBucket?.hasMore) return;
    const oldest = activeBucket.messages.find((m) => m.delivery.kind === 'synced');
    if (!oldest) return;
    const timeline = timelineRef.current;
    const prevScrollHeight = timeline?.scrollHeight ?? 0;
    const prevScrollTop = timeline?.scrollTop ?? 0;
    setLoadingOlder(true);
    try {
      const page = await fetchPage(activeRoomId, { before: oldest.seq, limit: 50 });
      setBuckets((prev) => ({
        ...prev,
        [activeRoomId]: {
          ...prev[activeRoomId],
          messages: mergeMessageBatch(prev[activeRoomId]?.messages ?? [], page.messages),
          hasMore: page.has_more,
          loaded: true,
        },
      }));
      requestAnimationFrame(() => {
        if (timeline) {
          timeline.scrollTop = prevScrollTop + (timeline.scrollHeight - prevScrollHeight);
        }
      });
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not load older messages');
    } finally {
      setLoadingOlder(false);
    }
  };

  const releasePreviewUrl = useCallback((url?: string) => {
    if (!url) return;
    if (previewUrlsRef.current.has(url)) {
      URL.revokeObjectURL(url);
      previewUrlsRef.current.delete(url);
    }
  }, []);

  const removeStagedAttachment = useCallback(
    (roomId: string, localId: string) => {
      const existing = (stagedByRoomRef.current[roomId] ?? []).find((item) => item.localId === localId);
      if (existing && existing.kind === 'ready') {
        discardUploads([existing.file]);
      } else if (existing?.kind === 'error' && existing.attachmentId) {
        void deleteAttachment(existing.attachmentId).catch(() => {
          // Best-effort cleanup; orphan sweep also expires abandoned uploads.
        });
      } else {
        cancelledUploadsRef.current.add(localId);
        const ctrl = uploadControllersRef.current.get(localId);
        if (ctrl) {
          uploadControllersRef.current.delete(localId);
          ctrl.abort();
        }
      }
      setStagedByRoom((prev) => {
        const current = prev[roomId] ?? [];
        const target = current.find((item) => item.localId === localId);
        if (target && target.kind !== 'error') {
          releasePreviewUrl(target.previewUrl);
        }
        return {
          ...prev,
          [roomId]: current.filter((item) => item.localId !== localId),
        };
      });
    },
    [releasePreviewUrl],
  );

  const uploadFilesForRoom = useCallback(
    (roomId: string, files: File[]) => {
      if (files.length === 0 || !attachmentLimits.available) return;
      const room = roomsRef.current.find((r) => r.id === roomId);
      if (room?.closed_at) return;

      const existingCount = (stagedByRoomRef.current[roomId] ?? []).filter((item) => item.kind !== 'error').length;
      const availableSlots = Math.max(0, attachmentLimits.max_per_message - existingCount);
      if (availableSlots === 0) {
        setBannerError(`You can attach up to ${attachmentLimits.max_per_message} files per message.`);
        return;
      }

      const accepted = files.slice(0, availableSlots);
      if (files.length > availableSlots) {
        setBannerError(`Only the first ${availableSlots} file(s) were added (max ${attachmentLimits.max_per_message} per message).`);
      }

      for (const file of accepted) {
        const localId = newIdempotencyKey();
        // The server limit applies to the ciphertext.
        if (ciphertextSize(file.size) > attachmentLimits.max_upload_bytes) {
          setStagedByRoom((prev) => ({
            ...prev,
            [roomId]: [
              ...(prev[roomId] ?? []),
              {
                kind: 'error',
                localId,
                filename: file.name || 'file',
                error: `Exceeds ${formatBytes(attachmentLimits.max_upload_bytes)} limit`,
              },
            ],
          }));
          continue;
        }

        // The composer never decodes the picked file itself: it shows the bounded, re-encoded
        // thumbnail made (after its header is checked) for the upload, once there is one.
        let previewUrl: string | undefined;
        const showPreview = (thumb: Blob) => {
          if (!(stagedByRoomRef.current[roomId] ?? []).some((item) => item.localId === localId)) return;
          previewUrl = URL.createObjectURL(thumb);
          previewUrlsRef.current.add(previewUrl);
          const url = previewUrl;
          setStagedByRoom((prev) => ({
            ...prev,
            [roomId]: (prev[roomId] ?? []).map((item) => (item.localId === localId && item.kind !== 'error' ? { ...item, previewUrl: url } : item)),
          }));
        };

        setStagedByRoom((prev) => ({
          ...prev,
          [roomId]: [
            ...(prev[roomId] ?? []),
            {
              kind: 'uploading',
              localId,
              filename: file.name || 'file',
              sizeBytes: file.size,
              previewUrl,
            },
          ],
        }));

        const controller = new AbortController();
        uploadControllersRef.current.set(localId, controller);

        void uploadEncryptedFile(roomId, file, controller.signal, showPreview)
          .then((sealed) => {
            uploadControllersRef.current.delete(localId);
            let cleanedOrphan = false;
            const cleanupOrphan = () => {
              if (cleanedOrphan) return;
              cleanedOrphan = true;
              releasePreviewUrl(previewUrl);
              discardUploads([sealed]);
            };
            if (cancelledUploadsRef.current.delete(localId)) {
              cleanupOrphan();
              return;
            }
            setStagedByRoom((prev) => {
              const list = prev[roomId] ?? [];
              const exists = list.some((item) => item.localId === localId);
              if (!exists) {
                cleanupOrphan();
                return prev;
              }
              return {
                ...prev,
                [roomId]: list.map((item) =>
                  item.localId === localId ? { kind: 'ready', localId, file: sealed, previewUrl } : item,
                ),
              };
            });
          })
          .catch((e) => {
            uploadControllersRef.current.delete(localId);
            cancelledUploadsRef.current.delete(localId);
            releasePreviewUrl(previewUrl);
            const msg = e instanceof Error ? e.message : 'Upload failed';
            setStagedByRoom((prev) => {
              const list = prev[roomId] ?? [];
              if (!list.some((item) => item.localId === localId)) return prev;
              return {
                ...prev,
                [roomId]: list.map((item) =>
                  item.localId === localId
                    ? { kind: 'error', localId, filename: file.name || 'file', error: msg }
                    : item,
                ),
              };
            });
          });
      }
    },
    [attachmentLimits, releasePreviewUrl],
  );

  /** Shows an unsent message in its room, replacing the copy of an earlier attempt. */
  const showUnsent = (m: UnsentMessage, delivery: ChatMessage['delivery']): ChatMessage | undefined => {
    const me = currentUserRef.current;
    if (!me) return undefined;
    const row: ChatMessage = {
      id: `${LOCAL_SEND_PREFIX}${m.key}`,
      tenant_id: 'default',
      room_id: m.room_id,
      seq: Number.MAX_SAFE_INTEGER,
      sender_id: me.id,
      sender_name: me.display_name || me.username,
      reply_to_id: m.reply_to_id,
      encoding: 'e2ee_room_v1',
      e2ee: { kind: 'decrypted' },
      body: m.body,
      created_at: m.sent_at,
      reactions: [],
      attachments: [],
      ...(m.files.length > 0 ? { files: m.files } : {}),
      delivery,
    };
    setBuckets((prev) => {
      const current = prev[m.room_id] ?? { messages: [], hasMore: false, loaded: false };
      const cleaned = current.messages.filter(
        (x) => !(x.delivery.kind !== 'synced' && x.delivery.idempotencyKey === m.key),
      );
      // Its message may have arrived already.
      return { ...prev, [m.room_id]: { ...current, messages: resolvePending([...cleaned, row]) } };
    });
    return row;
  };

  const failSend = (m: UnsentMessage, error: string) => {
    setBuckets((prev) => {
      const current = prev[m.room_id];
      if (!current) return prev;
      return {
        ...prev,
        [m.room_id]: {
          ...current,
          messages: current.messages.map((x) =>
            x.delivery.kind !== 'synced' && x.delivery.idempotencyKey === m.key
              ? { ...x, delivery: { kind: 'failed', idempotencyKey: m.key, error } }
              : x,
          ),
        },
      };
    });
  };

  const memberName = (id: string) => {
    const u = directory.find((d) => d.id === id);
    return u?.display_name || u?.username || 'a member';
  };

  const deliver = async (m: UnsentMessage, row: ChatMessage) => {
    const { key, room_id: roomId } = m;
    try {
      const confirmed = await limitSend((signal) => sendMessage({
        roomId,
        body: m.body,
        replyToId: m.reply_to_id,
        files: m.files,
        idempotencyKey: key,
        unsent: m,
        signal,
      }));
      // Only the message sealing this send's key confirms it; any other answer leaves it failed.
      if (!confirmsSend(row, confirmed)) {
        const error = 'The server did not confirm this message.';
        failSend(m, error);
        await refuseUnsent(key, error).catch(() => undefined);
        return;
      }
      settleSend(key);
      if (confirmed.seq > newestSeq(bucketsRef.current[roomId]) + 1) {
        // Others wrote before it, and none of that is here yet: should the connection go now, only
        // this place in the list says so.
        markBehind(roomId);
        if (activeRoomIdRef.current === roomId && behindRef.current[roomId]) void catchUpRoom(roomId);
      }
      setBuckets((prev) => {
        const current = prev[roomId] ?? { messages: [], hasMore: false, loaded: false };
        return { ...prev, [roomId]: { ...current, messages: upsertMessage(current.messages, confirmed) } };
      });
      setRooms((prev) =>
        prev.map((r) =>
          r.id === roomId
            ? {
                ...r,
                last_seq: Math.max(r.last_seq, confirmed.seq),
                last_read_seq: Math.max(r.last_read_seq, confirmed.seq),
                unread_count: 0,
              }
            : r,
        ),
      );
      noteReadCursorSynced(roomId, confirmed.seq);
      await dropUnsent(key).catch(() => undefined); // before a tab waiting for the lock looks
    } catch (e) {
      const error = e instanceof AddedSince
        ? `Since you wrote this, ${memberName(e.userId)} was added to this conversation. Check who is in it before you send this.`
        : e instanceof NoRecipient && e.why === 'new' && e.userId
        ? `This message can’t reach ${memberName(e.userId)} yet: they haven’t finished setting up ${names.chat}. It stays here. Send it again once they have.`
        : e instanceof NoRecipient && e.userId
        ? `The encryption identity of ${memberName(e.userId)} changed. Accept the new identity at the top of this conversation, then send this again.`
        : e instanceof Error ? e.message : 'Send failed';
      failSend(m, error);
      if (e instanceof NoRecipient && e.why === 'changed' && e.userId) membersChanged(roomId); // the banner this names
      // Refused is an answer: after a reload it waits for Retry. Anything else (the page going
      // away included) leaves the message as it was kept.
      if (refused(e)) await refuseUnsent(key, error).catch(() => undefined);
    }
  };

  const dispatchSend = async (
    roomId: string,
    body: string,
    replyToId: string | undefined,
    clientKey: string,
    files: FileDescriptor[] = [],
  ) => {
    const me = currentUserRef.current;
    if (!me) return;
    const m: UnsentMessage = {
      key: clientKey,
      room_id: roomId,
      room_name: roomsRef.current.find((r) => r.id === roomId)?.name ?? '',
      body,
      ...(replyToId ? { reply_to_id: replyToId } : {}),
      files,
      sent_at: Date.now(),
    };
    const row = showUnsent(m, { kind: 'sending', idempotencyKey: clientKey });
    if (!row) return;
    requestAnimationFrame(scrollToBottom);
    openSendsRef.current.add(clientKey);
    // Until a copy is kept (or for good, if it can't be) leaving the page would lose the message.
    holdPage(clientKey);
    await lockSend(me.id, clientKey, async () => {
      await saveUnsent(m).then(() => releasePage(clientKey), () => undefined);
      await deliver(m, row);
    });
  };

  /** Why a message from before a reload must not go out by itself now. */
  const resendBlocked = async (m: UnsentMessage): Promise<string | undefined> => {
    const room = roomsRef.current.find((r) => r.id === m.room_id);
    if (!room) return 'You are no longer in this conversation.';
    if (room.closed_at) return 'This conversation is closed.';
    if (m.error) return m.error;
    if (!isFresh(m.sent_at) || !canResend()) return 'The page was closed before it was sent.';
    // Whether anyone was added since is judged as it is encrypted (UnsentMessages.meantFor).
    if (!m.members) return 'The page was closed before it was encrypted. Check who is in this conversation before you send this.';
    try {
      const changed = await changedMembers(m.room_id);
      if (changed.length === 0) return undefined;
      return `The encryption identity of ${memberName(changed[0])} changed. Check it before you send this.`;
    } catch (e) {
      return e instanceof Error ? e.message : 'Send failed';
    }
  };

  // Messages this browser kept because an earlier page never saw them confirmed.
  const restoredFor = useRef<string | undefined>(undefined); // set while they are being read, too
  const [restoreFailed, setRestoreFailed] = useState(false);
  useEffect(() => {
    const me = currentUser?.id;
    if (!me || loading || !e2eeReady || restoreFailed || restoredFor.current === me) return;
    restoredFor.current = me;
    const unread = () => { // they stay kept; the person can have them read again
      if (restoredFor.current !== me) return;
      restoredFor.current = undefined;
      setRestoreFailed(true);
    };
    void (async () => {
      const kept = await listUnsent();
      const inRooms = kept.filter((m) => roomsRef.current.some((r) => r.id === m.room_id) && !openSendsRef.current.has(m.key));
      setStrandedSends(kept.filter((m) => !roomsRef.current.some((r) => r.id === m.room_id)));
      // Their uploads belong to them, so the tray does not offer them for removal.
      const theirs = new Set(kept.flatMap((m) => sealedIds(m.files)));
      keptUploadsRef.current = theirs;
      setStagedByRoom((prev) => Object.fromEntries(Object.entries(prev).map(([id, list]) =>
        [id, list.filter((i) => !(i.kind === 'error' && i.attachmentId && theirs.has(i.attachmentId)))])));
      let before: Promise<unknown> = Promise.resolve();
      for (const m of inRooms) {
        if (m.error || !isFresh(m.sent_at) || !canResend()) {
          openSendsRef.current.add(m.key);
          showUnsent(m, { kind: 'failed', idempotencyKey: m.key, error: (await resendBlocked(m)) ?? '' });
          continue;
        }
        const earlier = before;
        before = lockSend(me, m.key, async () => {
          // Another tab may have finished it since the list was read, or been refused.
          const now = await readUnsent(m.key);
          if (!now) return;
          openSendsRef.current.add(now.key);
          const row = showUnsent(now, { kind: 'sending', idempotencyKey: now.key });
          await earlier; // in the order they were written
          const blocked = await resendBlocked(now);
          if (blocked) failSend(now, blocked);
          else if (row) await deliver(now, row);
        }).catch(unread);
      }
    })().catch(unread);
  }, [currentUser?.id, loading, e2eeReady, restoreFailed]);

  const restoreNotice = restoreFailed && (
              <div className="chat-banner chat-banner-error" role="alert">
                <span>This browser could not check for messages that were still being sent. They are kept.</span>
                <button type="button" onClick={() => setRestoreFailed(false)}>Try again</button>
              </div>
  );
  const lostCallRoom = lostCall && rooms.find((r) => r.id === lostCall.roomId && !r.closed_at);
  const lostCallNotice = lostCall && lostCallRoom && !callSnap && (
              <div className="chat-banner chat-banner-error" role="alert">
                <span>{lostCall.why}{lostCallRoom.id !== activeRoomId && ` (${lostCallRoom.name || 'another conversation'})`}</span>
                <button type="button" disabled={joiningCall || !lostCall.left} onClick={() => void handleJoinCall(lostCall.roomId, lostCall.video)}>Join again</button>
                <button type="button" className="chat-icon-btn" onClick={() => setLostCall(null)} aria-label="Dismiss lost call">
                  <X size={14} />
                </button>
              </div>
  );
  const strandedNotices = strandedSends.map((m) => (
              <div key={m.key} className="chat-banner chat-banner-error" role="alert">
                <span>
                  Not sent{m.room_name ? ` to ${m.room_name}` : ''}, because you are no longer in this conversation: “{m.body || m.files.map((f) => f.name).join(', ')}”
                </span>
                <button
                  type="button"
                  className="chat-icon-btn"
                  onClick={() => {
                    discardUploads(m.files);
                    void dropUnsent(m.key).catch(() => undefined);
                    setStrandedSends((prev) => prev.filter((x) => x.key !== m.key));
                  }}
                  aria-label="Dismiss unsent message"
                >
                  <X size={14} />
                </button>
              </div>
  ));

  const handleComposerSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!activeRoomId || activeRoom?.closed_at) return;
    if (hasUploadingAttachments || signingOut || sendsHeld()) return;
    const trimmed = draft.trim();
    const attachmentsToSend = readyStagedAttachments;
    if (!trimmed && attachmentsToSend.length === 0) return;
    const clientKey = newIdempotencyKey();
    const targetReply = replyTo?.id;
    setActiveDraft('');
    setActiveReplyTo(null);
    setStagedByRoom((prev) => {
      const current = prev[activeRoomId] ?? [];
      for (const item of current) {
        if (item.kind === 'ready') {
          releasePreviewUrl(item.previewUrl);
        }
      }
      const remaining = current.filter((item) => item.kind === 'uploading' || (item.kind === 'error' && item.attachmentId));
      return { ...prev, [activeRoomId]: remaining };
    });
    setUnreadDividerSeq(null);
    socketRef.current?.sendTyping(activeRoomId, false);
    if (composerRef.current) {
      composerRef.current.style.height = 'auto';
    }
    void dispatchSend(activeRoomId, trimmed, targetReply, clientKey, attachmentsToSend);
  };

  const handleToggleReaction = (messageId: string, emoji: string, currentlyReacted: boolean) => {
    if (!activeRoomId || !currentUser) return;
    const add = !currentlyReacted;
    setBuckets((prev) => {
      const current = prev[activeRoomId];
      if (!current) return prev;
      return {
        ...prev,
        [activeRoomId]: {
          ...current,
          messages: applyReactionDelta(current.messages, messageId, currentUser.id, emoji, add),
        },
      };
    });
    void setReaction(activeRoomId, messageId, emoji, add).catch((e) => {
      setBuckets((prev) => {
        const current = prev[activeRoomId];
        if (!current) return prev;
        return {
          ...prev,
          [activeRoomId]: {
            ...current,
            messages: applyReactionDelta(current.messages, messageId, currentUser.id, emoji, !add),
          },
        };
      });
      setBannerError(e instanceof Error ? e.message : 'Could not update reaction');
    });
  };

  const handleEditMessage = async (messageId: string, newBody: string, base: number) => {
    if (!activeRoomId) return;
    const show = (row: ChatMessage) => setBuckets((prev) => {
      const current = prev[activeRoomId];
      return current ? { ...prev, [activeRoomId]: { ...current, messages: upsertMessage(current.messages, row) } } : prev;
    });
    const original = bucketsRef.current[activeRoomId]?.messages.find((m) => m.id === messageId);
    // What the message's files are comes from its own (or latest edit's) envelope, never from the
    // server's kept original; a message sent before encryption is from before E5.
    const provenance = original && editProvenance(original);
    try {
      show(await editMessage({ roomId: activeRoomId, messageId, body: newBody, replyToId: original?.reply_to_id, provenance, base: { editedAt: base, revision: original?.revision } }));
    } catch (e) {
      if (!(e instanceof ChatRequestError && e.status === 409)) throw e;
      // Changed on another device since the editor opened: show what it says now, and let the person decide.
      const row = await fetchMessage(activeRoomId, messageId);
      show(row);
      if (row.e2ee?.kind === 'decrypted' && row.body === newBody) return; // saved before, and only its answer was lost
      throw new Error(row.body ? `This message was changed on another device. It now says: “${row.body.slice(0, 200)}”. Save again to replace that.` : 'This message was changed on another device. Close the editor and look at it.');
    }
  };

  const handleDeleteMessage = async (messageId: string) => {
    if (!activeRoomId) return;
    const deleted = await deleteMessage(activeRoomId, messageId);
    const at = deleted.deleted_at ?? Date.now();
    rememberDeleted(messageId, at);
    setBuckets((prev) => {
      const current = prev[activeRoomId];
      if (!current) return prev;
      return {
        ...prev,
        [activeRoomId]: {
          ...current,
          messages: current.messages.map((m) => (m.id === messageId ? tombstone(m, at) : m)),
        },
      };
    });
  };

  const handleCreateChannel = async (params: {
    name: string;
    topic: string;
    isPrivate: boolean;
    memberIds: string[];
  }) => {
    const room = await createChannel(params);
    await refreshRoomsList();
    setActiveRoomId(room.id);
  };

  const handleQuickGeneral = async () => {
    setCreatingGeneral(true);
    setBannerError('');
    try {
      const room = await createChannel({
        name: 'general',
        topic: 'Team-wide announcements and everyday conversation',
        isPrivate: false,
        memberIds: directory.filter((u) => u.id !== currentUser?.id).map((u) => u.id),
      });
      await refreshRoomsList();
      setActiveRoomId(room.id);
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not create #general');
    } finally {
      setCreatingGeneral(false);
    }
  };

  const handleStartDM = async (userId: string) => {
    const { room } = await openDirectMessage(userId);
    await refreshRoomsList();
    setActiveRoomId(room.id);
  };

  const handleLeaveCall = useCallback(async (roomId?: string, lost = false) => {
    const leavingRoomId = roomId ?? callRoomIdRef.current;
    callCtrlRef.current?.dispose();
    callCtrlRef.current = null;
    setCallSnap(null);
    setCallExpanded(false);
    if (leavingRoomId) {
      await leaveRoomCall(leavingRoomId, lost).catch(() => undefined);
    }
  }, []);

  // The server cannot serve this session for now (a stale organization directory): App hides
  // every signed-in view, and a running call ends (the server takes its seats too). Nothing else
  // is dropped: the session, this browser's keys and drafts stay, and the socket reconnects.
  // A join still in progress stops at its next step, before it takes media (handleJoinCall).
  const endCallUnavailable = useCallback(() => {
    unavailableEpochRef.current += 1;
    callJoinRef.current = null;
    if (!callCtrlRef.current) return;
    void handleLeaveCall().then(() => setBannerError(CALL_UNAVAILABLE));
  }, [handleLeaveCall]);
  useEffect(() => {
    const unavailable = wsStatus === 'unavailable' || wsStatus === 'org_not_active' ? wsStatus : false;
    onUnavailableChangeRef.current?.(unavailable);
    if (unavailable) endCallUnavailable();
  }, [wsStatus, endCallUnavailable]);
  useEffect(() => () => onUnavailableChangeRef.current?.(false), []);

  // Keep in-call keyboard shortcuts (Cmd/Ctrl+Shift+M/O/E/H) working across room switches & Settings.
  useEffect(() => {
    if (!callSnap) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.repeat || !e.shiftKey || !(e.metaKey || e.ctrlKey) || e.altKey) return;
      const key = e.key.toLowerCase();
      if (key === 'm') {
        e.preventDefault();
        void callCtrlRef.current?.toggleAudio();
      } else if (key === 'o') {
        e.preventDefault();
        void callCtrlRef.current?.toggleVideo();
      } else if (key === 'e') {
        e.preventDefault();
        void callCtrlRef.current?.toggleScreenShare();
      } else if (key === 'h') {
        e.preventDefault();
        void handleLeaveCall();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [Boolean(callSnap), handleLeaveCall]);

  // Publish active call summary so App.tsx can display a persistent return-to-call bar in Settings/Admin.
  useEffect(() => {
    const notify = onActiveCallChangeRef.current;
    if (!notify) return;
    if (!callSnap) {
      notify(null);
      return;
    }
    const callRoomName = roomsRef.current.find((r) => r.id === callSnap.roomId)?.name || 'call';
    notify({
      roomId: callSnap.roomId,
      roomName: callRoomName,
      participantCount: callSnap.tiles.length,
      audio: callSnap.audio,
      onToggleAudio: () => {
        void callCtrlRef.current?.toggleAudio();
      },
      onReturn: () => {
        setActiveRoomId(callSnap.roomId);
        requestAnimationFrame(() => callStageRef.current?.focus());
      },
      onLeave: () => {
        void handleLeaveCall();
      },
    });
  }, [callSnap, handleLeaveCall]);

  const handleJoinCall = async (roomId: string, withVideo: boolean) => {
    const me = currentUserRef.current;
    if (!me || joiningCall) return;
    if (!addressTold(me.id)) {
      setFirstCall({ roomId, withVideo }); // comes back here once the note was read
      return;
    }
    setJoiningCall(true);
    setBannerError('');
    setLostCall(null);
    const join: { roomId: string; signals: CallSignalData[] } = { roomId, signals: [] };
    // The service turned unavailable during a step below: stop before the call takes media.
    const epoch = unavailableEpochRef.current;
    const stopped = () => {
      if (unavailableEpochRef.current === epoch) return false;
      setBannerError(CALL_UNAVAILABLE);
      return true;
    };
    try {
      if (callSnap && callSnap.roomId !== roomId) {
        await handleLeaveCall();
      }
      // Calls are frame-encrypted (E6): nothing weaker is offered, so check before taking a seat.
      if (!framesSupported()) throw new Error(UNSUPPORTED_BROWSER);
      if (stopped()) return;
      const e2ee = await callCrypto();
      if (stopped()) return;
      const revision = callRevisionsRef.current[roomId] ?? 0;
      // The roster broadcast can prompt an offer before the join response reaches this tab.
      callJoinRef.current = join;
      const joinResp = await joinRoomCall(roomId, { audio: true, video: withVideo });
      if (stopped()) {
        void leaveRoomCall(roomId).catch(() => undefined); // the server also takes the seat
        return;
      }
      if (callJoinRef.current !== join) return;
      callJoinRef.current = null;
      callCtrlRef.current?.dispose();
      const ctrl = new HybridCallController({
        localUserId: me.id,
        localDisplayName: me.display_name || me.username,
        isGuest: false,
        e2ee,
        socket: () => socketRef.current,
        rejoin: (media) => joinRoomCall(roomId,media),
        onEnded: () => { callCtrlRef.current = null; setCallSnap(null); setCallExpanded(false); },
        // Rotation v2: a key that cannot be applied ends the call; one at its generation ceiling
        // leaves and joins again, which gives a fresh peer ID and key state.
        onUnavailable: () => {
          if (callCtrlRef.current === ctrl) endCallUnavailable();
        },
        onLost: (video, why) => {
          if (callCtrlRef.current !== ctrl) return;
          const lost = { roomId, video, why, left: false };
          setLostCall(lost);
          // The old seat is given back first: a late leave would take the new one.
          void handleLeaveCall(roomId, true).then(() => setLostCall((c) => (c === lost ? { ...lost, left: true } : c)));
        },
        onKeyFailure: (restart, message) => {
          if (callCtrlRef.current !== ctrl) return;
          void handleLeaveCall(roomId, restart).then(() => {
            if (restart) void joinCallRef.current(roomId, withVideo);
            else setBannerError(message);
          });
        },
        onChange: setCallSnap,
      });
      callCtrlRef.current = ctrl;
      const started = ctrl.start(joinResp, { audio: true, video: withVideo, protectIp: false });
      if (!joinResp.call_ws_path) {
        for (const sig of join.signals) {
          if (sig.call_id === joinResp.call_id && sig.to === (joinResp.peer_id || me.id)) void ctrl.handleSignal(sig);
        }
      }
      await started;
      if (callCtrlRef.current !== ctrl) return; // it ended while it started
      // A call.state received during startup is newer than this join response.
      if ((callRevisionsRef.current[roomId] ?? 0) === revision) updateCallState(roomId, {
        call_id: joinResp.call_id, room_id: roomId, mode: joinResp.mode,
        epoch: joinResp.epoch, sfu_sticky: joinResp.sfu_sticky,
        peers: joinResp.peers, ended: false,
      });
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not join call');
    } finally {
      if (callJoinRef.current === join) callJoinRef.current = null;
      setJoiningCall(false);
    }
  };

  // The latest handleJoinCall, for a rejoin started from an older render's callback.
  const joinCallRef = useRef(handleJoinCall);
  joinCallRef.current = handleJoinCall;

  const handleDecideLobby = async (roomId: string, guestId: string, admit: boolean) => {
    setLobbyBusy(true);
    try {
      await decideRoomLobby(roomId, guestId, admit);
      setLobbyByRoom((prev) => ({
        ...prev,
        [roomId]: (prev[roomId] ?? []).filter((g) => g.guest_id !== guestId),
      }));
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not update waiting room');
    } finally {
      setLobbyBusy(false);
    }
  };

  const handleAdmitAllLobby = async (roomId: string) => {
    const guests = lobbyByRoom[roomId] ?? [];
    if (guests.length === 0) return;
    setLobbyBusy(true);
    try {
      await Promise.all(guests.map((g) => decideRoomLobby(roomId, g.guest_id, true)));
      setLobbyByRoom((prev) => ({ ...prev, [roomId]: [] }));
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not admit waiting guests');
    } finally {
      setLobbyBusy(false);
    }
  };

  const handleStartInstantMeeting = async () => {
    if (creatingMeeting) return;
    setCreatingMeeting(true);
    setBannerError('');
    try {
      const stamp = new Date().toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
      const created = await createInstantMeeting({ title: `Quick Meeting (${stamp})` });
      await refreshRoomsList();
      setActiveRoomId(created.room.id);
      const fullUrl = created.guestUrl || `${window.location.origin}${created.guestPath}`;
      setGuestLinkBanner({ roomId: created.room.id, url: fullUrl, copied: false });
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not create meeting');
    } finally {
      setCreatingMeeting(false);
    }
  };

  const handleCreateGuestLink = async (roomId: string): Promise<string> => {
    const res = await createRoomGuestLink(roomId);
    const fullUrl = res.guestUrl || `${window.location.origin}${res.guestPath}`;
    // A channel's guests knock in a meeting room of its own: go there to let them in.
    const meetingRoomId = res.roomId || roomId;
    if (meetingRoomId !== roomId) {
      await refreshRoomsList();
      setActiveRoomId(meetingRoomId);
    }
    setGuestLinkBanner({ roomId: meetingRoomId, url: fullUrl, copied: false });
    return fullUrl;
  };

  const handleTimelineScroll = () => {
    const el = timelineRef.current;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    const near = distanceFromBottom < 80;
    nearBottomRef.current = near;
    if (near) {
      setShowJumpLatest(false);
      setMissedCount(0);
      if (activeRoomId) readToNewest(activeRoomId);
    }
  };

  const activeTypers = useMemo(() => {
    if (!activeRoomId) return [];
    const entries = typingByRoom[activeRoomId];
    if (!entries) return [];
    const now = Date.now();
    return Object.entries(entries)
      .filter(([, exp]) => exp > now)
      .map(([uid]) => directoryById.get(uid)?.display_name || 'Someone');
  }, [activeRoomId, typingByRoom, directoryById]);

  const messageById = useMemo(
    () => new Map(activeMessages.map((m) => [m.id, m])),
    [activeMessages],
  );

  const firstUnreadMsgId = useMemo(() => {
    if (!unreadDividerSeq) return null;
    const found = activeMessages.find((m) => m.delivery.kind === 'synced' && m.seq > unreadDividerSeq);
    return found ? found.id : null;
  }, [activeMessages, unreadDividerSeq]);

  const canModerateActiveRoom =
    currentUser?.role === 'admin' || activeRoom?.role === 'owner' || activeRoom?.role === 'admin';
  const activeRoomCall = activeRoomId ? activeCalls[activeRoomId] : undefined;
  const livePeerCount = activeRoomCall && !activeRoomCall.ended ? activeRoomCall.peers.length : 0;
  const inActiveRoomCall = Boolean(callSnap && activeRoomId && callSnap.roomId === activeRoomId);
  const inOtherRoomCall = Boolean(callSnap && activeRoomId && callSnap.roomId !== activeRoomId);
  const otherCallRoomName = callSnap
    ? rooms.find((r) => r.id === callSnap.roomId)?.name || 'call'
    : '';
  const activeRoomLobby = activeRoomId ? lobbyByRoom[activeRoomId] ?? [] : [];
  const otherLobbyCount = activeRoomLobby.length - 1;

  // The hash names the room on screen, and the service worker skips that room's notifications,
  // so it is cleared while Chat is hidden behind Settings, a console page or the first-time question.
  useEffect(() => {
    if (typeof window === 'undefined') return;
    const base = `${window.location.pathname}${window.location.search}`;
    if (!isActive) {
      if (window.location.hash.startsWith('#room=')) window.history.replaceState(null, '', base);
      return;
    }
    if (!activeRoomId) return;
    const nextHash = `#room=${encodeURIComponent(activeRoomId)}`;
    if (window.location.hash !== nextHash) {
      window.history.replaceState(null, '', `${base}${nextHash}`);
    }
  }, [activeRoomId, isActive]);

  useEffect(() => {
    if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
    const onSwMessage = (ev: MessageEvent) => {
      const data: unknown = ev.data;
      if (!data || typeof data !== 'object') return;
      if (
        'type' in data &&
        data.type === 'kymessages.navigate' &&
        'roomId' in data &&
        typeof data.roomId === 'string' &&
        data.roomId
      ) {
        const target = roomsRef.current.find((r) => r.id === data.roomId);
        if (target) {
          setActiveRoomId(target.id);
        }
      }
    };
    navigator.serviceWorker.addEventListener('message', onSwMessage);
    return () => navigator.serviceWorker.removeEventListener('message', onSwMessage);
  }, []);

  const handleTogglePush = useCallback(async () => {
    if (pushBusy) return;
    setPushBusy(true);
    setBannerError('');
    try {
      if (pushState.kind === 'enabled') {
        const next = await disableBrowserPush();
        setPushState(next);
      } else {
        const next = await enableBrowserPush(pushConfig.vapid_public_key);
        setPushState(next);
      }
    } catch (e) {
      setBannerError(e instanceof Error ? e.message : 'Could not update desktop notifications');
    } finally {
      setPushBusy(false);
    }
  }, [pushBusy, pushConfig.vapid_public_key, pushState.kind]);

  const handleNotifyModeChanged = useCallback((roomId: string, mode: NotifyMode) => {
    setRooms((prev) => prev.map((r) => (r.id === roomId ? { ...r, notify_mode: mode } : r)));
    setRoomDetail((prev) =>
      prev && prev.room.id === roomId ? { ...prev, member: { ...prev.member, notify_mode: mode } } : prev,
    );
  }, []);

  const connecting = (
    <div className="chat-empty-stage" style={{ height: '100dvh' }} role="status">
      <img src="/app-icon.png" width={36} height={36} alt="" />
      <p style={{ display: 'inline-flex', alignItems: 'center', gap: '0.45rem' }}>
        <Loader2 size={15} className="ky-spin" aria-hidden="true" />
        <span>Connecting to {title}…</span>
      </p>
    </div>
  );
  if (loading) return connecting;

  if (loadError) {
    return (
      <div className="chat-empty-stage" style={{ height: '100dvh' }}>
        <h2>Could not load chat</h2>
        <p role="alert">{loadError}</p>
        <button type="button" onClick={() => window.location.reload()}>
          Retry
        </button>
      </div>
    );
  }

  return (
    <>
    {cover && (
      <main className="chat-cover">
        {cover === 'waiting' && !slow && !startFailed ? connecting : (
          <>
            <img src="/app-icon.png" width={36} height={36} alt="" />
            <h1>Welcome to {names.chat}</h1>
            {cover === 'gate' ? <EncryptionIdentityGate {...identityGate} />
              : startFailed ? <p role="alert">{E2EE_START_ERROR}</p>
              : <p role="status">Getting {names.chat} ready is taking longer than usual. It goes on by itself; if it doesn’t, retry.</p>}
            <div className="chat-empty-actions">
              {cover === 'waiting' && <button type="button" className="btn-secondary" onClick={() => window.location.reload()}>Retry</button>}
              {onOpenSettings && <button type="button" className="btn-link" onClick={onOpenSettings}>Settings</button>}
              {onLogout && <button type="button" className="btn-link" onClick={onLogout}>Sign out</button>}
            </div>
          </>
        )}
      </main>
    )}
    {/* Covered, it keeps its layout, so the conversation is at the right place once it shows. */}
    <div className="ky-legal-page ky-chat-page" style={cover ? { visibility: 'hidden' } : undefined}>
      <div className={drawerOpen && activeRoom ? 'ky-app ky-app-chat has-drawer' : 'ky-app ky-app-chat'}>
        {/* Persistent remote audio layer so calls stay audible across room switches and Settings */}
        {callSnap && <CallAudioLayer tiles={callSnap.tiles} />}

        {/* Single polite live region for incoming active-room messages */}
        <div className="sr-only" role="status" aria-live="polite" aria-atomic="true">
          {srAnnouncement}
        </div>

        {/* Dismissible scrim for narrow-viewport room drawer overlay */}
        {drawerOpen && activeRoom && (
          <div
            className="chat-scrim is-drawer"
            aria-hidden="true"
            onClick={() => setDrawerOpen(false)}
          />
        )}

        <ChatSidebar
          appName={appName}
          appVersion={appVersion}
          tenantId={tenantId}
          tenantName={tenantName}
          rooms={rooms}
          activeRoomId={activeRoomId}
          activeCalls={activeCalls}
          lobbyByRoom={lobbyByRoom}
          suiteApps={suiteApps}
          wsStatus={wsStatus}
          mobileOpen={mobileRailOpen}
          user={user}
          creatingMeeting={creatingMeeting}
          pushState={pushState}
          pushBusy={pushBusy}
          onTogglePush={() => void handleTogglePush()}
          roomTitles={roomTitles}
          onToggleRoomTitles={profile === 'krotri' ? undefined : () => { // hosted: never named (public/sw.js)
            const next = !roomTitles;
            void setRoomTitlesInNotifications(next).then(() => setRoomTitles(next), () => setBannerError('Could not save the notification setting'));
          }}
          onToggleMobile={() => setMobileRailOpen((o) => !o)}
          onCloseMobile={() => setMobileRailOpen(false)}
          onSelectRoom={(id) => setActiveRoomId(id)}
          onOpenNewChannel={() => setModal('new-channel')}
          onOpenNewDM={() => setModal('new-dm')}
          onOpenSearch={() => setModal('search')}
          onStartInstantMeeting={allowMeetingGuests ? () => void handleStartInstantMeeting() : undefined}
          onOpenSettings={onOpenSettings}
          onLogout={onLogout}
        />

        <main className="ky-content ky-chat-content">
          <section
            className={`chat-stage${dragActive ? ' is-drag-over' : ''}`}
            aria-label="Conversation"
        onDragEnter={(e) => {
          if (!activeRoom || activeRoom.closed_at || !attachmentLimits.available) return;
          if (!Array.from(e.dataTransfer.types).includes('Files')) return;
          e.preventDefault();
          dragDepthRef.current += 1;
          setDragActive(true);
        }}
        onDragOver={(e) => {
          if (!activeRoom || activeRoom.closed_at || !attachmentLimits.available) return;
          if (!Array.from(e.dataTransfer.types).includes('Files')) return;
          e.preventDefault();
          e.dataTransfer.dropEffect = 'copy';
        }}
        onDragLeave={(e) => {
          if (!activeRoom || !attachmentLimits.available) return;
          if (!Array.from(e.dataTransfer.types).includes('Files')) return;
          e.preventDefault();
          dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
          if (dragDepthRef.current === 0) setDragActive(false);
        }}
        onDrop={(e) => {
          if (!activeRoom || activeRoom.closed_at || !attachmentLimits.available) return;
          e.preventDefault();
          dragDepthRef.current = 0;
          setDragActive(false);
          const dropped = Array.from(e.dataTransfer.files);
          if (dropped.length > 0) {
            uploadFilesForRoom(activeRoom.id, dropped);
          }
        }}
      >
        {dragActive && activeRoom && !activeRoom.closed_at && attachmentLimits.available && (
          <div className="chat-drop-overlay" aria-hidden="true">
            <div className="chat-drop-card">
              <Paperclip size={24} />
              <strong>
                Drop files to attach to {activeRoom.kind === 'dm' ? activeRoom.name || 'this chat' : `#${activeRoom.name}`}
              </strong>
              <span>Up to {formatBytes(attachmentLimits.max_upload_bytes)} per file</span>
            </div>
          </div>
        )}
        {activeRoom ? (
          <>
            <header className="chat-header">
              <div className="chat-header-main">
                <div className="chat-header-title-wrap">
                  <h1 className="chat-header-title">
                    {activeRoom.kind === 'dm' ? null : activeRoom.kind === 'meeting' ? (
                      <Video size={16} aria-hidden="true" />
                    ) : activeRoom.is_private ? (
                      <Lock size={16} aria-hidden="true" />
                    ) : (
                      <Hash size={16} aria-hidden="true" />
                    )}
                    <span>{activeRoom.name || 'Direct message'}</span>
                  </h1>
                  {activeRoom.topic && <p className="chat-header-topic">{activeRoom.topic}</p>}
                </div>
              </div>

              <div className="chat-header-actions">
                {/* On the left: they appear after the room has opened, and must not move the call buttons. */}
                {identity.state === 'verified' && (
                  <button
                    type="button"
                    className="chat-icon-btn"
                    title="Verify another of your devices"
                    aria-label="Verify a device"
                    onClick={() => setModal('verify-device')}
                  >
                    <ShieldCheck size={17} />
                  </button>
                )}
                {identity.state === 'verified' && (
                  <button
                    type="button"
                    className="chat-icon-btn"
                    title="Vouch for your bots' devices"
                    aria-label="Your bots"
                    onClick={() => setModal('bots')}
                  >
                    <Bot size={17} />
                  </button>
                )}
                {!activeRoom.closed_at && !inActiveRoomCall && (
                  <>
                    <button
                      type="button"
                      className={`ky-header-call-btn${livePeerCount > 0 ? ' is-joining' : ''}`}
                      title={
                        livePeerCount > 0
                          ? `Join active call with audio (${livePeerCount} in call)`
                          : 'Start audio call'
                      }
                      aria-label={livePeerCount > 0 ? `Join audio call (${livePeerCount} in call)` : 'Audio call'}
                      disabled={joiningCall}
                      onClick={() => void handleJoinCall(activeRoom.id, false)}
                    >
                      <Phone size={15} aria-hidden="true" />
                      <span className="ky-header-btn-label">{livePeerCount > 0 ? 'Join' : 'Call'}</span>
                    </button>
                    <button
                      type="button"
                      className={`ky-header-call-btn is-primary${livePeerCount > 0 ? ' is-live-call' : ''}`}
                      title={
                        livePeerCount > 0
                          ? `Join active video call (${livePeerCount} in call)`
                          : 'Start video call'
                      }
                      aria-label={livePeerCount > 0 ? `Join video call (${livePeerCount} in call)` : 'Video call'}
                      disabled={joiningCall}
                      onClick={() => void handleJoinCall(activeRoom.id, true)}
                    >
                      {livePeerCount > 0 && <span className="ky-live-dot" aria-hidden="true" />}
                      <Video size={15} aria-hidden="true" />
                      <span className="ky-header-btn-label">{livePeerCount > 0 ? `Join (${livePeerCount})` : 'Video'}</span>
                    </button>
                  </>
                )}
                {inActiveRoomCall && (
                  <button
                    type="button"
                    className="ky-header-call-btn is-danger"
                    title="Leave active call"
                    aria-label="Leave active call"
                    onClick={() => void handleLeaveCall()}
                  >
                    <PhoneOff size={15} aria-hidden="true" />
                    <span className="ky-header-btn-label">Leave</span>
                  </button>
                )}
                <button
                  type="button"
                  className="chat-icon-btn"
                  title={`Search messages (${SEARCH_HINT})`}
                  aria-label="Search messages"
                  onClick={() => setModal('search')}
                >
                  <Search size={17} />
                </button>
                <button
                  type="button"
                  className={drawerOpen ? 'chat-header-panel-btn active' : 'chat-header-panel-btn'}
                  title={drawerOpen ? 'Collapse room panel' : 'Open room panel'}
                  aria-label={drawerOpen ? 'Collapse room panel' : 'Room details'}
                  aria-expanded={drawerOpen}
                  onClick={() => {
                    const next = !drawerOpen;
                    setDrawerOpen(next);
                    if (next) void refreshRoomDetail(activeRoom.id);
                  }}
                >
                  {drawerOpen ? (
                    <PanelRightClose size={16} aria-hidden="true" />
                  ) : (
                    <PanelRightOpen size={16} aria-hidden="true" />
                  )}
                  <span className="chat-header-panel-label">{drawerOpen ? 'Hide' : 'Details'}</span>
                  {activeRoomLobby.length > 0 && (
                    <span className="chat-lobby-pill">{activeRoomLobby.length}</span>
                  )}
                </button>
              </div>
            </header>

            {!cover && <EncryptionIdentityGate {...identityGate} />}
            {e2eeReady && roomDetail && roomDetail.room.id === activeRoom.id && (
              <IdentityChangedBanner
                memberIds={roomDetail.members.map((m) => m.user_id).filter((id) => id !== currentUser?.id)}
                nameOf={(id) => directory.find((u) => u.id === id)?.display_name || directory.find((u) => u.id === id)?.username || 'A member'}
              />
            )}
            {lostCallNotice}
            {restoreNotice}
            {strandedNotices}
            {bannerError && (
              <div className="chat-banner chat-banner-error" role="alert">
                <span>{bannerError}</span>
                <button
                  type="button"
                  className="chat-icon-btn"
                  onClick={() => setBannerError('')}
                  aria-label="Dismiss error"
                >
                  <X size={14} />
                </button>
              </div>
            )}

            {inOtherRoomCall && callSnap && (
              <div className="ky-call-mini-bar" role="region" aria-label="Active call controls">
                <span>
                  In call in <strong>{otherCallRoomName}</strong> ({callSnap.tiles.length})
                </span>
                <div className="ky-call-mini-actions">
                  <button
                    type="button"
                    className={`ky-lobby-btn ${callSnap.audio ? 'is-neutral' : 'is-deny'}`}
                    aria-pressed={callSnap.audio}
                    aria-label="Microphone"
                    title={callSnap.audio ? 'Mute microphone' : 'Unmute microphone'}
                    onClick={() => void callCtrlRef.current?.toggleAudio()}
                  >
                    {callSnap.audio ? <Mic size={12} aria-hidden="true" /> : <MicOff size={12} aria-hidden="true" />}
                    <span>{callSnap.audio ? 'Mic' : 'Muted'}</span>
                  </button>
                  <button
                    type="button"
                    className="ky-lobby-btn is-admit"
                    onClick={() => {
                      setActiveRoomId(callSnap.roomId);
                      requestAnimationFrame(() => callStageRef.current?.focus());
                    }}
                  >
                    Return to call
                  </button>
                  <button
                    type="button"
                    className="ky-lobby-btn is-deny"
                    onClick={() => void handleLeaveCall()}
                  >
                    Leave
                  </button>
                </div>
              </div>
            )}

            {guestLinkBanner && guestLinkBanner.roomId === activeRoom.id && (
              <div className="ky-guest-banner" role="status">
                <span className="ky-guest-banner-copy">
                  Guest waiting-room link ready: <code>{guestLinkBanner.url}</code>
                </span>
                <div className="ky-call-mini-actions">
                  <button
                    type="button"
                    className="ky-lobby-btn is-admit"
                    onClick={() => {
                      void navigator.clipboard
                        .writeText(guestLinkBanner.url)
                        .then(() => {
                          setGuestLinkBanner((b) => (b ? { ...b, copied: true } : b));
                        })
                        .catch(() => undefined);
                    }}
                  >
                    {guestLinkBanner.copied ? <Check size={12} /> : <Copy size={12} />}
                    <span>{guestLinkBanner.copied ? 'Copied' : 'Copy'}</span>
                  </button>
                  <button
                    type="button"
                    className="chat-icon-btn"
                    onClick={() => setGuestLinkBanner(null)}
                    aria-label="Dismiss guest link"
                  >
                    <X size={14} />
                  </button>
                </div>
              </div>
            )}

            {activeRoomLobby.length > 0 && (
              <div className="ky-lobby-banner" role="status">
                <span>
                  <strong>{activeRoomLobby[0].display_name}</strong>
                  {otherLobbyCount > 0
                    ? ` and ${otherLobbyCount} ${otherLobbyCount === 1 ? 'other' : 'others'}`
                    : ''}{' '}
                  waiting to join
                </span>
                <div className="ky-call-mini-actions">
                  <button
                    type="button"
                    className="ky-lobby-btn is-admit"
                    disabled={lobbyBusy}
                    onClick={() => void handleDecideLobby(activeRoom.id, activeRoomLobby[0].guest_id, true)}
                  >
                    Admit
                  </button>
                  <button
                    type="button"
                    className="ky-lobby-btn is-deny"
                    disabled={lobbyBusy}
                    onClick={() => void handleDecideLobby(activeRoom.id, activeRoomLobby[0].guest_id, false)}
                  >
                    Deny
                  </button>
                  {activeRoomLobby.length > 1 && (
                    <>
                      <button
                        type="button"
                        className="ky-lobby-btn is-admit"
                        disabled={lobbyBusy}
                        onClick={() => void handleAdmitAllLobby(activeRoom.id)}
                      >
                        Admit all
                      </button>
                      <button
                        type="button"
                        className="ky-lobby-btn is-neutral"
                        onClick={() => {
                          setDrawerOpen(true);
                          setRequestedDrawerTab({ tab: 'about', seq: Date.now() });
                          void refreshRoomDetail(activeRoom.id);
                        }}
                      >
                        Review
                      </button>
                    </>
                  )}
                </div>
              </div>
            )}

            {inActiveRoomCall && callSnap && (
              <CallStage
                stageRef={callStageRef}
                snapshot={callSnap}
                sfuAvailable={sfuAvailable}
                externalAudio
                expanded={callExpanded}
                onExpandedChange={setCallExpanded}
                bindShortcuts={false}
                onToggleAudio={() => void callCtrlRef.current?.toggleAudio()}
                onToggleVideo={() => void callCtrlRef.current?.toggleVideo()}
                onToggleScreenShare={() => void callCtrlRef.current?.toggleScreenShare()}
                onToggleProtectIp={() => callCtrlRef.current?.setProtectIp(!callSnap.protectIp)}
                onLeave={() => void handleLeaveCall()}
                onAllowWithoutE2EE={() => void callCtrlRef.current?.allowWithoutE2EE()}
              />
            )}

            {activeRoom.closed_at && (
              <div className="chat-banner chat-banner-info" role="status">
                <span>This room is closed. History remains readable, but new messages are disabled.</span>
              </div>
            )}

            <div className="chat-timeline-wrap">
              <div
                ref={timelineRef}
                className="chat-timeline chat-scroll"
                onScroll={handleTimelineScroll}
              >
                {activeBucket?.hasMore && (
                  <button
                    type="button"
                    className="btn-secondary chat-load-older"
                    disabled={loadingOlder}
                    onClick={() => void handleLoadOlder()}
                  >
                    {loadingOlder ? 'Loading older messages…' : 'Load older messages'}
                  </button>
                )}

                {loadingMessages && activeMessages.length === 0 ? (
                  <div className="chat-empty-stage">
                    <p>Loading messages…</p>
                  </div>
                ) : activeMessages.length === 0 ? (
                  <div className="chat-empty-stage">
                    <h2>
                      {activeRoom.kind === 'dm'
                        ? `Start a conversation with ${activeRoom.name || 'your teammate'}`
                        : activeRoom.kind === 'meeting'
                          ? activeRoom.name || 'Meeting room'
                          : `Welcome to #${activeRoom.name}`}
                    </h2>
                    <p>
                      {activeRoom.topic ||
                        'Send the first message below. Everything syncs in real time across your workspace.'}
                    </p>
                  </div>
                ) : (
                  activeMessages.map((msg, idx) => {
                    const prev = idx > 0 ? activeMessages[idx - 1] : undefined;
                    const showDivider = !prev || !sameCalendarDay(prev.created_at, msg.created_at);
                    const showUnreadDivider = firstUnreadMsgId === msg.id;
                    const grouped = !showDivider && !showUnreadDivider && isGroupedWithPrevious(prev, msg);
                    return (
                      <React.Fragment key={msg.id}>
                        {showDivider && (
                          <div className="chat-day-divider">
                            <span>{formatDayDivider(msg.created_at)}</span>
                          </div>
                        )}
                        {showUnreadDivider && (
                          <div className="chat-unread-divider" role="separator" aria-label="New messages">
                            <span>New messages</span>
                          </div>
                        )}
                        <MessageRow
                          message={msg}
                          grouped={grouped}
                          currentUserId={currentUser?.id ?? ''}
                          canModerate={Boolean(canModerateActiveRoom)}
                          replyTarget={msg.reply_to_id ? messageById.get(msg.reply_to_id) : undefined}
                          highlighted={highlightedSeq === msg.seq}
                          editTrigger={editTrigger?.messageId === msg.id ? editTrigger.seq : 0}
                          onEditTriggerConsumed={() => setEditTrigger(null)}
                          onEditEnd={() => composerRef.current?.focus()}
                          onReply={(target) => {
                            setActiveReplyTo(target);
                            composerRef.current?.focus();
                          }}
                          onJumpToMessage={(seq) => {
                            void jumpToMessageSeq(activeRoom.id, seq);
                          }}
                          onPreviewImage={(att) => setLightboxAttachment({ kind: 'plain', attachmentId: att.id, roomId: activeRoom.id, messageId: msg.id })}
                          onPreviewFile={(file) => setLightboxAttachment({ kind: 'sealed', attachmentId: file.attachment_id, roomId: activeRoom.id, messageId: msg.id })}
                          onToggleReaction={handleToggleReaction}
                          onEdit={handleEditMessage}
                          onDelete={handleDeleteMessage}
                          onRetryFailed={(failed) => {
                            if (failed.delivery.kind === 'failed' && !signingOut && !sendsHeld()) {
                              void dispatchSend(
                                failed.room_id,
                                failed.body,
                                failed.reply_to_id,
                                failed.delivery.idempotencyKey,
                                failed.files,
                              );
                            }
                          }}
                          onDismissFailed={(key) => {
                            // A dismissed send's uploads are never posted: free their quota now.
                            const dismissed = bucketsRef.current[activeRoom.id]?.messages.find(
                              (m) => m.delivery.kind === 'failed' && m.delivery.idempotencyKey === key,
                            );
                            discardUploads(dismissed?.files ?? []);
                            settleSend(key);
                            setBuckets((prevBuckets) => {
                              const current = prevBuckets[activeRoom.id];
                              if (!current) return prevBuckets;
                              return {
                                ...prevBuckets,
                                [activeRoom.id]: {
                                  ...current,
                                  messages: current.messages.filter(
                                    (m) => !(m.delivery.kind === 'failed' && m.delivery.idempotencyKey === key),
                                  ),
                                },
                              };
                            });
                          }}
                        />
                      </React.Fragment>
                    );
                  })
                )}
              </div>

              {(showJumpLatest || activeBucket?.hasGapAfter) && (
                <button
                  type="button"
                  className="chat-jump-btn"
                  onClick={() => {
                    setUnreadDividerSeq(null);
                    if (activeBucket?.hasGapAfter) {
                      void loadRoomHistory(activeRoom.id, false);
                    } else {
                      scrollToBottom();
                    }
                  }}
                >
                  <ChevronDown size={14} aria-hidden="true" />
                  <span>
                    {missedCount > 0 ? `Jump to latest (${missedCount} new)` : 'Jump to latest'}
                  </span>
                </button>
              )}
            </div>

            <div className="chat-typing-bar" aria-live="polite">
              {activeTypers.length === 1 && `${activeTypers[0]} is typing…`}
              {activeTypers.length === 2 && `${activeTypers[0]} and ${activeTypers[1]} are typing…`}
              {activeTypers.length > 2 && `${activeTypers.length} people are typing…`}
            </div>

            <div className="chat-composer-wrap">
              {replyTo && (
                <div className="chat-reply-banner">
                  <span className="chat-reply-banner-copy">
                    Replying to <strong>{replyTo.sender_name || 'Member'}</strong>:{' '}
                    {replyTo.body || attachmentSummary(replyTo)}
                  </span>
                  <button
                    type="button"
                    className="chat-icon-btn"
                    onClick={() => setActiveReplyTo(null)}
                    aria-label="Cancel reply"
                  >
                    <X size={14} />
                  </button>
                </div>
              )}

              {activeStaged.length > 0 && (
                <div
                  className={replyTo ? 'chat-staged-tray has-reply' : 'chat-staged-tray'}
                  role="list"
                  aria-label="Pending attachments"
                >
                  {activeStaged.map((item) => (
                    <div
                      key={item.localId}
                      role="listitem"
                      className={`chat-staged-chip${item.kind === 'error' ? ' is-error' : ''}${item.kind === 'uploading' ? ' is-uploading' : ''}`}
                    >
                      {item.kind !== 'error' && item.previewUrl ? (
                        <img
                          src={item.previewUrl}
                          alt=""
                          className="chat-staged-thumb"
                        />
                      ) : (
                        <span className="chat-staged-icon" aria-hidden="true">
                          {item.kind === 'uploading' ? (
                            <Loader2 size={14} className="ky-spin" />
                          ) : (
                            <FileText size={14} />
                          )}
                        </span>
                      )}
                      <span className="chat-staged-meta">
                        <span
                          className="chat-staged-name"
                          title={item.kind === 'ready' ? item.file.name : item.filename}
                        >
                          {item.kind === 'ready' ? item.file.name : item.filename}
                        </span>
                        <span className="chat-staged-sub">
                          {item.kind === 'uploading'
                            ? `Uploading (${formatBytes(item.sizeBytes)})…`
                            : item.kind === 'ready'
                              ? formatBytes(item.file.size)
                              : item.error}
                        </span>
                      </span>
                      <button
                        type="button"
                        className="chat-icon-btn chat-staged-remove"
                        aria-label={`Remove ${item.kind === 'ready' ? item.file.name : item.filename}`}
                        onClick={() => removeStagedAttachment(activeRoom.id, item.localId)}
                      >
                        <X size={13} />
                      </button>
                    </div>
                  ))}
                </div>
              )}

              <input
                ref={fileInputRef}
                type="file"
                multiple
                className="sr-only"
                aria-label="Upload files"
                disabled={Boolean(activeRoom.closed_at)}
                onChange={(e) => {
                  const picked = e.target.files ? Array.from(e.target.files) : [];
                  e.target.value = '';
                  if (picked.length > 0 && activeRoomId) {
                    uploadFilesForRoom(activeRoomId, picked);
                  }
                }}
              />

              <form
                className={replyTo || activeStaged.length > 0 ? 'chat-composer has-reply' : 'chat-composer'}
                onSubmit={handleComposerSubmit}
              >
                {attachmentLimits.available && (
                  <button
                    type="button"
                    className="chat-attach-btn"
                    disabled={Boolean(activeRoom.closed_at)}
                    title={`Attach files (max ${formatBytes(attachmentLimits.max_upload_bytes)} each)`}
                    aria-label="Attach files"
                    onClick={() => fileInputRef.current?.click()}
                  >
                    <Paperclip size={16} aria-hidden="true" />
                  </button>
                )}
                <textarea
                  ref={composerRef}
                  rows={1}
                  disabled={Boolean(activeRoom.closed_at)}
                  placeholder={
                    activeRoom.closed_at
                      ? 'Room is closed'
                      : activeRoom.kind === 'dm'
                        ? `Message ${activeRoom.name || 'teammate'}`
                        : activeRoom.kind === 'meeting'
                          ? `Message ${activeRoom.name || 'meeting'}`
                          : `Message #${activeRoom.name}`
                  }
                  aria-label="Message input"
                  value={draft}
                  onChange={(e) => {
                    setActiveDraft(e.target.value);
                    e.target.style.height = 'auto';
                    e.target.style.height = `${Math.min(e.target.scrollHeight, 144)}px`;
                    if (activeRoomId && e.target.value.trim()) {
                      socketRef.current?.sendTyping(activeRoomId, true);
                    }
                  }}
                  onPaste={(e) => {
                    if (!activeRoomId || activeRoom.closed_at) return;
                    const files = Array.from(e.clipboardData.files);
                    if (files.length > 0) {
                      e.preventDefault();
                      uploadFilesForRoom(activeRoomId, files);
                    }
                  }}
                  onKeyDown={(e) => {
                    if (e.nativeEvent.isComposing || e.keyCode === 229) return;
                    if (e.key === 'Enter' && !e.shiftKey) {
                      e.preventDefault();
                      handleComposerSubmit(e);
                    } else if (e.key === 'ArrowUp' && !draft && currentUser) {
                      for (let i = activeMessages.length - 1; i >= 0; i--) {
                        const m = activeMessages[i];
                        // The last of this person's messages that can be edited here, as the row decides.
                        const opened = m.encoding !== 'e2ee_room_v1' || m.e2ee?.kind === 'decrypted';
                        if (m.delivery.kind === 'synced' && !m.deleted_at && m.sender_id === currentUser.id && opened && editProvenance(m)) {
                          e.preventDefault();
                          setEditTrigger({ messageId: m.id, seq: Date.now() });
                          break;
                        }
                      }
                    }
                  }}
                />
                <button
                  type="submit"
                  className="chat-send-btn"
                  disabled={
                    Boolean(activeRoom.closed_at) ||
                    hasUploadingAttachments || signingOut ||
                    (!draft.trim() && readyStagedAttachments.length === 0)
                  }
                  aria-label="Send message"
                >
                  <Send size={15} aria-hidden="true" />
                  <span>Send</span>
                </button>
              </form>

              <div className="chat-composer-hint">
                <span>Enter to send · Shift+Enter for new line</span>
                {draft.length > 1000 && <span>{draft.length.toLocaleString()} / 16,384</span>}
              </div>
            </div>
          </>
        ) : (
          <>
            <header className="chat-header">
              <div className="chat-header-main">
                <h1 className="chat-header-title">
                  <span>{title}</span>
                </h1>
              </div>
            </header>

            {lostCallNotice}
            {restoreNotice}
            {strandedNotices}
            {bannerError && (
              <div className="chat-banner chat-banner-error" role="alert">
                <span>{bannerError}</span>
              </div>
            )}
            {/* Setting up or verifying this device needs no room. */}
            {!cover && <EncryptionIdentityGate {...identityGate} />}

            <div className="chat-empty-stage">
              <MessageSquarePlus size={36} style={{ color: 'var(--accent)' }} aria-hidden="true" />
              <h2>Start your workspace chat</h2>
              <p>Create a channel for your team or start a direct message to get talking.</p>
              <div className="chat-empty-actions">
                <button type="button" disabled={creatingGeneral} onClick={() => void handleQuickGeneral()}>
                  <Hash size={15} />
                  {creatingGeneral ? 'Creating #general…' : 'Create #general'}
                </button>
                <button type="button" className="btn-secondary" onClick={() => setModal('new-channel')}>
                  New channel
                </button>
                <button type="button" className="btn-secondary" onClick={() => setModal('new-dm')}>
                  New direct message
                </button>
                {identity.state === 'verified' && (
                  <button type="button" className="btn-secondary" onClick={() => setModal('verify-device')}>
                    <ShieldCheck size={15} aria-hidden="true" />
                    Verify a device
                  </button>
                )}
              </div>
            </div>
          </>
        )}
          </section>
          <LicenseFooter version={appVersion} className="ky-content-foot">
            <AppRail apps={suiteApps} />
          </LicenseFooter>
          {isActive && <LegalFooter />}
        </main>

        {drawerOpen && activeRoom && (
        <RoomDetailsDrawer
          detail={roomDetail}
          loading={loadingDetail}
          currentUserId={currentUser?.id ?? ''}
          isGlobalAdmin={currentUser?.role === 'admin'}
          directory={directory}
          messages={activeMessages}
          lobbyGuests={activeRoomLobby}
          requestedTab={requestedDrawerTab}
          onClose={() => setDrawerOpen(false)}
          onRefresh={async () => {
            await Promise.all([refreshRoomDetail(activeRoom.id), refreshRoomsList()]);
          }}
          onDecideLobby={(guestId, admit) => handleDecideLobby(activeRoom.id, guestId, admit)}
          onAdmitAllLobby={() => handleAdmitAllLobby(activeRoom.id)}
          onCreateGuestLink={allowMeetingGuests ? () => handleCreateGuestLink(activeRoom.id) : undefined}
          onNotifyModeChanged={handleNotifyModeChanged}
          onLeftRoom={(leftId) => {
            setDrawerOpen(false);
            setRoomDetail(null);
            setRooms((prev) => {
              const remaining = prev.filter((r) => r.id !== leftId);
              setActiveRoomId(remaining[0]?.id ?? null);
              return remaining;
            });
          }}
          onOpenSearch={() => setModal('search')}
          onStartDM={handleStartDM}
        />
      )}

      {modal === 'verify-device' && <VerifyAnotherDevice ssoAccount={user?.sso_provider === 'kyidentity'} onClose={() => setModal('none')} />}
      {modal === 'bots' && <BotDevices onClose={() => setModal('none')} />}
      {modal === 'new-channel' && (
        <CreateChannelModal
          directory={directory}
          currentUserId={currentUser?.id ?? ''}
          onClose={() => setModal('none')}
          onCreate={handleCreateChannel}
        />
      )}

      {modal === 'new-dm' && (
        <StartDMModal
          directory={directory}
          currentUserId={currentUser?.id ?? ''}
          onClose={() => setModal('none')}
          onSelectUser={handleStartDM}
        />
      )}

      {firstCall && (
        <FirstCallModal
          onClose={() => setFirstCall(null)}
          onJoin={() => {
            if (currentUserRef.current) rememberAddressTold(currentUserRef.current.id);
            setFirstCall(null);
            void handleJoinCall(firstCall.roomId, firstCall.withVideo);
          }}
        />
      )}

      {modal === 'search' && currentUser && (
        <SearchModal
          userId={currentUser.id}
          rooms={rooms}
          activeRoomId={activeRoomId}
          onClose={() => setModal('none')}
          onSelectHit={(roomId, seq) => {
            if (roomId === activeRoomId && seq) {
              void jumpToMessageSeq(roomId, seq);
            } else {
              setActiveRoomId(roomId);
              if (seq) setPendingJump({ roomId, seq });
            }
          }}
        />
      )}

      {lightbox?.kind === 'sealed' && (
        <SealedLightbox file={lightbox.file} onClose={() => setLightboxAttachment(null)} />
      )}
      {lightbox?.kind === 'plain' && (
        <Lightbox
          name={lightbox.attachment.filename}
          size={lightbox.attachment.size_bytes}
          src={attachmentUrl(lightbox.attachment.id, true)}
          onClose={() => setLightboxAttachment(null)}
          download={
            <a
              href={attachmentUrl(lightbox.attachment.id)}
              download={lightbox.attachment.filename}
              className="btn-secondary chat-lightbox-dl"
            >
              <Download size={14} aria-hidden="true" />
              <span>Download</span>
            </a>
          }
        />
      )}
      </div>
    </div>
    </>
  );
};
