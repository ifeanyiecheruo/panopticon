# Phone HTTP API — contract

## 1. Introduction

### 1.1 Purpose

Specify the HTTP interface the phone app exposes to paired controllers. This is the
**authoritative** contract for wire shapes and status codes: `phone-app` implements it,
`controller` calls it, and `tools/mock-phone` fakes it.

### 1.2 Scope

All routes under `/api/*` and `/live/*`, plus the auth model. Modeled on the prototype's
`shared/api-contract.md`, reworked for this project's pairing model, multi-camera support, and
device-wide calibration. Component-level design of the code behind these routes is in
[`components/`](components/); this document is the wire contract only.

### 1.3 Definitions

| Term | Meaning |
|---|---|
| segment | one recorded file in the phone's ring buffer — the phone's only unit of footage |
| clip | a contiguous run of segments; assembled **by the controller**, not part of this API |
| mode | `record` / `standby` / `live` — the phone's top-level camera state |
| logical / physical camera | an id `CameraManager` reports / a `"<logical>:<physical>"` sub-sensor of a logical multi-camera |
| capability gate | the declared range or flag a camera-control key is validated against |
| arming | the interval after entering `live` before the camera can broadcast |

### 1.4 Acronyms and abbreviations

Linked to their row in [`architecture.md` §1.4](architecture.md#14-acronyms-and-abbreviations):
[HTTP](architecture.md#acr-http),
[JSON](architecture.md#acr-json),
[HLS](architecture.md#acr-hls),
[LL-HLS](architecture.md#acr-ll-hls),
[TS](architecture.md#acr-ts),
[AE / AF / AWB](architecture.md#acr-ae),
[OIS](architecture.md#acr-ois),
[ISO](architecture.md#acr-iso),
[EV](architecture.md#acr-ev),
[RGGB](architecture.md#acr-rggb),
[API](architecture.md#acr-api) (both senses),
[DVR](architecture.md#acr-dvr).

### 1.5 References

Design rationale is in the decision records, not here:
[0002](decisions/0002-http-api-surface-and-auth.md) (surface + auth),
[0003](decisions/0003-pairing-and-unpairing.md) (pairing),
[0006](decisions/0006-segments-clips-and-tombstones.md) (segments vs clips),
[0007](decisions/0007-live-preview-plain-hls.md) (live),
[0008](decisions/0008-camera-control-and-multi-camera.md) (camera control),
[0009](decisions/0009-calibration-model.md) (calibration),
[0010](decisions/0010-mode-state-machine.md) (mode),
[0015](decisions/0015-recording-stills.md) (stills while recording).
Related quirks: [`../quirks/live-hls.md`](../quirks/live-hls.md),
[`../quirks/manual-camera-controls.md`](../quirks/manual-camera-controls.md),
[`../quirks/calibration-zoom.md`](../quirks/calibration-zoom.md).

## 2. Auth model

Pairing exchanges a controller's public key for a **per-controller bearer token** — not a single
shared secret. Each controller can be revoked without invalidating the others.

```
Authorization: Bearer <per-controller-token>
```

Missing/unknown/revoked token → `401`. No permission tiers: every paired controller has full
access to every route below. `POST /api/pair` is the only unauthenticated route.

Invite generation and controller-registry management (list/revoke other controllers) are **not
HTTP routes** — they are local library functions called by the phone's own UI
(`InviteManager.createInvite()/listPendingInvites()/revokeInvite()`,
`ControllerRegistry.list()/revoke()`). `DELETE /api/pair` (self-unpair) is the single exception,
because the remote party is the one who needs it.

## 3. Route table

### Pairing

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| POST | `/api/pair` | `invite=<code>` | `{ "publicKey": "MCowBQYDK2VwAyEA...", "name": "Ifeanyi's Desktop", "kind": "desktop" }` | `{ "controllerId": "ctl_9b02", "token": "8f2a1c...e91b", "phone": { "phoneId": "ph_a81d", "name": "Garage cam" } }` | Redeems an invite: registers the controller's public key and issues a bearer token. `404` unknown code, `410` expired/already used. |
| DELETE | `/api/pair` | — | — | `{ "unpaired": true }` | Self-unpair: revokes the calling controller's own token. The bearer token *is* the identity being revoked — there's no `controllerId` param, so a controller can never unpair anyone but itself. `401` if the token's already invalid/revoked. |

### Device identity & status

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/device` | — | — | `{ "manufacturer": "Google", "model": "Pixel 9a", "device": "tegu" }` | Hardware identity used to key the controller's device-capability/calibration store. |
| GET | `/api/build-info` | — | — | `{ "appVersionName": "1.4.2", "appVersionCode": 47, "buildType": "release", "gitSha": "a3f9c21" }` | Phone app's own build identity, for compatibility gating. |
| GET | `/api/status` | — | — | `{ "mode": "live", "status": "idle", "cameraHealthy": true, "liveViewers": 0, "storageUsedBytes": 40200000000, "storageCapBytes": 64000000000, "batteryPercent": 78, "charging": true, "plugged": true, "powerSource": "usb", "batteryCurrentMa": 420, "thermal": { "supported": true, "severity": 1, "level": "light", "headroom": 0.62 }, "thermalShutdown": { "active": false, "source": "thermalStatus", "level": "light", "criticalLevel": "severe", "safeLevel": "moderate", "batteryTempC": null, "criticalTempC": 45.0, "safeTempC": 40.0 }, "serverTimeMs": 1755270015231 }` | One-shot snapshot: mode, recording/broadcast state, storage, battery, power, thermal, phone clock. Power is two independent answers, because a phone on a charger too weak for its load is "plugged in" but draining: `plugged` / `powerSource` (`ac`/`usb`/`wireless`/`dock`/`none`, from `EXTRA_PLUGGED`) and `batteryCurrentMa`, the net battery current averaged over the last minute (positive = gaining charge, negative = draining; `null` if the phone can't report it). `charging` is `BatteryManager.isCharging` - the charge *status*, false on that weak charger - kept for older controllers. `thermal` is **not a temperature** — degrees are privileged on Android and are not the useful signal. `severity` is `PowerManager`s own 0..6 scale (`none`/`light`/`moderate`/`severe`/`critical`/`emergency`/`shutdown`), mirrored as `level`; `headroom` is a 0..1+ forecast to the throttling threshold (Android 11+, `null` otherwise). `supported` is `false` on Android < 29, which cannot report thermal state at all — the controller draws no thermal icon for those, since "cannot say" is not "cool". `status` is `recording` / `idle` / `unavailable` / `stopped`, or **`overheated`**, which wins over all of them. `thermalShutdown` is the thermal guard ([0014](decisions/0014-thermal-safety-shutdown.md)). While `active`, camera work is shut down and `mode` is the mode that resumes once the phone cools. `source` is what it judges by. `thermalStatus` (Android 10+, the only signal used where it exists) trips at `criticalLevel` and resumes at `safeLevel` (`thermalCriticalLevel` / `thermalSafeLevel` in `/api/config`, default `severe` / `moderate`); `level` is the current one. `batteryTemperature` (the fallback on older phones) trips at `criticalTempC` and resumes at `safeTempC`; `batteryTempC` is the reading, and `null` under any other source. With `none` the phone can't report either and never trips. Resuming needs the safe point held for 2 minutes. `reason` (the source that tripped it) and `sinceMs` are present only while `active`. Absent from phones on older builds. |
| GET | `/api/config` | — | — | `{ "deviceName": "Garage cam", "motionSensitivity": "medium", "storageCapBytes": 64000000000, "ringBufferMaxAgeMs": 604800000, "thermalCriticalLevel": "severe", "thermalSafeLevel": "moderate", "thermalCriticalTempC": 45.0, "thermalSafeTempC": 40.0, "snapshotJpegQuality": 85 }` | Reads persisted device configuration. (`rotationDegrees` moved to `/api/camera/*` — it's a camera-pipeline setting.) |
| POST | `/api/config` | — | `{ "deviceName": "Garage cam", "motionSensitivity": "high" }` | *(full resulting config document)* | Batch-updates any subset of device config. The thermal guard's thresholds ([0014](decisions/0014-thermal-safety-shutdown.md)) come in two pairs, and the guard reads both on every 10s sample. `thermalCriticalLevel` / `thermalSafeLevel` are thermal-status names (`none`/`light`/`moderate`/`severe`/`critical`/`emergency`/`shutdown`, case-insensitive, stored lowercase), applied on phones with Android's thermal-status API. Critical must be `light`..`critical`, and safe must be below it. `thermalCriticalTempC` / `thermalSafeTempC` apply only on phones without that API. Critical must be 20–60°C, and safe at least 1°C below it. Each pair is checked against the stored value of whichever half is omitted; a pair that fails is a `400`. `snapshotJpegQuality` is the JPEG quality of the stills served while recording (`GET /api/camera/snapshot`), 10–100, default 85; it applies from the next still, and anything outside the range is a `400`. |

### Mode

Modes: `record` (motion-gated recording pipeline owns the camera), `standby` (camera released —
the only state calibration / live preview can take it from), `live` (live-preview pipeline —
implemented as **LL-HLS**; see Live view below). **`record` is sticky**: it takes precedence
over every other camera-using feature, and you must move to `standby` *explicitly* before any of
them can run.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/mode` | — | — | `{ "mode": "record" }` | Current top-level mode. |
| POST | `/api/mode` | — | `{ "mode": "standby" }` | `{ "mode": "standby" }` | Switches mode. All transitions are allowed. `record` ⇄ `live` is one flag on one pipeline ([`0016`](decisions/0016-live-off-the-recording-encoder.md)): the camera and a live viewer's stream carry on. (Phones on builds before that answer `live` from `record` with a `409` — go via `standby`.) `live` with no live viewer for 2 minutes drops to `standby` on its own. No-op `200` if already there. While overheated (`/api/status` `status:"overheated"`), `record` and `standby` are recorded and take effect once the phone cools; `live` is a **`503`** (`{"error":"phone is overheated; live preview is unavailable until it cools"}`). |

### Cameras (selection)

`cameraIdList` returns *logical* cameras only, so the catalog also emits `"<logical>:<physical>"`
ids for each physical sub-camera of a logical multi-camera (API 28+). Opening one opens the
*logical* device but pins the session's outputs to that physical sensor via
`OutputConfiguration.setPhysicalCameraId`. On the Pixel 6 this exposes `0:2` (wide) and `0:3`
(ultra-wide); the BLU G5 (single sensor per facing) just lists `0`/`1`.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/cameras` | — | — | `{ "cameras": [ { "cameraId": "0:3", "facing": "back", "label": "Ultra-wide", "focalLengthMm": 2.35, "isActive": false }, { "cameraId": "0", "facing": "back", "label": "Wide (auto)", "focalLengthMm": 6.81, "isActive": true }, { "cameraId": "1", "facing": "front", "label": "Front (auto)", "focalLengthMm": 2.51, "isActive": false } ] }` | Lists selectable cameras (logical ids + `"<logical>:<physical>"` sub-cameras) and which is active. `label` is a wide/ultra-wide/tele/front heuristic from relative focal length; a bare logical id gets a "(auto)" suffix. |
| POST | `/api/cameras/active` | — | `{ "cameraId": "0:3" }` | `{ "activeCameraId": "0:3" }` | Switches active camera. Disruptive reconfigure — the service rebuilds the running pipeline (a switch mid-recording ends the current clip). Persisted in `DeviceConfig.activeCameraId`. `404` unknown `cameraId`. |

### Camera control

The applied state persists in `DeviceConfig.cameraControls` and is re-applied to whichever
pipeline (`record` or `live`) is running — a state dialled in while watching the live preview
also governs recording. Verified on the Pixel 6 (API 36) and BLU G5 (API 28).

`manualControlEnabled` is the master switch. With it `false` (auto) the phone ignores every key
except the zoom (`zoomViewNorm`) and an **area of interest**: `aeRegionNorm` and `afRegionNorm`,
applied with AE metering and continuous AF left on, biased to the box. The controller sets both
regions from one rect. With it `true` every key applies, as described below.

**Auto belongs to the phone** ([0017](decisions/0017-area-of-interest-fine-tuning.md)). The only
keys it takes are the zoom (`zoomRatio`, `zoomSelectNorm`, `zoomViewNorm`), the exposure
compensation (`aeExposureCompensation`, a bias auto exposure applies) and the area
(`aeSelectNorm` / `afSelectNorm`, `aeRegionNorm` / `afRegionNorm`). Any other key in a patch that
leaves the camera in auto is **`409 {"error": "...", "key": "<the first one>"}`**; `false` for
`manualExposure` / `manualFocus` / `manualWhiteBalance` / `aeLock` is accepted (it means "auto").
Entering auto drops the other keys from the stored set. With no area drawn (an **implicit** area,
the whole frame) exposure and focus are the HAL's alone. With one drawn (**explicit**) the phone
lets the HAL's auto settle on it, then fine-tunes from there by itself in small, slow nudges -
more exposure compensation on top of AE and the user's own (at most 1 EV more; a new
`aeExposureCompensation` starts it over), and a focus distance held near AF's (only
where that keeps AF's sharpness) - each kept only if it helps; `GET` reports where that stands as
`autoTuning`. Phones on older builds accept manual
keys in auto (ignoring them) and report no `autoTuning`.

**The concrete `keys` set** (`CameraControlKeys`; a null/absent field = leave that control on
auto). `POST` replaces the `keys` object wholesale — send the full desired set.

#### Coordinate spaces, and why some keys are request-only

Every rect the controller sends is in **viewer space**: `0..1` over the frame the user is
actually looking at — the live view, or a still while recording (both render the same view) —
already rotated by `rotationDegrees`, already cropped by whatever zoom is in effect. The controller never converts to sensor coordinates and never needs
to know the sensor's geometry; the phone owns every transform
(`camera/ViewportRect.kt`, `camera/ZoomSolver.kt`).

That makes a viewer-space rect a **relative** instruction ("zoom into *this* part of what I'm
seeing now"), which cannot share a field with the absolute state it produces — drawing the same
box twice must zoom twice, and a read-modify-write of the absolute state must not be mistaken
for a fresh draw. So the rect keys are split:

| | field | space | meaning |
|---|---|---|---|
| **request-only** (`POST`) | `zoomSelectNorm`, `afSelectNorm`, `aeSelectNorm` | viewer | a **fresh selection**, always. Present ⇒ the user just drew it. Never returned by `GET`. |
| **response-only** (`GET`) | `zoomViewNorm` | frame (`0..1` over the *un-zoomed* view, pre-rotation) | the resulting **absolute** state. Echoing one back in a `POST` is ignored. |
| **response-only** (`GET`) | `afRegionNorm`, `aeRegionNorm` | sensor active array | as above; these are metering rects the HAL consumes directly, so they stay in its coordinates. |

`zoomSelectNorm` is composed onto the current view, so selections compound. The phone is free to
widen a selection to the output aspect ratio (it fits the smallest output-aspect rect that
*contains* the selection, so nothing the user boxed is ever cropped away) — the controller draws
that same fitted rect as a second overlay, and it is exactly what the viewport shows afterwards.

The phone decides how much of the zoom the **camera** can do and how much GL must finish, against
its own calibration sweep. The camera is only ever asked for a **centred** magnification whose
field of view still fully contains the requested view, so it can never crop past the selection;
everything off-centre, and any remainder, is made up by cropping and upscaling the texture in GL.
That upscale adds no detail — the capture resolution and the camera→`SurfaceTexture` buffer size
are deliberately left alone, so a heavy GL residual reads as soft rather than costing bandwidth
and thermals. `GET` reports both `hwZoomRatio` and `glResidual`, so the UI can say where the zoom
came from. An uncalibrated phone simply gets `hwZoomRatio: 1` and does it all in GL.

| key | Camera2 mapping | capability gate |
|---|---|---|
| `zoomRatio` (float) | magnification relative to the un-zoomed view, **about the current view's centre** (the slider). Resolved by `ZoomSolver` into a hardware request + a GL residual, exactly as a rect is — it is not passed to the HAL directly. | `zoomRatioRange` |
| `zoomSelectNorm` `{l,t,r,b}` 0..1 *(request-only)* | a freshly-drawn zoom rect in **viewer** space. Fitted to the output aspect ratio, composed onto the current view, then resolved by `ZoomSolver`. **Exclusive** with `zoomRatio` in one request; the rect wins. | must be a sane sub-rect of 0..1 |
| `zoomViewNorm` `{l,t,r,b}` 0..1 *(response-only)* | the resulting absolute view, as a fraction of the **un-zoomed** view rather than of the sensor array — so it is answerable in `standby`, when no pipeline is running and the output-aspect trim isn't known yet. Alongside it `GET` reports `hwZoomRatio` (what the HAL was actually asked for) and `glResidual` (the leftover magnification GL makes up), so the UI can show where the zoom is coming from. | — |
| `aeExposureCompensation` (int) | `CONTROL_AE_EXPOSURE_COMPENSATION` | `aeCompensationRange` |
| `aeLock` (bool) | `CONTROL_AE_LOCK` (metering freeze, not a manual-exposure dial) | — |
| `manualExposure` (bool) + `sensorExposureTimeNs` + `sensorSensitivityIso` | `CONTROL_AE_MODE=OFF` + `SENSOR_EXPOSURE_TIME` + `SENSOR_SENSITIVITY` | `hasManualSensor` (`REQUEST_AVAILABLE_CAPABILITIES` ∋ `MANUAL_SENSOR`) |
| `aeRegionNorm` `{l,t,r,b}` 0..1 | `CONTROL_AE_REGIONS` (one max-weight `MeteringRectangle`, active-array coords) — spot metering. In manual, applied **only alongside `manualExposure`**, as the alternative to the shutter/ISO dials (region → AE stays metering, biased to the box; dials → `AE_MODE=OFF`). The controller sends exactly one. | `maxAeRegions > 0`; sane sub-rect of 0..1 |
| `manualFocus` (bool) + `lensFocusDistanceDiopters` | `CONTROL_AF_MODE=OFF` + `LENS_FOCUS_DISTANCE` | `hasManualFocus` (`LENS_INFO_MINIMUM_FOCUS_DISTANCE > 0` + `AF_MODE_OFF`) |
| `afRegionNorm` `{l,t,r,b}` 0..1 | `CONTROL_AF_MODE=CONTINUOUS_VIDEO` + `CONTROL_AF_REGIONS` (one max-weight `MeteringRectangle`) — drag-to-focus. In manual, applied **only alongside `manualFocus`**, as the alternative to the distance dial (region → continuous AF on the box; dial → `AF_MODE=OFF` + fixed distance). The controller sends exactly one. | `maxAfRegions > 0`; sane sub-rect of 0..1 |
| `awbMode` (int) | `CONTROL_AWB_MODE` (0 off / 1 auto / 2 incandescent / … / 8 shade) | must be in `awbModes` (`CONTROL_AWB_AVAILABLE_MODES`, deduped) |
| `manualWhiteBalance` (bool) + `wbRedGain` / `wbGreenGain` / `wbBlueGain` | `AWB_MODE_OFF` + `COLOR_CORRECTION_MODE=TRANSFORM_MATRIX` + identity `COLOR_CORRECTION_TRANSFORM` + `COLOR_CORRECTION_GAINS` (RGGB, green used for both G channels). Wins over `awbMode`. | `hasManualWhiteBalance` (`REQUEST_AVAILABLE_CAPABILITIES` ∋ `MANUAL_POST_PROCESSING`); gains in `wbGainRange` (fixed `1.0..8.0` — Camera2 declares none) |
| `videoStabilizationMode` (int) | `CONTROL_VIDEO_STABILIZATION_MODE` (0 off, 1 on, 2 preview-stabilization API 33+) | must be in `videoStabilizationModes` (`CONTROL_AVAILABLE_VIDEO_STABILIZATION_MODES`, deduped) |
| `opticalStabilizationMode` (int) | `LENS_OPTICAL_STABILIZATION_MODE` (0 off, 1 on) | must be in `opticalStabilizationModes` (`LENS_INFO_AVAILABLE_OPTICAL_STABILIZATION`, deduped) |

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/camera/capabilities` | `cameraId=1` *(optional, defaults to active)* | — | `{ "cameraId": "0", "zoomRatioRange": {"lo":0.67,"hi":7.0}, "zoomViaRatioApi": true, "aeCompensationRange": {"lo":-24,"hi":24}, "aeCompensationStepMilliEv": 166, "exposureTimeRangeNs": {"lo":26503,"hi":8310343667}, "sensitivityRange": {"lo":44,"hi":11377}, "minFocusDistanceDiopters": 9.52, "hasManualSensor": true, "hasManualFocus": true, "hasManualWhiteBalance": true, "wbGainRange": {"lo":1.0,"hi":8.0}, "awbModes": [0,1,2,3,4,5,6,7,8], "videoStabilizationModes": [0,1,2], "opticalStabilizationModes": [0,1], "maxAeRegions": 3, "maxAfRegions": 1, "outputResolutions": ["1920x1080","1280x720","854x480"], "physicalCameraIds": ["2","3"], "croppingType": "CENTER_ONLY", "activeArrayWidth": 4080, "activeArrayHeight": 3072 }` | Declared per-key ranges for a camera; pure `CameraCharacteristics` read, works in any mode. Optional `cameraId` previews another camera without switching. `404` unknown `cameraId`. |
| GET | `/api/camera/state` | — | — | `{ "cameraId": "0", "rotationDegrees": 0, "videoResolution": "3840x2160", "recordingResolution": "1024x576", "manualControlEnabled": false, "keys": { "zoomRatio": null, "...": null } }` | Current manual-control state (from `DeviceConfig`), including `rotationDegrees` (0/90/180/270), `videoResolution` (the viewing/broadcast size, one of `capabilities.outputResolutions`) and `recordingResolution` (**derived, read-only** — see below). Also, read-only: `areaNorm`, auto's explicit area of interest in the **output frame's** own `0..1` coordinates (rotated, zoomed, clipped; the same rect `GET /api/segments/:filename/aoi` reports), `null` in manual, with no area, or when it is out of view; and `reported` — `{ "exposureTimeNs", "sensitivityIso", "focusDistanceDiopters" }` from the latest `CaptureResult`, i.e. what auto actually chose — `null` in `standby`; and `autoTuning`, where the phone's fine-tuning for an explicit area stands — `{ "state": "waiting" | "tuning" | "failed" | "unsupported", "exposureCompensation", "exposureBiasEv", "focusDistanceDiopters", "contrast", "phoneContrast", "sharpness", "phoneSharpness", "tunedAtMs", "message" }`, where `waiting` is the HAL's auto settling on the area before tuning starts, `exposureCompensation` is the compensation added to AE (in `aeExposureCompensation` steps; `exposureBiasEv` in stops; `null` when exposure isn't tuned), a `null` focus means AF is kept, `contrast` (tone entropy, bits) / `sharpness` are now and `phoneContrast` / `phoneSharpness` what the HAL's auto alone gave, and `tunedAtMs` is when the last nudge that helped was kept — `null` with no explicit area, in manual, or in `standby`. All three absent from older builds. |
| POST | `/api/camera/state` | — | `{ "manualControlEnabled": true, "rotationDegrees": 90, "videoResolution": "1920x1080", "keys": { "zoomRatio": 2.0, "aeExposureCompensation": -2 } }` | *(resulting state, same shape as GET)* | Validate-then-apply against the **active** camera's capabilities: `400 {"error": "...", "key": "zoomRatio"}` on the first offending key, applies nothing. Any subset of `manualControlEnabled` / `rotationDegrees` / `videoResolution` / `keys` may be sent; omitted fields are left unchanged. `rotationDegrees` must be one of 0/90/180/270; `videoResolution` must be one of the camera's `outputResolutions`. `recordingResolution` is derived and **cannot be set**. A `videoResolution` change rebuilds the running pipeline. **`409 {"error": "frozen while recording", "key": "videoResolution"}`** for a `videoResolution` change while the mode is `record` — see below. **`409 {"error": "the camera is in auto, …", "key": "aeExposureCompensation"}`** for a manual control while the camera is (or this patch leaves it) in auto — see "Auto belongs to the phone" above. Accepted + persisted even in `standby` (applied when a pipeline next starts). |
| POST | `/api/camera/area-tune` | — | `{}` | `{ "started": true }` (`202`) | Start fine-tuning the explicit area of interest again from the HAL's own auto; progress shows in `GET /api/camera/state`'s `autoTuning`. **`409`** with no explicit area (manual, or none drawn) or no camera open (`standby`). `404` from older builds. |


### Viewing vs recording resolution

`videoResolution` is what the camera streams at, for RECORD and LIVE alike. `recordingResolution`
is reported alongside it, read-only: what the encoder runs at, for recordings and the live view.
It is `videoResolution`, or smaller when GL makes up part of the zoom by magnifying
(`glResidual` > 1): that part is a plain upscale of `videoResolution / glResidual` stream pixels,
so encoding above that spends encoder work - heat - on interpolated pixels. It is the smallest
offered size at the same aspect ratio that still holds them, allowing 5% short (at 8.8x on the
Pixel 7 Pro, 1.71x of it GL: `1792x1008` streamed, `1024x576` encoded). Only GL's part of the zoom
counts; the camera's part costs no detail (below). The encoder moves to a new size by a pipeline
rebuild once the zoom has held for 5s, between segments - never inside one - so after a zoom
change `recordingResolution` can lead what is being encoded by a few seconds, or until the clip
being written ends.

RECORD used to reduce the *stream* for zoom (to `1024x576` at 4.2x on a Pixel 6), on the reasoning that
digital zoom is a crop-and-upscale. That stopped holding once most of the zoom moved into the
camera (`CONTROL_ZOOM_RATIO`): the ISP crops the sensor and reads the crop out at the *stream*
size, so a smaller stream discarded real detail, and recordings came out visibly softer than the
live preview (2026-09-29: ~640 real pixels across the view against ~2400). The stream stays at
`videoResolution`; only the encoder is sized down.

The bitrate follows what the encoder is fed: `recordingResolution` times the frame rate the camera
is actually delivering, at the bits per pixel the old flat 4Mbit/s gave `1792x1008` at 30fps,
between 0.75 and 4Mbit/s (`1024x576` at 30fps is 1.3Mbit/s). The size half is set when the encoder
is built; the frame-rate half is re-checked every 5s and changed live, without a rebuild, when it
is off by more than 15% - low light stretching exposure is the usual cause. Recordings and a live
view carry the same rate, so it sets a live viewer's Wi-Fi load too. The phone's camera health
shows it as the `encoder.bitRate` gauge, with a `bitRateChanged` event for each live change.

### What is frozen while recording

Only `videoResolution`: a change is rejected with `409` while the mode is `record`. It fixes the
encoder's size when the pipeline starts, so honouring it mid-recording would mean a rebuild, a
real hole in the footage, and segments of two sizes inside one clip. To change it,
`POST /api/mode {"mode":"standby"}`, change it, then go back to `record`.

Everything else stays live, zoom included ([0015](decisions/0015-recording-stills.md)). A zoom is a
repeating-request re-issue plus a GL crop, with no rebuild, and the motion gate treats it as the
camera's own disturbance, so it does not start a clip; a clip already recording simply reframes.
Exposure, focus and white balance do not change how many real pixels the frame carries and apply
through the same light path. The shot is framed against stills (below).

### Calibration (device-wide)

A **real empirical zoom probe**: for every camera, at every `StreamConfigurationMap` output
size, it applies a geometric range of zoom requests (`CONTROL_ZOOM_RATIO` on API 30+,
`SCALER_CROP_REGION` on every API) and records what the HAL actually did — the effective crop
rect (`effectiveCropNorm`), whether the requested ratio/position was honoured, which physical
camera was active (optical↔digital crossover), and a frame-sharpness score. Result body carries
`deviceIdentity`, and per camera `opticalRange` / `digitalRange` / `crossoverRatio` /
`positionHonored` / `qualityCollapseRatio` / `perResolution` (the full `ZoomSample` list) plus a
thin `steps` summary; the exact shape is `phone-app`'s `calibration/CalibrationModels.kt` ↔
`controller`'s `internal/phoneapi/calibration.go`. Needs exclusive camera access, so it only
runs from `standby`.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| POST | `/api/calibration/start` | — | `{}` | `{ "runId": "cal-8f2a1c", "status": "running", "startedAtMs": 1755270000000, "cameraIds": ["0", "2", "1"], "resumedFromRunId": null }` | Sweeps every camera the device reports. **Resumes** the in-progress sweep (`"complete": false`) if the same app version wrote it: every (camera, resolution) step it already holds is skipped, and `resumedFromRunId` names the run it picks up from. Otherwise it starts fresh. Either way the completed result keeps serving each camera until this sweep finishes that camera. `409` if already running, **`409` if the phone is in `record` mode** (`{"error":"stop recording on the phone before calibrating"}`), `409` while overheated (`{"error":"phone is overheated; calibration is unavailable until it cools"}`; a running sweep is cancelled at the trip), `422` if the device reports no cameras. |
| GET | `/api/calibration/status` | `runId=` | — | `{ "runId": "cal-8f2a1c", "status": "running", "currentCameraId": "2", "camerasCompleted": 1, "camerasTotal": 3, "currentStep": "1920x1080", "stepsCompleted": 4, "stepsTotal": 24, "progressWithinStep": { "index": 9, "total": 14 } }` | Poll target. `currentStep` is the output size being swept; `progressWithinStep` is the zoom step. `status` is `running`, `completed`, `partial` or `error`. A stopped sweep is always `partial`: its in-progress result is on disk from the moment it starts (empty until its first step), so the next `start` resumes it; after an app restart an in-progress sweep still reports `partial`. There is no separate cancelled state: either a sweep finished (`completed`), or one is in progress and resumable (`partial`). |
| DELETE | `/api/calibration/:runId` | — | — | `{ "cancelled": true }` | Cooperative stop; completed steps keep partial results. Each (camera, resolution) step is persisted to the in-progress sweep as it finishes, so the next `start` resumes from there and only the step in flight is lost. |
| DELETE | `/api/calibration` | — | — | `{ "erased": true }` | Erases this phone's calibration: the completed result and any in-progress sweep. `409` while a sweep is running (cancel it first). |
| GET | `/api/calibration/result` | `runId=` *(optional)* | — | *(see the note above — `runId`, `runAtMs`, `deviceIdentity`, `cameras.{id}.{opticalRange,digitalRange,crossoverRatio,positionHonored,qualityCollapseRatio,perResolution,steps,runId,runAtMs}`, `complete`)* | **Without `runId`, the completed result**: each camera's most recent *finished* calibration, stamped with the `runId`/`runAtMs` that finished it (cameras can come from different runs; the top-level pair is the latest). A camera is replaced only when a newer sweep finishes it, so a re-run that is stopped part-way leaves the old data serving. Written to disk, so an already-calibrated phone serves it on every request without re-running, including after an app restart. `404` if no camera has ever finished. **With `runId`**, that run's document: the completed result if that run last wrote it, or the in-progress sweep (`complete: false`), where steps it never reached are simply absent (a camera it never started has no entry; a started one lists only its finished resolutions, and its summary fields come from those). `complete` and the per-camera stamps are absent on phones that predate them. |

### Camera health (diagnostics)

**Not a stable contract, and nothing renders it yet.** A loosely-typed dump of per-camera
pipeline counters, added to characterise the recording pipeline's restart cycle from a phone that
has been running for hours rather than from a `logcat` session that happens to be attached at the
right moment — the one that turned out to be the SoC suspending out from under the hardware
encoder (see [`../quirks/camera2-recording-pipeline.md`](../quirks/camera2-recording-pipeline.md)).
After a long screen-off recording run, the fields that tell failures apart:

| Field | Reads as |
|---|---|
| `meanUpMsByEndReason.stall` | absent is healthy; anything near a ~160s floor is the suspend failure back |
| `gauges.lastFailure.cameraFrameAgeMs` vs `…encodedOutputAgeMs` | fresh frames + stale output = the suspend failure |
| `gauges.lastFailure.swapFailuresThisRun` | non-zero moves the fault to EGL, not the codec |
| `counters.captureBufferLost` | the separate buffer-delivery fault, not this one |
| `gauges.motion.disturbancesExpired` | non-zero means a `MotionGate` pairing bug, not a camera fault |

Only the envelope (`generatedAtMs`, `processUptimeMs`, `cameras`) is fixed. Inside `cameras`, each
key is `"<role>:<cameraId>"` (`role` being `record` or `live`, since the same physical camera
behaves differently under the two pipelines) and the value's fields are free-form: a new probe is
a one-line change on the phone with no wire type and no controller model to keep in step. Counters
are process-lifetime and reset when the app restarts — what they measure is *pipeline* restarts,
which happen many times per hour inside one process.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/camera/health` | — | — | `{ "generatedAtMs": 1758300000000, "processUptimeMs": 3600000, "cameras": { "record:0": { "cameraId": "0", "role": "record", "runs": 23, "runsEnded": 22, "currentUpMs": 41000, "lastUpMs": 155000, "meanUpMs": 158000, "upMsMin": 152000, "upMsMax": 235000, "meanUpMsByEndReason": { "stall": {"count": 21, "meanUpMs": 161000, "totalUpMs": 3381000}, "stopped": {"count": 1, "meanUpMs": 9000, "totalUpMs": 9000} }, "counters": { "captureFailed": 0, "captureBufferLost": 0, "segmentPublished": 23 }, "gauges": { "recordingSize": "3840x2160", "measuredFps": "29.98", "lastFailure.reason": "stall", "lastFailure.cameraFrameAgeMs": 4102, "lastFailure.captureResultAgeMs": 4098, "lastFailure.encodedOutputAgeMs": 4001, "motion.disturbancesExpired": 0 }, "recent": [ { "atMs": 1758299840000, "event": "runEnded:stall", "detail": "encoder output stalled for 4000ms" } ] } } }` | Per-camera pipeline health. Read-only; same bearer auth as every other route. |

### Live view

**LL-HLS** (~1s `.ts` segments, 16-segment sliding window, ~333ms `EXT-X-PART` byte-range parts,
`#EXT-X-VERSION:9`, `EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK≈1s`). Glass-to-glass
latency close to `PART-HOLD-BACK` (down from plain HLS's ~4–6s — see
[`../design/decisions/0007-live-preview-plain-hls.md`](decisions/0007-live-preview-plain-hls.md)).
The stream comes off the live view's own small encoder (`LiveEncoder` → `LiveTap` →
`LiveHlsRelay` → hand-rolled `TsMuxer`; `MediaMuxer` can't emit MPEG-TS), which the camera
pipeline draws each frame into, smaller, while someone is watching
([`0018`](decisions/0018-live-view-own-encoder.md)), in `record` and `live` alike: `live` is the
recording pipeline with recording off. `POST /api/live/start` begins
broadcasting; a 15s no-request inactivity watchdog ends it, and `live` with no viewer for 2
minutes drops to `standby`. Switching between `record` and `live` doesn't interrupt the stream.

**Size.** One live size for all viewers: the smallest of what heat allows (1280 on the long
edge when cool, 960 at `light`, 640 from `moderate`), what the smallest current viewer asked for
(`maxSize`, below, rounded up to 640/960/1280 so nobody is upscaled), and the recording's own
encode size. Bitrate follows the size and frame rate as the recording's does, capped at 1.5Mbit/s.
The size shrinks at once and grows only after the larger size has been allowed for 30s; each
change restarts the live encoder only, and the playlist marks it `EXT-X-DISCONTINUITY`. The
recording is never touched. `GET /api/camera/health` shows `live.size`, `live.cap`, `live.hints`,
`live.bitRate` and `live.source`.

**Viewer hint.** `maxSize=<w>x<h>` - the player's box on screen, in physical pixels - on
`POST /api/live/start` and on every playlist or segment request. The phone keeps each size until
no request has carried it for 15s, so a viewer who leaves stops counting without saying so.
Malformed values are ignored. No hint is no preference: heat and the recording decide.

**Fallback.** A phone that won't run a second encoder beside the recording's streams the recording
itself, as before 0018 (`live.source` = `recordingEncoder`): same size and bitrate as the
recording, no hints, and refused while recording from thermal `moderate`. The stream opens on the
next keyframe (one is requested at start). `/live/*` is behind the normal bearer token — the controller
proxies these server-side, so hls.js fetches same-origin (the prototype's separate GET-only
scoped token is deferred). See [`../quirks/live-hls.md`](../quirks/live-hls.md).

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| POST | `/api/live/start` | `maxSize=<w>x<h>` *(optional viewer hint)* | `{}` | `{ "started": true, "viewerCount": 1 }` | Idempotently begins broadcasting, in `live` or `record` mode; `409` in `standby`, which has no camera open. A warm phone shrinks the live view rather than refusing it ([`0018`](decisions/0018-live-view-own-encoder.md)); only a phone streaming the recording itself (the fallback) answers **`409 { "error": "phone is warm (thermal moderate): no live view while recording, stills only" }`** in `record` from thermal status `moderate` up, which also ends a stream already running ([`0016`](decisions/0016-live-off-the-recording-encoder.md)) - use `GET /api/camera/snapshot` instead. Phones on builds before this answer `409` in `record` too. `503 { "error": "camera still starting", "retryAfterMs": 2000 }` (plus a `Retry-After` header) while the camera is still arming — a cold front-facing camera can take several seconds; the caller should retry until it succeeds. `503 { "error": "live camera unavailable" }` (no `retryAfterMs`) is a hard failure — do not retry. `503 { "error": "phone is overheated; …" }` while the thermal guard has the camera shut down — do not retry until `/api/status` stops reporting `overheated`. |
| DELETE | `/api/live/stop` | — | — | `{ "stopped": true, "viewerCount": 0 }` | Explicit stop (usually unnecessary — 15s inactivity watchdog handles it). |
| GET | `/live/live.m3u8` | `_HLS_msn=`, `_HLS_part=` *(both optional; LL-HLS blocking reload)*, `maxSize=<w>x<h>` *(optional viewer hint)* | — | *(text `application/vnd.apple.mpegurl`)* | Rolling LL-HLS playlist. With `_HLS_msn` (optionally `_HLS_part`), blocks up to ~4× the part target duration until that part/segment exists instead of returning immediately. `404` before broadcasting starts, `409` in `standby`. |
| GET | `/live/live-<n>.ts` | — (a `Range: bytes=<start>-<end>` request header, not a query param, selects an in-progress part) | — | *(binary `video/mp2t`)* | A finalized segment: full body, `200`. Not yet finalized: with a `Range` header matching a byte range this segment's playlist entry advertised (`EXT-X-PART`/`EXT-X-PRELOAD-HINT`), `206` + `Content-Range` for whatever's been muxed so far, or `416` if that range isn't there yet. `404` once fully rolled out of the window. |

### Stills while recording

The phone can't run the live encoder alongside the recording one, so while it records, the
controller frames the shot against JPEG stills instead
([0015](decisions/0015-recording-stills.md)). A still is exactly what is being recorded (same
zoom, trim and rotation) scaled to at most 960px on its longer edge, encoded at
`snapshotJpegQuality` from `/api/config` (default 85). It is rendered **only when
requested**: nothing is produced while nobody asks. A still under 1s old is shared between
requests, so polling faster than once a second returns the same picture - unless the caller asks
for a fresher one with `maxAgeMs` - to see the effect of a setting just applied, say. Stills are
served in `live` too: it is the same pipeline.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/camera/snapshot` | `maxAgeMs` (0–1000, default 1000) | — | *(binary `image/jpeg`)* | A still of what the camera pipeline encodes, from the next camera frame (or the last still, if younger than `maxAgeMs`; `0` always takes the next frame). `X-Captured-At-Ms` header: phone-clock epoch ms of the frame. **`409`** in `standby` (no camera open). Older builds ignore `maxAgeMs` and `409` in `live` too. **`503 { "error": "camera still starting", "retryAfterMs": 2000 }`** + `Retry-After` while the recording pipeline is (re)starting or not delivering frames: retry. `503 { "error": "phone is overheated; …" }` (no `retryAfterMs`) while the thermal guard has the camera shut down. |

### Segments (sync)

A **segment** is one recorded file in the ring buffer. Grouping contiguous segments into a
user-facing **clip** is a controller/UX concern (the controller does it on sync, by time gap) —
**not part of this API**. The phone only ever lists, serves, and deletes individual segments.

| Method | URL | Query params | Example request body | Example response body | Description |
|---|---|---|---|---|---|
| GET | `/api/segments` | `since=<epochMs>` | — | `{ "segments": [ { "filename": "clip_0004123.mp4", "url": "/api/segments/clip_0004123.mp4/file", "createdAtMs": 1755270012000, "durationMs": 8000, "endMs": 1755270020000, "sizeBytes": 2100000, "width": 1920, "height": 1080 } ] }` | Delta-pull of segments created after `since` (default `0` = everything on disk). |
| POST | `/api/segments/missing` | — | `{ "filenames": ["clip_20260929_171502_3fa1.mp4", "clip_20260929_171512_9b0c.mp4"] }` | `{ "missing": [1] }` | Batch existence check: the indices into `filenames` whose `/file` would `404` (evicted or never existed). At most 1000 filenames per request (`400` beyond). The controller's eviction probe uses it to find which deleted clips' segments the phone no longer holds. |
| GET | `/api/segments/:filename/file` | — | — | *(binary `video/mp4`, supports `Range`)* | Downloads one segment; `404` if evicted. |
| GET | `/api/segments/:filename/thumbnail` | — | — | *(binary `image/jpeg`)* | Single extracted frame, for the Gallery filmstrip. |
| GET | `/api/segments/:filename/aoi` | — | — | `{ "l": 0.31, "t": 0.42, "r": 0.58, "b": 0.77 }` | The area of interest the segment **began** with, in the recorded frame's own `0..1` coordinates (top-down, already rotated and zoomed, clipped to the frame). Taken when the segment file opened: the AE region (else the AF region) in auto mode. **`204`** when there was none — manual mode, no area set, or the area wholly out of view. `404` if the segment is evicted. The controller stores it beside the segment for the gallery's contrast maximizer. |
| DELETE | `/api/segments/:filename` | — | — | `{ "deleted": true }` | Explicit early eviction. |

(The `filename` still carries a historical `clip_` prefix — it's an opaque on-disk name, not a
statement that the file is a "clip" in the grouped sense.)

## 4. Open contract questions

Tracked as implementation work:

- Controller-side sync cadence / backoff against an unreachable phone —
  [`../plan/sync-cadence-and-backoff.md`](../plan/sync-cadence-and-backoff.md).
- A scoped GET-only `/live/*` token (currently the full bearer token, mitigated by the
  server-side proxy) — [`../plan/ll-hls-upgrade.md`](../plan/ll-hls-upgrade.md).
- Multi-phone fleet concerns beyond the single-phone API surface — covered by
  [`architecture.md`](architecture.md) §5.2 and the controller specs.
