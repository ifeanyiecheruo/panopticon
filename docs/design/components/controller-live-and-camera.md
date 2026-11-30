# controller — live preview & camera control — software design description

*Prerequisite: this description assumes the HLS delivery model and how hls.js plays it —
playlist / sliding window / live edge / DVR, Media Source Extensions, LL-HLS, and the live-config
knobs (`liveSyncDurationCount` etc.). [`../android-media-primer.md`](../android-media-primer.md)
§6 covers it for a generalist; the phone side it consumes is
[`phone-live-pipeline.md`](phone-live-pipeline.md).*

## 1. Introduction

### 1.1 Purpose

Describe the component that shows a phone's camera in Phone detail (LL-HLS video in live mode,
on-demand stills while recording) and drives its camera selection + manual controls from the
same surface in both, including the zoom adjuster whose selections are sent in viewer coordinates
for the phone to resolve.

### 1.2 Scope

Covers `liveproxy.go` and `stillproxy.go` (see also [`controller-runtime.md`](controller-runtime.md)),
`app.go`'s `StartLivePreview` / `StopLivePreview`, `internal/phoneapi/camera.go` and
`snapshot.go`, and the frontend pieces `components/LivePreview.tsx`,
`components/StillPreview.tsx`, `components/CameraControls.tsx`, `components/phonecam/*`,
`vendor/hlsjs/`.

### 1.3 Context

Lives inside Phone detail. Reads camera capabilities + calibration from the phone and the
model-keyed store; plays the live feed through the controller's own server-side proxy so hls.js
never holds the bearer token.

### 1.4 Definitions

| Term | Meaning |
|---|---|
| server-side proxy | `liveproxy` fetches the playlist/segments with the stored token and serves them same-origin |
| stall watchdog | a 2s poll that kicks hls.js (`startLoad()` + seek to `liveSyncPosition`) on stalled progress / buffer-stall / fatal network error, and resets hls.js's ratcheted-up `targetLatency` back to the playlist's `partHoldBack` after a stall-free window |
| `reattach` | re-initialising the player on a camera switch or resolution change |
| rect picker | one shared drag-box over the live `<video>` for Zoom/Focus/Exposure |
| viewer space | `0..1` over the frame on screen — the only coordinate space the controller sends rects in |
| fitted box | the dashed second box during a zoom drag: the smallest rect at the video's aspect ratio *containing* the drag, and exactly what the viewport shows on release |

### 1.5 Acronyms and abbreviations

Linked to their row in [`architecture.md` §1.4](../architecture.md#14-acronyms-and-abbreviations):
[HLS](../architecture.md#acr-hls),
[LL-HLS](../architecture.md#acr-ll-hls),
[CORS](../architecture.md#acr-cors),
[UI](../architecture.md#acr-ui),
[SPA](../architecture.md#acr-spa).

### 1.6 References

- [`../decisions/0007-live-preview-plain-hls.md`](../decisions/0007-live-preview-plain-hls.md),
  [`0008`](../decisions/0008-camera-control-and-multi-camera.md),
  [`0012`](../decisions/0012-ux-shape.md).
- [`../../quirks/live-hls.md`](../../quirks/live-hls.md) — the hls.js workarounds.
- [`../http-api.md`](../http-api.md) — `/api/live/*`, `/api/cameras*`, `/api/camera/*`.
- [`controller-calibration-store.md`](controller-calibration-store.md) — `EffectiveRect`.
- LL-HLS upgrade: [`../../plan/ll-hls-upgrade.md`](../../plan/ll-hls-upgrade.md).

## 2. Design overview

`App` moves a phone into/out of `live` with a retry that tolerates the cold-camera arming `503`;
a recording phone is not moved - it streams while it records
([`0016`](../decisions/0016-live-off-the-recording-encoder.md)). `liveproxy` serves the feed same-origin, forwarding
LL-HLS's blocking-reload query params, the player's `maxSize` hint and byte-range part fetches and
relaying whatever status/`Content-Range` the phone returns. `LivePreview.tsx` plays it with
LL-HLS-tuned hls.js config + a stall watchdog + a latency-ratchet reset, and adds its on-screen
size in physical pixels to every playlist request as `maxSize`, so the phone encodes the live view
no larger than its smallest viewer needs ([`0018`](../decisions/0018-live-view-own-encoder.md)).
`CameraControls.tsx` is the ported phone Preview-screen UI, capability-gated to
`GET /api/camera/capabilities`. Rects it collects (zoom, focus, exposure) are sent exactly as
drawn, in viewer coordinates; the phone resolves them.

## 3. Detailed design

### 3.1 Design entities

| Entity | Type | Responsibility |
|---|---|---|
| `StartLivePreview` / `StopLivePreview` | `App` methods | Start/stop a phone's broadcast. A standby phone is moved into `live` and back (the prior mode is remembered). A recording phone is only asked to stream, and stopping never changes its mode; if it declines (`409`: an older build, or warm) the outcome is `"recording"`, the frontend's cue for stills. Uses `phoneapi.LiveStartAwaitReady` — retries the hinted `503` arming response for ~20s. |
| `stillproxy` | asset-server handler | `GET /still/<phoneId>` → the phone's `GET /api/camera/snapshot`, token server-side. Relays the phone's `409`/`503` status and JSON body so the frontend can tell "stopped recording" from "retry"; an unreachable phone is a `504`. |
| `useStillPreview` + `StillPreviewImage` | hook + view | Polls `/still/<phoneId>` every 2s, one request at a time, only while the preview is on for a reachable recording phone that declined to stream, and the window is visible - the phone renders a still only when asked ([`0015`](../decisions/0015-recording-stills.md)). Keeps the last still up (dimmed, with the reason) through a transient `503`; a `409` stops polling and re-reads the phone's detail. `nudge()` looks again after 1.2s following a control change. |
| `liveproxy` | asset-server handler | Token stays server-side; hls.js fetches same-origin. Forwards `_HLS_msn`/`_HLS_part` on a playlist fetch and any `Range` header on a segment fetch; relays the phone's real status (`200`/`206`/`404`/`416`) and `Content-Range` instead of always assuming `200`. |
| `useLivePreview` + `LivePreview.tsx` | hook + view | hls.js against the local proxy with LL-HLS-tuned config (`lowLatencyMode: true`, `liveSyncDuration(Count)` deliberately left unset, ~20s `maxBufferLength`, patient retries) + a 2s stall watchdog + a periodic `targetLatency` reset back to the playlist's `partHoldBack` after a stall-free window. `reattach()` on a camera switch or resolution change. Bounded manifest-404 retry that resets once the first fragment buffers. |
| `CameraControls.tsx` + `phonecam/*` | UI | Camera switcher (logical + physical sub-cameras); a manual-controls master toggle; capability-gated sliders/toggles. Ported phone Preview interactions: frosted drag-rulers over the live `<video>`, a drag-scroller mode bar, categorical dropdowns, per-slider reset, an "Auto" toggle, a 2s idle-fade. One shared drag-box rect picker for Zoom/Focus/Exposure/area of interest (applies on pointer-up, Esc cancels). Entering auto resets everything but zoom and exposure compensation; while in auto the Auto button's own panel is the area-of-interest picker (one rect sets the AE and AF regions together, both staying automatic), Zoom and Exposure's compensation ruler stay usable without leaving auto, and every other mode button is disabled until Auto is pressed again to leave it. Focus/Exposure rects are manual-mode only. A right-aligned resolution `<select>` re-attaches the player when changed. |
| zoom adjuster | UI | A ruler bound to `zoomRatio` (magnifies about the *current* view's centre) plus the shared rect picker targeting `zoomSelectNorm`. During a zoom drag two boxes are drawn: the drag itself, and the **fitted box**. Because the overlay is `0..1` over the video with no `object-fit` crop, the fitted box is just the smallest *square* containing the drag — the aspect ratio falls out of percentage sizing, with no aspect arithmetic anywhere in the component or the CSS. |
| auto's area tuning | UI | The phone fine-tunes auto for a drawn area by itself ([`0017`](../decisions/0017-area-of-interest-fine-tuning.md)); the controller only draws the area. While one is drawn in auto, `CameraControls.tsx` re-reads the state every 2s and shows `autoTuning` (auto settling, or the exposure bias and focus held and how they compare with auto alone), with a Re-tune button (`App.RetuneArea` -> `POST /api/camera/area-tune`, starting again from auto). Auto takes only the zoom, the exposure compensation and the area: any other key is a `409`, outcome `"conflict"`. Leaving auto seeds the manual sliders from what auto had tuned: the compensation it added on top of the user's, and its focus distance. |
| zoom readback | UI | `glResidual` from the phone drives a "zoom is upscaling, not resolving" note above ~1.5×. |
| `phoneapi/camera.go` | client | Sentinels `ErrUnknownCamera` (404 on switch), `*InvalidControlKeyError{Key,Reason}` (400 naming the rejected key). |

### 3.2 Dependencies

- `phoneapi` (camera + live routes).
- `internal/calibration` (`EffectiveRect`) + the model-keyed store.
- The vendored hls.js (`vendor/hlsjs/`, 1.7.2, Apache-2.0 — not an npm dependency).

### 3.3 Interfaces

- **Provided:** the Phone-detail live section; `App.ListCameras` / `SetActiveCamera` /
  `GetCameraControls` (bundles capabilities + state + the model's calibration cameras) /
  `SetCameraControls`.
- **Required:** `phoneapi`, `internal/calibration`, the vendored hls.js.

### 3.4 Data

- No persisted data of its own. Camera state is written through `/api/camera/state` (persisted on
  the phone); calibration comes from the model-keyed store.

### 3.5 Processing and behaviour

- One camera viewport: live video in both modes, stills only when a recording phone declines to
  stream. The controls and rect pickers work over either, in the same viewer coordinates; only
  the resolution dropdown is disabled while recording (the phone `409`s it).
- The preview is behind an explicit toggle (an eye on the viewport) and starts off, so opening a
  phone never streams by itself. A hidden window drops the player; the phone stops 15s later.
  While the preview is on, the last frame stands in during a feed switch (record ↔ live), so the
  viewport keeps its size.
- The stall watchdog + latency-ratchet reset are the concrete subset of the prototype's hls.js
  workarounds LL-HLS needs to not spiral into permanent rebuffering or a permanently inflated
  target latency.
- **Verified end to end (plain HLS)** against the Pixel 6 (front + back live connect through the
  arming retry; camera state set from the controller round-trips). **LL-HLS**: `liveproxy.go`'s
  new query/Range passthrough and status/Content-Range relaying is covered by
  `liveproxy_test.go`; `LivePreview.tsx`'s new config type-checks; the on-device soak against a
  real phone is still outstanding.

## 4. Design rationale and decisions

- **Plain HLS first, then LL-HLS, both behind a server-side proxy + vendored hls.js** —
  [`0007`](../decisions/0007-live-preview-plain-hls.md).
- **Stills while recording; zoom unfrozen** — [`0015`](../decisions/0015-recording-stills.md).
- **Live video while recording, off the recording encoder; stills as the fallback** —
  [`0016`](../decisions/0016-live-off-the-recording-encoder.md).
- **The live view sized for its smallest viewer and the phone's heat** —
  [`0018`](../decisions/0018-live-view-own-encoder.md): the player hints its size; the phone's own
  small live encoder follows.
- **Camera control on the live surface** —
  [`0008`](../decisions/0008-camera-control-and-multi-camera.md),
  [`0012`](../decisions/0012-ux-shape.md): the ported phone Preview interactions
  (rulers, drag-scroller, one shared rect picker) are load-bearing UX, not stock widgets.
- **The controller sends viewer coordinates and nothing else** — every rect (zoom, focus,
  exposure) travels as drawn over the preview; the phone owns rotation, zoom composition and the
  hardware/GL split ([`../http-api.md`](../http-api.md), "Coordinate spaces";
  [`phone-camera-control.md`](phone-camera-control.md)). The controller therefore needs no sensor
  geometry and no calibration data to draw a correct zoom overlay: the fitted box *is* the
  contract, because the phone compensates in GL for whatever the hardware won't do. That is why
  the older `App.ComputeEffectiveRect` predicted-crop overlay is not what shipped — predicting the
  HAL's crop only matters when the HAL's crop is what you see, and it no longer is.
- **Selections are sent, never remembered** — `applyKeys` strips the `*SelectNorm` fields from
  local state. Retaining one would replay it on the next unrelated patch, and since a zoom
  selection composes onto the current view, replaying it would zoom again every time.
- **A committed change adopts the phone's resulting state** — `SetCameraControls` returns it, so
  the zoom ruler reflects the ratio a *rect* selection produced. Skipped mid-drag, where a late
  response would fight the user's hand.
- **Deferred:** adaptive bitrate, the scoped `/live/*` token —
  [`../../plan/ll-hls-upgrade.md`](../../plan/ll-hls-upgrade.md).
