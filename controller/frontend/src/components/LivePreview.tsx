import type { ComponentChildren } from 'preact';
import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import Hls from '../vendor/hlsjs/hls.min.mjs';
import { StartLivePreview, StopLivePreview } from '../api';

export type LiveState =
  | { kind: 'idle' }
  | { kind: 'starting' }
  | { kind: 'playing' }
  /** A recording phone declined to stream (an older build, or too warm to spare it): the
   *  caller shows stills instead. */
  | { kind: 'refused'; message: string }
  | { kind: 'error'; message: string };

// The phone's encoder takes a beat to produce segment 0, so the very first
// playlist fetch can 404 — and hls.js treats a manifest 404/parse failure as
// fatal after one try (video-dev/hls.js, see docs/quirks/live-hls.md). Retry the load a
// bounded number of times before giving up. The budget resets once playback
// actually starts, so a mid-stream blip gets its own fresh allowance.
const MANIFEST_RETRY_LIMIT = 8;
const MANIFEST_RETRY_MS = 700;

// Stall watchdog: hls.js has a documented failure mode where its load queue
// stops requesting fragments after a stall with no error event, and another
// where its live-latency target ratchets up after every stall and never
// recovers (docs/quirks/live-hls.md). Poll playback progress; if it's wedged, kick the
// loader and jump back to the live edge. The same tick also resets the
// latency ratchet once playback has been stall-free for a while.
const STALL_POLL_MS = 2000;
const STALL_AFTER_MS = 6000;

// hls.js's targetLatency ratchets up ~1s after every stall and never comes
// back down on its own (video-dev/hls.js#6350) - once playback has run
// stall-free for this long, pull it back down toward the live edge so a
// long-ago stall doesn't leave the player permanently trailing further than
// it needs to.
const LATENCY_RESET_AFTER_STABLE_MS = 20000;

// A stream the phone has stopped serving (it went warm, its pipeline restarted, its mode changed)
// shows up here as fatal network errors that no amount of reloading fixes. After this many in a
// row, ask the phone again from the top - which may also be how a refusal arrives.
const FATAL_RESTART_AFTER = 3;

/** Config aimed at an LL-HLS live feed off a phone on the LAN: low-latency
 * mode targets the playlist's PART-HOLD-BACK instead of a fixed segment
 * count behind live. `liveSyncDuration`/`liveSyncDurationCount` are
 * deliberately left unset - setting either defeats LL-HLS and falls back to
 * whole-segment sync (docs/quirks/live-hls.md). Buffer/retry settings stay
 * generous so a slow fetch or a GC pause doesn't immediately starve the
 * player. */
const HLS_CONFIG = {
  enableWorker: true,
  lowLatencyMode: true,
  maxBufferLength: 20,
  maxMaxBufferLength: 40,
  backBufferLength: 12,
  manifestLoadingMaxRetry: 6,
  manifestLoadingRetryDelay: 500,
  levelLoadingMaxRetry: 6,
  levelLoadingRetryDelay: 500,
  fragLoadingMaxRetry: 8,
  fragLoadingRetryDelay: 500,
};

/** No limit on a box edge, as far as the phone's `maxSize` parsing goes. */
const UNBOUNDED_EDGE = 16384;

/** The player's box on screen in physical pixels, "<w>x<h>" - the `maxSize` hint - or null while
 *  nothing around it has a layout (not mounted). Playing, it is the video's own box. Before that
 *  the video is hidden (0 wide) and, once shown, full width with automatic height, so only a
 *  width is known: the nearest laid-out container's, with the height left open - "fill this
 *  width". */
function viewerMaxSize(video: HTMLVideoElement | null): string | null {
  if (!video) return null;
  const dpr = window.devicePixelRatio || 1;
  if (video.videoWidth && video.clientWidth >= 16 && video.clientHeight >= 16) {
    return `${Math.round(video.clientWidth * dpr)}x${Math.round(video.clientHeight * dpr)}`;
  }
  let el: HTMLElement | null = video;
  while (el && el.clientWidth < 16) el = el.parentElement;
  return el ? `${Math.round(el.clientWidth * dpr)}x${UNBOUNDED_EDGE}` : null;
}

export interface LiveController {
  state: LiveState;
  playing: boolean;
  busy: boolean;
  /** True while the stream is playing OR spinning up. */
  live: boolean;
  videoRef: { current: HTMLVideoElement | null };
  watch: () => void;
  /** Drop the player and take the phone out of live mode. Resolves once the phone has been
   *  told, so a caller about to change the phone's mode (start recording) can wait for it. */
  stop: () => Promise<void>;
  /** Drop the player without telling the phone (it stops on its own once nobody fetches):
   *  for a window that has been hidden, which comes back with [watch]. A later [stop] still
   *  takes the phone out of live mode. */
  detach: () => void;
  /** Re-arm the phone broadcast and rebuild the hls.js pipeline against the
   * (now-different) camera, without taking the phone out of live mode. Call
   * after a camera switch so the preview follows the new camera. No-op unless
   * a stream is currently up. */
  reattach: () => Promise<void>;
}

/** The live-preview transport, decoupled from any UI so the command bar can
 * drive it while the video element lives elsewhere on the screen. Always stops
 * the phone's broadcast on unmount. */
export function useLivePreview(phoneId: string): LiveController {
  const [state, setState] = useState<LiveState>({ kind: 'idle' });
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const hlsRef = useRef<Hls | null>(null);
  const retriesRef = useRef(0);
  const playingRef = useRef(false);
  const startedRef = useRef(false);
  const stallTimerRef = useRef<ReturnType<typeof setInterval> | null>(null);
  const lastProgressRef = useRef({ t: 0, at: 0 });
  const lastStallKickAtRef = useRef(0);
  // Bumped by every watch/stop/detach, so a watch() still waiting on the phone knows it was
  // superseded or cancelled.
  const genRef = useRef(0);
  const fatalRunRef = useRef(0);
  const restartRef = useRef<(() => void) | null>(null);

  const teardown = useCallback(
    (opts: { stopPhone: boolean }): Promise<void> => {
      if (stallTimerRef.current) {
        clearInterval(stallTimerRef.current);
        stallTimerRef.current = null;
      }
      if (hlsRef.current) {
        hlsRef.current.destroy();
        hlsRef.current = null;
      }
      playingRef.current = false;
      if (opts.stopPhone && startedRef.current) {
        startedRef.current = false;
        return StopLivePreview(phoneId).catch(() => {});
      }
      return Promise.resolve();
    },
    [phoneId],
  );

  // Stop the broadcast when the component goes away.
  useEffect(
    () => () => {
      genRef.current += 1;
      void teardown({ stopPhone: true });
    },
    [teardown],
  );

  const jumpToLiveEdge = useCallback((hls: Hls) => {
    const video = videoRef.current;
    if (!video) return;
    const target = hls.liveSyncPosition;
    if (typeof target === 'number' && isFinite(target) && target > video.currentTime + 0.5) {
      video.currentTime = target;
    } else if (video.buffered.length > 0) {
      const end = video.buffered.end(video.buffered.length - 1);
      if (end > video.currentTime + 0.5) video.currentTime = end - 0.5;
    }
    video.play().catch(() => {});
  }, []);

  // hls.js's targetLatency ratchets up after a stall and never comes back
  // down on its own - once playback has been stall-free for a while, pull it
  // back toward the playlist's advertised PART-HOLD-BACK.
  const maybeResetLatencyRatchet = useCallback((hls: Hls, lastStallKickAt: number, now: number) => {
    const partHoldBack = hls.latestLevelDetails?.partHoldBack;
    if (
      partHoldBack &&
      now - lastStallKickAt > LATENCY_RESET_AFTER_STABLE_MS &&
      typeof hls.targetLatency === 'number' &&
      hls.targetLatency > partHoldBack + 0.1
    ) {
      hls.targetLatency = partHoldBack;
    }
  }, []);

  const attachHls = useCallback(
    (playlistPath: string) => {
      const video = videoRef.current;
      if (!video) return;
      if (!Hls.isSupported()) {
        setState({ kind: 'error', message: 'This webview has no MSE / hls.js support.' });
        return;
      }
      retriesRef.current = 0;
      playingRef.current = false;
      const hls = new Hls({
        ...HLS_CONFIG,
        // Every playlist request tells the phone how big this player is on screen, so it encodes
        // the live view no larger than its smallest viewer needs (decision 0018). Read fresh each
        // time, so a resized window follows; the phone drops a hint nobody repeats for 15s.
        xhrSetup: (xhr: XMLHttpRequest, url: string) => {
          const hint = viewerMaxSize(videoRef.current);
          if (hint && url.includes('live.m3u8')) {
            xhr.open('GET', url + (url.includes('?') ? '&' : '?') + 'maxSize=' + hint, true);
          }
        },
      });
      hlsRef.current = hls;

      hls.on(Hls.Events.ERROR, (_evt: unknown, data: any) => {
        const isManifest =
          data.details === Hls.ErrorDetails.MANIFEST_LOAD_ERROR ||
          data.details === Hls.ErrorDetails.MANIFEST_LOAD_TIMEOUT ||
          data.details === Hls.ErrorDetails.MANIFEST_PARSING_ERROR ||
          data.details === Hls.ErrorDetails.LEVEL_EMPTY_ERROR;

        if (data.details === Hls.ErrorDetails.BUFFER_STALLED_ERROR) {
          lastStallKickAtRef.current = Date.now();
          hls.startLoad();
          jumpToLiveEdge(hls);
          return;
        }
        if (!data.fatal) return;

        if (isManifest && retriesRef.current < MANIFEST_RETRY_LIMIT) {
          retriesRef.current += 1;
          setTimeout(() => {
            if (hlsRef.current === hls) hls.loadSource(playlistPath);
          }, MANIFEST_RETRY_MS);
          return;
        }
        if (data.type === Hls.ErrorTypes.NETWORK_ERROR && ++fatalRunRef.current >= FATAL_RESTART_AFTER) {
          fatalRunRef.current = 0;
          restartRef.current?.();
          return;
        }
        if (data.type === Hls.ErrorTypes.NETWORK_ERROR) {
          lastStallKickAtRef.current = Date.now();
          hls.startLoad();
          jumpToLiveEdge(hls);
        } else if (data.type === Hls.ErrorTypes.MEDIA_ERROR) {
          hls.recoverMediaError();
        } else {
          setState({ kind: 'error', message: `Playback error: ${data.details}` });
          void teardown({ stopPhone: true });
        }
      });

      // "Playing" means a frame is on screen, not just buffered: before the first frame decodes
      // the <video> has its 300x150 default size, and showing it then makes the frame jump.
      const markPlaying = () => {
        if (hlsRef.current !== hls || video.readyState < HTMLMediaElement.HAVE_CURRENT_DATA) return;
        if (!playingRef.current) {
          playingRef.current = true;
          retriesRef.current = 0;
        }
        fatalRunRef.current = 0;
        setState({ kind: 'playing' });
      };
      hls.on(Hls.Events.FRAG_BUFFERED, markPlaying);
      video.addEventListener('loadeddata', markPlaying, { once: true });

      hls.loadSource(playlistPath);
      hls.attachMedia(video);
      video.play().catch(() => {});

      lastProgressRef.current = { t: 0, at: Date.now() };
      lastStallKickAtRef.current = Date.now();
      stallTimerRef.current = setInterval(() => {
        const v = videoRef.current;
        const h = hlsRef.current;
        if (!v || !h || v.paused || v.ended) return;
        const now = Date.now();
        if (v.currentTime > lastProgressRef.current.t + 0.05) {
          lastProgressRef.current = { t: v.currentTime, at: now };
        } else if (now - lastProgressRef.current.at > STALL_AFTER_MS) {
          lastStallKickAtRef.current = now;
          h.startLoad();
          jumpToLiveEdge(h);
          lastProgressRef.current = { t: v.currentTime, at: now };
        }

        maybeResetLatencyRatchet(h, lastStallKickAtRef.current, now);
      }, STALL_POLL_MS);
    },
    [teardown, jumpToLiveEdge, maybeResetLatencyRatchet],
  );

  const watch = useCallback(async () => {
    const gen = ++genRef.current;
    // A player from an earlier start (another mode, a stream the phone dropped) goes first; the
    // phone keeps whatever mode it is in.
    void teardown({ stopPhone: false });
    fatalRunRef.current = 0;
    setState({ kind: 'starting' });
    let res;
    try {
      res = await StartLivePreview(phoneId, viewerMaxSize(videoRef.current) ?? '');
    } catch (err) {
      if (genRef.current === gen) setState({ kind: 'error', message: String(err) });
      return;
    }
    if (genRef.current !== gen) {
      // Stopped while the phone was arming: it is in live mode now, and nobody is watching.
      if (res.ok) StopLivePreview(phoneId).catch(() => {});
      return;
    }
    if (!res.ok || !res.playlistPath) {
      if (res.outcome === 'recording') {
        setState({ kind: 'refused', message: res.message || 'The phone is recording and is not serving live video.' });
        return;
      }
      setState({
        kind: 'error',
        message:
          res.message ||
          (res.outcome === 'recording'
            ? 'The phone is recording.'
            : res.outcome === 'overheated'
              ? 'The phone is too hot — live preview resumes once it cools.'
              : 'Could not start live preview.'),
      });
      return;
    }
    startedRef.current = true;
    attachHls(res.playlistPath);
  }, [phoneId, attachHls, teardown]);
  restartRef.current = () => void watch();

  const stop = useCallback(() => {
    genRef.current += 1;
    setState({ kind: 'idle' });
    return teardown({ stopPhone: true });
  }, [teardown]);

  const detach = useCallback(() => {
    genRef.current += 1;
    void teardown({ stopPhone: false });
    setState({ kind: 'idle' });
  }, [teardown]);

  const reattach = useCallback(async () => {
    if (!startedRef.current) return;
    const gen = genRef.current; // a pause mid-way bumps it: then leave the player down
    setState({ kind: 'starting' });
    void teardown({ stopPhone: false }); // keep the phone in live mode; just drop hls.js
    // A camera switch tears down + rebuilds the phone's live pipeline. The arming
    // wait is now handled inside StartLivePreview (it retries the phone's
    // 503+retryAfter for ~20s), so this only needs a couple of passes to ride
    // out the brief window where the rebuilt pipeline isn't up yet.
    const REATTACH_TRIES = 3;
    for (let i = 0; i < REATTACH_TRIES; i++) {
      let res;
      try {
        res = await StartLivePreview(phoneId, viewerMaxSize(videoRef.current) ?? '');
      } catch (err) {
        if (genRef.current !== gen) return;
        if (i === REATTACH_TRIES - 1) {
          setState({ kind: 'error', message: String(err) });
          return;
        }
        await new Promise((r) => setTimeout(r, 1000));
        continue;
      }
      if (genRef.current !== gen) return;
      if (res.ok && res.playlistPath) {
        attachHls(res.playlistPath);
        return;
      }
      if (i === REATTACH_TRIES - 1) {
        setState({
          kind: 'error',
          message: res.message || 'The new camera could not start a live stream. Cycle to another camera.',
        });
        return;
      }
      await new Promise((r) => setTimeout(r, 1000));
    }
  }, [phoneId, teardown, attachHls]);

  return {
    state,
    playing: state.kind === 'playing',
    busy: state.kind === 'starting',
    live: state.kind === 'playing' || state.kind === 'starting',
    videoRef,
    watch,
    stop,
    detach,
    reattach,
  };
}

interface LivePreviewVideoProps {
  ctl: LiveController;
  /** Rendered absolutely over the <video> box (same coordinate space) with the
   * current playing flag — used by the zoom-rect picker. */
  overlay?: (playing: boolean) => ComponentChildren;
  /** Shown in the frame before a stream is started; blank when omitted. */
  idleHint?: ComponentChildren;
}

/** Presentational half of the live preview: just the framed <video> + overlay
 * slot + status line. The play/pause control lives on the camera viewport. */
export function LivePreviewVideo({ ctl, overlay, idleHint }: LivePreviewVideoProps) {
  const { state, videoRef } = ctl;
  return (
    <div class="live-preview">
      <div class="live-video-wrap" hidden={state.kind === 'idle' || state.kind === 'error'}>
        {/* No `controls`: a live feed has nothing to scrub. */}
        <video ref={videoRef} class="live-video" muted playsInline />
        {overlay?.(state.kind === 'playing')}
      </div>

      {state.kind === 'idle' && (
        <div class="live-frame-idle">{idleHint}</div>
      )}
      {state.kind === 'starting' && <div class="live-frame-idle">Connecting to the phone…</div>}
      {state.kind === 'error' && <div class="live-frame-idle error">{state.message}</div>}
    </div>
  );
}
