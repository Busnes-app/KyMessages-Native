import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { CallStage } from './CallStage';
import { parseWsEvent } from '../../chat/types';
import { GuestMeeting } from '../../pages/GuestMeeting';
import { ADDRESS_NOTE, type HybridCallSnapshot } from '../../rtc/hybridCall';

afterEach(() => {
  cleanup();
});

describe('Phase 3 WS event parsing', () => {
  it('parses call.state, call.signal, call.migrate, lobby.knock, and lobby.decision', () => {
    const stateEv = parseWsEvent({
      t: 'call.state',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        room_id: 'room-1',
        mode: 'p2p_mesh',
        sfu_sticky: false,
        peers: [{ user_id: 'u1', display_name: 'Alice', audio: true, video: true }],
      },
    });
    expect(stateEv?.kind).toBe('call.state');
    if (stateEv?.kind === 'call.state') {
      expect(stateEv.state.mode).toBe('p2p_mesh');
      expect(stateEv.state.peers).toHaveLength(1);
    }

    const sigEv = parseWsEvent({
      t: 'call.signal',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        from: 'u2',
        to: 'u1',
        kind: 'offer',
        payload: { type: 'offer', sdp: 'v=0' },
      },
    });
    expect(sigEv?.kind).toBe('call.signal');

    const migEv = parseWsEvent({
      t: 'call.migrate',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        room_id: 'room-1',
        target_mode: 'sfu_livekit',
        reason: 'video_peer_limit',
        sfu_url: 'wss://lk.example.com',
        sfu_token: 'jwt-token',
      },
    });
    expect(migEv?.kind).toBe('call.migrate');
    if (migEv?.kind === 'call.migrate') {
      expect(migEv.migrate.target_mode).toBe('sfu_livekit');
    }

    const knockEv = parseWsEvent({
      t: 'lobby.knock',
      room: 'room-1',
      d: {
        guest_id: 'guest_1',
        meeting_id: 'meet_1',
        room_id: 'room-1',
        display_name: 'External Bob',
        status: 'waiting',
        knocked_at: 1700000000000,
      },
    });
    expect(knockEv?.kind).toBe('lobby.knock');

    const decEv = parseWsEvent({
      t: 'lobby.decision',
      room: 'room-1',
      d: {
        guest_id: 'guest_1',
        meeting_id: 'meet_1',
        decision: 'admitted',
      },
    });
    expect(decEv?.kind).toBe('lobby.decision');
    if (decEv?.kind === 'lobby.decision') {
      expect(decEv.decision).toBe('admitted');
    }
  });
});

describe('CallStage', () => {
  it('says what protects the media, and claims end-to-end only when it is', () => {
    const labels = (['e2ee', 'guests', 'relay', 'transit'] as const).map((encryption) => {
      const { container, unmount } = render(
        <CallStage snapshot={{ ...baseSnapshot, encryption }} sfuAvailable={false} externalAudio
          onToggleAudio={vi.fn()} onToggleVideo={vi.fn()} onToggleScreenShare={vi.fn()} onToggleProtectIp={vi.fn()} onLeave={vi.fn()} />,
      );
      const text = container.querySelector('.ky-call-encryption')?.textContent;
      unmount();
      return text;
    });
    expect(labels).toEqual(['End-to-end encrypted', 'Guests: in transit only', 'Relay: in transit only', 'Encrypted in transit']);
  });

  it('does not claim end-to-end encryption while call keys do not work, says what is known, and goes back', () => {
    const local = { id: 'me', displayName: 'Me', isLocal: true, isGuest: false, audio: true, video: false, screenShare: false, stream: null, screenStream: null };
    const tiles = [local, { ...local, id: 'p1', displayName: 'Bob', isLocal: false }, { ...local, id: 'p2', displayName: 'Carol', isLocal: false }];
    const stage = (more: Partial<typeof baseSnapshot>) => (
      <CallStage snapshot={{ ...baseSnapshot, encryption: 'e2ee', tiles, ...more }} sfuAvailable={false} externalAudio
        onToggleAudio={vi.fn()} onToggleVideo={vi.fn()} onToggleScreenShare={vi.fn()} onToggleProtectIp={vi.fn()} onLeave={vi.fn()} />
    );
    const { container, rerender } = render(stage({}));
    const label = () => container.querySelector('.ky-call-encryption')?.textContent;
    const notices = () => [...container.querySelectorAll('.ky-call-keys')].map((e) => e.textContent);
    expect([label(), notices()]).toEqual(['End-to-end encrypted', []]);
    const says = (keyTrouble: NonNullable<(typeof baseSnapshot)['keyTrouble']>) => {
      rerender(stage({ keyTrouble }));
      expect(label()).toBe('Encryption not ready');
      return notices();
    };
    expect(says([{ peer: 'p1', from: 'refused', to: 'unsent' }])).toEqual([
      'You cannot hear or see Bob: this device could not accept their encryption key.',
      'Bob cannot hear or see you: your encryption key could not be sent to them.',
    ]);
    expect(says([{ peer: 'p1', from: 'missing', to: 'unconfirmed' }, { peer: 'p2', to: 'unconfirmed' }])).toEqual([
      'You cannot hear or see Bob: no working encryption key has arrived from them yet.',
      'Bob, Carol may not hear or see you: their device has not confirmed your encryption key.',
    ]);
    expect(says([{ peer: 'p1', to: 'unheard' }])).toEqual(['Bob cannot hear or see you: your encryption key could not be sent to them.']);
    expect(says([{ peer: 'p2', from: 'closed' }])).toEqual(['Audio or video from Carol cannot be decrypted on this device.']);
    // One sentence says both directions for an app that is too old.
    expect(says([{ peer: 'p1', from: 'old', to: 'unconfirmed' }])).toEqual([
      'You cannot hear or see Bob, and they may not hear or see you: their app sent an encryption key in an older format. They may need to update or reload it.',
    ]);
    // Only an answer is missing: claims neither that it works nor that it does not.
    rerender(stage({ keyTrouble: [{ peer: 'p1', to: 'unconfirmed' }] }));
    expect([label(), notices()]).toEqual(['Encryption not confirmed', ['Bob may not hear or see you: their device has not confirmed your encryption key.']]);
    rerender(stage({ keysPending: true }));
    expect([label(), notices()]).toEqual(['Encryption not confirmed', []]);
    // Still protected: a connection not on the roster cannot read anything.
    rerender(stage({ relayKeyTrouble: true, unrostered: ['x'] }));
    expect(label()).toBe('Encryption not ready');
    expect(notices()).toHaveLength(1);
    expect(container.querySelector('.ky-call-unrostered')?.textContent).toMatch(/cannot decrypt/);
    // What goes in transit only still says so.
    rerender(stage({ encryption: 'guests', keyTrouble: [{ peer: 'p1', from: 'missing' }] }));
    expect(label()).toBe('Guests: in transit only');
    expect(container.querySelector('.ky-call-encryption')?.getAttribute('title')).not.toMatch(/Members are end-to-end encrypted/);
    rerender(stage({}));
    expect([label(), notices()]).toEqual(['End-to-end encrypted', []]);
  });

  it('flags relay participants that are not on the call roster (rotation v2 Q4)', () => {
    const { container, rerender } = render(
      <CallStage snapshot={{ ...baseSnapshot, encryption: 'e2ee' }} sfuAvailable={false} externalAudio
        onToggleAudio={vi.fn()} onToggleVideo={vi.fn()} onToggleScreenShare={vi.fn()} onToggleProtectIp={vi.fn()} onLeave={vi.fn()} />,
    );
    expect(container.querySelector('.ky-call-unrostered')).toBeNull();
    rerender(
      <CallStage snapshot={{ ...baseSnapshot, encryption: 'e2ee', unrostered: ['peer_gone'] }} sfuAvailable={false} externalAudio
        onToggleAudio={vi.fn()} onToggleVideo={vi.fn()} onToggleScreenShare={vi.fn()} onToggleProtectIp={vi.fn()} onLeave={vi.fn()} />,
    );
    expect(container.querySelector('.ky-call-unrostered')?.textContent).toMatch(/not in this call/);
    expect(container.querySelector('.ky-call-unrostered')?.textContent).toMatch(/cannot decrypt/);
  });

  it('without end-to-end encryption, warns that a connection not on the roster may receive the media', () => {
    for (const unrostered of [['peer_gone'], ['peer_a', 'peer_b']]) {
      const { container, unmount } = render(
        <CallStage snapshot={{ ...baseSnapshot, encryption: 'relay', unrostered }} sfuAvailable={false} externalAudio
          onToggleAudio={vi.fn()} onToggleVideo={vi.fn()} onToggleScreenShare={vi.fn()} onToggleProtectIp={vi.fn()} onLeave={vi.fn()} />,
      );
      const text = container.querySelector('.ky-call-unrostered')?.textContent ?? '';
      unmount();
      expect(text).toMatch(/not in this call/);
      expect(text).toMatch(/may receive its audio and video/);
      expect(text).not.toMatch(/cannot decrypt/i);
    }
  });

  const baseSnapshot: HybridCallSnapshot = {
    callId: 'call-1',
    roomId: 'room-1',
    mode: 'p2p_mesh',
    sfuSticky: false,
    migrating: false,
    migrationReason: '',
    audio: true,
    video: false,
    screenShare: false,
    protectIp: false,
    notice: '',
    encryption: 'guests',
    tiles: [
      {
        id: 'u1',
        displayName: 'Alice',
        isLocal: true,
        isGuest: false,
        audio: true,
        video: false,
        screenShare: false,
        stream: null,
        screenStream: null,
      },
      {
        id: 'guest_1',
        displayName: 'Client Bob',
        isLocal: false,
        isGuest: true,
        audio: true,
        video: false,
        screenShare: false,
        stream: null,
        screenStream: null,
      },
    ],
  };

  it('says for as long as nobody else is in the call that the person is alone', () => {
    const props = { sfuAvailable: false, onToggleAudio: vi.fn(), onToggleVideo: vi.fn(), onToggleScreenShare: vi.fn(), onLeave: vi.fn() };
    const text = 'You are alone in the call, waiting for others.';
    const { rerender } = render(<CallStage snapshot={{ ...baseSnapshot, tiles: baseSnapshot.tiles.slice(0, 1) }} {...props} />);
    expect(screen.getByText(text).getAttribute('role')).toBe('status');
    rerender(<CallStage snapshot={baseSnapshot} {...props} />);
    expect(screen.queryByText(text)).toBeNull();
  });

  // KM-1: the user chooses, per call, to go on without end-to-end encryption, or leaves.
  it('says who is still connecting and who is not connected', () => {
    const props = { sfuAvailable: false, onToggleAudio: vi.fn(), onToggleVideo: vi.fn(), onToggleScreenShare: vi.fn(), onLeave: vi.fn() };
    const other = baseSnapshot.tiles.find((t) => !t.isLocal)!;
    const withLink = (link?: 'connecting' | 'failed') => ({ ...baseSnapshot, tiles: baseSnapshot.tiles.map((t) => (t === other ? { ...t, ...(link ? { link } : {}) } : t)) });
    const { rerender } = render(<CallStage snapshot={withLink()} {...props} />);
    expect(screen.queryByText(/onnecting…|Not connected|not connected/)).toBeNull();
    rerender(<CallStage snapshot={withLink('connecting')} {...props} />);
    expect(screen.getByText('Connecting…')).toBeTruthy();
    rerender(<CallStage snapshot={withLink('failed')} {...props} />);
    expect(screen.getByText('Not connected')).toBeTruthy();
    expect(screen.getByText(`You are not connected with ${other.displayName}: the direct link between you does not work.`)).toBeTruthy();
  });

  it('asks before a call goes on without end-to-end encryption, naming the guests', () => {
    const onAllow = vi.fn();
    const onLeave = vi.fn();
    const { unmount } = render(
      <CallStage snapshot={baseSnapshot} sfuAvailable={false} onToggleAudio={vi.fn()} onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()} onLeave={onLeave} onAllowWithoutE2EE={onAllow} />,
    );
    expect(screen.queryByRole('alertdialog')).toBeNull();
    unmount();
    render(
      <CallStage snapshot={{ ...baseSnapshot, consent: 'guests' }} sfuAvailable={false} onToggleAudio={vi.fn()} onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()} onLeave={onLeave} onAllowWithoutE2EE={onAllow} />,
    );
    const dialog = screen.getByRole('alertdialog', { name: 'Continue without end-to-end encryption?' });
    expect(dialog.textContent).toContain('Client Bob joined as a guest');
    expect(dialog.textContent).toContain(ADDRESS_NOTE.guests);
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Leave call' }));
    fireEvent.click(screen.getByRole('button', { name: 'Leave call' }));
    expect(onLeave).toHaveBeenCalledTimes(1);
    expect(onAllow).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Continue without end-to-end encryption' }));
    expect(onAllow).toHaveBeenCalledTimes(1);
    cleanup();
    render(
      <CallStage snapshot={{ ...baseSnapshot, consent: 'relay' }} sfuAvailable={false} onToggleAudio={vi.fn()} onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()} onLeave={onLeave} onAllowWithoutE2EE={onAllow} />,
    );
    expect(screen.getByRole('alertdialog').textContent).toContain(ADDRESS_NOTE.guests); // a relay that fails falls back to direct links
    expect(screen.getByRole('alertdialog').textContent).toContain('Client Bob joined as a guest. Guests cannot be end-to-end encrypted yet, so on the relay server everyone');
  });

  it('renders Direct badge, 1:1 PiP tiles, fixed dock labels, and Hide IP toggle when SFU is available', () => {
    const onToggleAudio = vi.fn();
    const onToggleProtectIp = vi.fn();
    const onLeave = vi.fn();

    const { container } = render(
      <CallStage
        snapshot={baseSnapshot}
        sfuAvailable={true}
        externalAudio
        onToggleAudio={onToggleAudio}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()}
        onToggleProtectIp={onToggleProtectIp}
        onLeave={onLeave}
      />,
    );

    expect(screen.getByText('Direct')).toBeTruthy();
    expect(screen.getByText('Alice (You)')).toBeTruthy();
    expect(screen.getByText('Client Bob')).toBeTruthy();
    expect(screen.getByText('Guest')).toBeTruthy();
    expect(container.querySelector('.ky-call-grid.is-pip')).toBeTruthy();
    expect(container.querySelector('.ky-call-tile.is-pip-local')).toBeTruthy();
    // External audio mode should not render duplicate <audio> tags inside CallStage
    expect(container.querySelectorAll('audio')).toHaveLength(0);

    const micBtn = screen.getByRole('button', { name: 'Mic' });
    expect(micBtn.getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(micBtn);
    expect(onToggleAudio).toHaveBeenCalledTimes(1);

    const hideIpBtn = screen.getByRole('button', { name: /Hide IP/i });
    expect(hideIpBtn.getAttribute('aria-pressed')).toBe('false');
    fireEvent.click(hideIpBtn);
    expect(onToggleProtectIp).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: 'Leave' }));
    expect(onLeave).toHaveBeenCalledTimes(1);
  });

  it('renders Relayed badge, decouples Hide IP pressed state from SFU mode, and hides Hide IP when SFU is unavailable', () => {
    const { rerender } = render(
      <CallStage
        snapshot={{ ...baseSnapshot, mode: 'sfu_livekit', protectIp: false }}
        sfuAvailable={true}
        onToggleAudio={vi.fn()}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()}
        onToggleProtectIp={vi.fn()}
        onLeave={vi.fn()}
      />,
    );

    expect(screen.getByText('Relayed · IP hidden')).toBeTruthy();
    // SFU routing alone must NOT falsely mark Hide IP as user-toggled pressed
    expect(screen.getByRole('button', { name: /Hide IP/i }).getAttribute('aria-pressed')).toBe('false');

    rerender(
      <CallStage
        snapshot={{ ...baseSnapshot, mode: 'sfu_livekit', protectIp: false }}
        sfuAvailable={false}
        onToggleAudio={vi.fn()}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()}
        onToggleProtectIp={vi.fn()}
        onLeave={vi.fn()}
      />,
    );

    expect(screen.queryByRole('button', { name: /Hide IP/i })).toBeNull();
  });

  it('renders screen-share spotlight with participant filmstrip when a tile shares screen', () => {
    const fakeStream = {
      getVideoTracks: () => [{ readyState: 'live', enabled: true }],
    } as unknown as MediaStream;
    const screenSnapshot: HybridCallSnapshot = {
      ...baseSnapshot,
      tiles: [
        baseSnapshot.tiles[0],
        {
          ...baseSnapshot.tiles[1],
          screenShare: true,
          screenStream: fakeStream,
        },
      ],
    };

    const { container } = render(
      <CallStage
        snapshot={screenSnapshot}
        sfuAvailable={true}
        onToggleAudio={vi.fn()}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()}
        onToggleProtectIp={vi.fn()}
        onLeave={vi.fn()}
      />,
    );

    expect(container.querySelector('.ky-call-stage.has-screen')).toBeTruthy();
    expect(container.querySelector('.ky-call-grid.is-filmstrip')).toBeTruthy();
    expect(screen.getByText('Client Bob · Screen')).toBeTruthy();
    const screenVideo = container.querySelector('.ky-call-tile.is-screen video');
    expect(screenVideo?.classList.contains('is-contain')).toBe(true);
    expect((screenVideo as HTMLVideoElement | null)?.muted).toBe(true);
  });

  it('shows pending Relaying state when protectIpPending is true without claiming active protection', () => {
    render(
      <CallStage
        snapshot={{ ...baseSnapshot, mode: 'p2p_mesh', protectIp: false, protectIpPending: true }}
        sfuAvailable={true}
        onToggleAudio={vi.fn()}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={vi.fn()}
        onToggleProtectIp={vi.fn()}
        onLeave={vi.fn()}
      />,
    );

    expect(screen.getByText('Direct')).toBeTruthy();
    const btn = screen.getByRole('button', { name: 'Relaying…' });
    expect(btn.getAttribute('aria-pressed')).toBe('false');
    expect(btn.getAttribute('aria-busy')).toBe('true');
    expect(screen.getByText('Switching to relay…')).toBeTruthy();
  });

  it('parses server-shaped call.signal (from_peer_id/to_peer_id/data), call.state active:false, and call.migrate epoch', () => {
    const endedEv = parseWsEvent({
      t: 'call.state',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        room_id: 'room-1',
        active: false,
        mode: 'p2p_mesh',
        peers: [{ peer_id: 'peer_1', user_id: 'u1', display_name: 'Alice', audio: true, video: false }],
      },
    });
    expect(endedEv?.kind).toBe('call.state');
    if (endedEv?.kind === 'call.state') {
      expect(endedEv.state.ended).toBe(true);
      expect(endedEv.state.active).toBe(false);
      expect(endedEv.state.peers[0]?.peer_id).toBe('peer_1');
    }

    const sigEv = parseWsEvent({
      t: 'call.signal',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        from_peer_id: 'peer_2',
        to_peer_id: 'peer_1',
        kind: 'answer',
        data: { type: 'answer', sdp: 'v=0' },
      },
    });
    expect(sigEv?.kind).toBe('call.signal');
    if (sigEv?.kind === 'call.signal') {
      expect(sigEv.signal.from).toBe('peer_2');
      expect(sigEv.signal.to).toBe('peer_1');
      expect(sigEv.signal.from_peer_id).toBe('peer_2');
      expect(sigEv.signal.to_peer_id).toBe('peer_1');
      expect(sigEv.signal.payload).toEqual({ type: 'answer', sdp: 'v=0' });
    }

    const migEv = parseWsEvent({
      t: 'call.migrate',
      room: 'room-1',
      d: {
        call_id: 'call-1',
        room_id: 'room-1',
        target_mode: 'sfu_livekit',
        reason: 'protect_ip',
        epoch: 3,
        sfu_url: 'wss://lk.example.com',
        sfu_token: 'jwt-token',
      },
    });
    expect(migEv?.kind).toBe('call.migrate');
    if (migEv?.kind === 'call.migrate') {
      expect(migEv.migrate.epoch).toBe(3);
    }
  });

  it('binds Ctrl+Shift+E to screen share and Ctrl+Shift+H to leave without hanging up on Share', () => {
    const onToggleScreenShare = vi.fn();
    const onLeave = vi.fn();
    render(
      <CallStage
        snapshot={baseSnapshot}
        sfuAvailable={true}
        onToggleAudio={vi.fn()}
        onToggleVideo={vi.fn()}
        onToggleScreenShare={onToggleScreenShare}
        onToggleProtectIp={vi.fn()}
        onLeave={onLeave}
      />,
    );

    fireEvent.keyDown(window, { key: 'E', ctrlKey: true, shiftKey: true });
    expect(onToggleScreenShare).toHaveBeenCalledTimes(1);
    expect(onLeave).not.toHaveBeenCalled();

    fireEvent.keyDown(window, { key: 'H', ctrlKey: true, shiftKey: true });
    expect(onLeave).toHaveBeenCalledTimes(1);
  });
});

describe('GuestMeeting', () => {
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    vi.restoreAllMocks();
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
  });

  it('loads meeting info and renders the knock form when the window is open', async () => {
    globalThis.fetch = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          meeting_title: 'Quarterly Design Sync',
          closed: false,
          in_window: true,
          pow_required: false,
          sfu_available: true,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      ),
    );

    render(<GuestMeeting token="tok_123" appName="KyMessages" />);

    await waitFor(() => {
      expect(screen.getByText('Quarterly Design Sync')).toBeTruthy();
    });
    expect(screen.getByLabelText(/Your name/i)).toBeTruthy();
    expect(screen.getByRole('button', { name: /Ask to join/i })).toBeTruthy();
  });
});
