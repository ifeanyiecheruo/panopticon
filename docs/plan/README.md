# Plans

A plan per remaining work item, and the current build/verify status. The design context those
plans build on is in [`../design/`](../design/).

## Status

Both applications are working, **cross-verified** vertical slices — the controller has paired
with the real Pixel 6, synced real clips, driven its camera, and self-unpaired; this is real
interop, not two halves built against a paper spec. Feature slices layered on since the initial
pair→record→sync→view slice: camera selection + manual controls, calibration (with a real
empirical zoom probe), motion-gated recording with GPU fan-out + pre-roll, the segment/clip
model, plain-HLS live view, the controller UX overhaul + selectable resolution + live-start
arming, unpair / force-unpair.

### Built & verified

| Area | State |
|---|---|
| Pair → record → sync → view | done, cross-verified against the Pixel 6 |
| Motion-gated recording (GPU fan-out, pre-roll, gapless rotation) | done (phone); verified on Pixel 6 + BLU G5; **motion thresholds un-tuned**; the ~160s stall/restart cycle on the Pixel 6 at 4K was the SoC suspending out from under the hardware encoder - a `PARTIAL_WAKE_LOCK` fixes it (2h47m clean against a 176s mean); resolved ([`../quirks/camera2-recording-pipeline.md`](../quirks/camera2-recording-pipeline.md)) |
| Segment/clip model + tombstones | done, including the eviction probe that drops a purged clip's tombstone once the phone has evicted it; integration-tested |
| Calibration (empirical zoom probe, model-keyed controller store) | done, verified on Pixel 6 (lit scene) + BLU G5 |
| Camera selection + manual controls (both sides) | done, verified on Pixel 6; no phone-side Compose UI |
| Zoom: viewer-space rect + slider, calibration-driven hardware/GL split | done, verified on Pixel 6; follow-ups in [`../design/components/phone-camera-control.md`](../design/components/phone-camera-control.md) |
| Power state: plugged vs charging (both sides) | done: `/api/status` `plugged`/`powerSource`/`batteryCurrentMa` (1-minute average); plug + bolt / warning plug + arrow on the battery glyph |
| Live view (LL-HLS, both sides) | plain HLS done, verified end to end; LL-HLS implemented, build/unit-verified — on-device soak still pending ([`ll-hls-upgrade.md`](ll-hls-upgrade.md)) |
| Controller master-detail Fleet / Gallery / Trash / Add-phone | done |
| Gapless clip playback (one MSE-fed `<video>`, per-request fMP4 remux) | done, verified in the Wails app: multi-segment and multi-clip play-through, scrubbing, fullscreen, resolution change, 8x, an hour-long run, Trash ([`../design/components/controller-ui.md`](../design/components/controller-ui.md)) |
| Unpair / force-unpair (controller) | done, integration-tested |
| Editable phone addresses, with failover (controller) | done, integration-tested; verified in the app against a real phone whose IP changed (edited in place, kept across a restart) |
| Controller state in a fixed per-user directory | done: `%LocalAppData%\Panopticon` (etc.), `$PANOPTICON_HOME` override, `wails dev` keeps the launch dir; moves an older build's launch-dir state on first run; archive paths stored relative; unit-tested |

### Device coverage

- **Google Pixel 6** (`oriole`, Android 16 / API 36) — primary test device.
- **BLU G5** (Android 9 / API 28) — low-end / old-API check.

See [`../quirks/README.md`](../quirks/README.md) for the device context and what reproduced on
which.

## Remaining work

| Plan | Side | Size |
|---|---|---|
| [`ll-hls-upgrade.md`](ll-hls-upgrade.md) | both | large |
| [`motion-detection-tuning.md`](motion-detection-tuning.md) | phone | medium |
| [`fleet-bulk-actions.md`](fleet-bulk-actions.md) | controller | small–medium |
| [`qr-pairing.md`](qr-pairing.md) | both | medium |
| [`phone-camera-control-ui.md`](phone-camera-control-ui.md) | phone | large |
| [`phone-remaining-screens.md`](phone-remaining-screens.md) | phone | medium |
| [`sync-cadence-and-backoff.md`](sync-cadence-and-backoff.md) | controller | small |
| [`visual-language-pass.md`](visual-language-pass.md) | both | medium |
| [`recording-resolution-tradeoff.md`](recording-resolution-tradeoff.md) | phone | investigate, then medium |
| [`tray-unresponsive.md`](tray-unresponsive.md) | controller | small (soak + steps 2, 4 left) |
| [`battery-optimization-exemption.md`](battery-optimization-exemption.md) | phone (+ controller warning) | small |

No hard ordering. The cross-cutting ones (`ll-hls-upgrade`, `qr-pairing`) need coordinated
phone + controller work; the rest are single-side.

## Plan format

Each plan is: **Goal · Context · Approach · Affected files · Testing · Acceptance · Not in
scope**. Keep them to a page. When a plan is delivered, fold its substance into the relevant
component spec / ADR, delete the plan, and note it under Status above.
