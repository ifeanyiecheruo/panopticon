# 0018 — The live view's own small encoder, sized by heat and its viewers

**Status:** Accepted · implemented (phone-app, controller), 2026-11-30. Measured on the Pixel 7
Pro. Partly supersedes [`0016`](0016-live-off-the-recording-encoder.md): the live view no longer
copies the recording encoder's output (except as a fallback), and a warm recording phone shrinks
the live view instead of refusing it.

## Context

[`0016`](0016-live-off-the-recording-encoder.md) streamed the recording encoder's own output, to
avoid a second encoder. That ties the live view to whatever the recording is: on the Pixel 7 Pro
at 4K, 3264x1836 at 4Mbit/s, over a weak Wi-Fi link (−65dBm, 16Mbit/s). 0016's 150s measurement
put watching at +10–13% power, almost all of it Wi-Fi; it noted a long soak was never done.

A soak (2026-11-30, 15 minutes per phase, recording throughout, the PC pulling every live segment
as a player would):

| Recording | Viewer | Skin, last 5 min | Thermal status | Sent |
|---|---|---|---|---|
| 4K (encode 3264x1836) | none | 37.4°C, steady | none | ~0 |
| 4K | yes | 38.8°C (+1.4), still climbing | `light` after 3.5 min | 4.2Mbit/s |
| 1024x576 | none | 35.7°C | none | ~0 |
| 1024x576 | yes | 35.5°C (no change) | none | 1.4Mbit/s |

A second 4K-with-viewer run, starting cooler, climbed 1.5°C in 15 minutes and was still rising.
Serving a viewer costs about the same app CPU (+6 percentage points of a core) at either size, and
the camera HAL doesn't move (~146–150%): the heat is in sending 4Mbit/s, not in serving. At
1.4Mbit/s a viewer is invisible in the temperature.

## Decision

### A second, small encoder, only while someone watches

`LiveEncoder` is an H.264 encoder of its own. While a viewer is connected, `CameraGlPipeline` draws
each frame a second time - the same program, texture, view rect and rotated quad as the recording
draw - into its input surface, smaller. Its output feeds `LiveTap` → `LiveHlsRelay` from its own
drain thread. It is created about 1s after `POST /api/live/start` (so the viewer's first hint
arrives first) and released when the broadcast ends; with no viewer the phone does exactly what it
did before. Recording, the recording encoder and the camera session are never touched.

### One size, the smallest of three

`LiveSizing` picks it by long edge:

- **Heat:** 1280 when the phone is cool (or can't say), 960 at `light`, 640 from `moderate`.
  `severe` is the thermal guard's ([`0014`](0014-thermal-safety-shutdown.md)).
- **Viewers:** each request may carry `maxSize=<w>x<h>`, the player's box on screen in physical
  pixels. The smallest current one decides, rounded *up* to 640/960/1280 so nobody is upscaled.
- **The recording's own encode size**, which already holds no more than the zoom's real pixels.

Hints are kept by size with when each was last asked for, and expire after the 15s no-viewer
cutoff - so no viewer IDs, and a viewer who leaves stops counting without saying so. Bitrate is
`EncoderBitrate`'s, capped at 1.5Mbit/s (1280x720: 1.5, 640x360: 0.75), and follows the camera's
measured frame rate.

The hint is a query parameter, not a header (hls.js makes custom headers awkward) or a field on
start only (nothing would expire it). The controller's player sends it on every playlist request,
re-reading its own size each time, and `liveproxy` forwards it.

### Resizing without breaking the stream

Smaller is immediate; larger waits until it has been allowed for 30s, so a phone hovering at a
thermal threshold doesn't restart the live encoder every few seconds. A resize restarts only the
live encoder. `LiveHlsRelay` sees the new SPS/PPS, waits for the new encoder's first keyframe,
starts a new segment there marked `EXT-X-DISCONTINUITY` (with `EXT-X-DISCONTINUITY-SEQUENCE` as
they slide out), and carries on: timestamps are the same sensor clock.

### Warm phones shrink rather than refuse

With its own encoder the live view at `moderate` is 640x360 at 0.75Mbit/s - under a fifth of what
0016's refusal was protecting against - so it is served. The refusal stays for the fallback.

### Fallback

A phone that won't create the second encoder at any ladder size streams the recording encoder's
output as 0016 did (`live.source` = `recordingEncoder`): no hints, and refused while recording from
`moderate`.

## Consequences

Verified on the Pixel 7 Pro (2026-11-30), recording 4K (encode 3264x1836, 4Mbit/s), the PC as
viewer, ffprobe reading every segment:

- Started with `maxSize=1280x720`: the first segment was already 1280x720 at 1.5Mbit/s.
- Hint to 640x360: 640x360 from the next keyframe, ~3s later, at 0.75Mbit/s.
- Hint back to 1280x720: 1280x720 after 49s (15s for the 640 hint to expire, 30s settling).
- 107 segments, no sequence gaps, a discontinuity marked exactly at each change; the only 404s
  were before the first segment existed and after the stop.
- The recording stayed at 3264x1836 and 4Mbit/s, with no pipeline restart.

Visible in `GET /api/camera/health`: `live.size`, `live.cap`, `live.hints`, `live.bitRate`,
`live.source`, and a `liveEncoder` event per change.

Not yet measured: a long soak with the new encoder, and whether a weaker phone (the BLU G5) runs
two encoders or falls back.
