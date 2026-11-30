# Plan: Ask once to exempt the phone app from battery optimisation

**Side:** phone (+ a small controller warning) · **Size:** small

## Goal

A newly set-up phone asks once to let the app "always run in the background". That puts the app
on Android's battery-optimisation allowlist without anyone having to find the setting by hand.
The controller can see which phones aren't exempt.

## Context

The app keeps itself running with a camera foreground service and a `PARTIAL_WAKE_LOCK`
([`PanopticonService.kt`](../../phone-app/app/src/main/kotlin/com/panopticon/phoneapp/service/PanopticonService.kt)).
That is enough to keep the pipeline alive (12 days on the Pixel 7 Pro by 2026-11-29). Doze and
the app-standby buckets still apply to everything outside the foreground service, though: jobs,
alarms, and network access while the phone is idle. On the Pixel 7 Pro, the exemption was added
by hand (`dumpsys deviceidle whitelist` shows `user,com.panopticon.phoneapp`; standby bucket 5,
exempted). New phones should get the same exemption without anyone having to remember it.

A manifest permission alone can't grant the exemption. The app has to declare
`REQUEST_IGNORE_BATTERY_OPTIMIZATIONS` and then fire
`Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`. That shows a system dialog, and the user
has to tap Allow. Google Play restricts this permission, which doesn't matter for a sideloaded
build. It exists since API 23, so the BLU G5 (API 28) is covered.

The same outage investigation found Tailscale dropped off the tailnet after an auto-update. That
is a Tailscale setting (always-on VPN + Unrestricted battery), not something this app can fix:
one app can't exempt another.

## Approach

- **Manifest:** add `<uses-permission android:name="android.permission.REQUEST_IGNORE_BATTERY_OPTIMIZATIONS" />`.
- **MainActivity:** after the camera permission is granted (both the already-granted path and
  `permissionLauncher`'s callback), check
  `PowerManager.isIgnoringBatteryOptimizations(packageName)`. If it isn't exempt, launch the
  intent with `Uri.parse("package:$packageName")`. Ask once per launch at most, and only from
  the activity, never the service (a service can't show the dialog).
  - If the user declines, don't ask again on every launch. Store a "declined" flag and leave the
    re-prompt to the Settings screen (below).
  - Fallback if the intent doesn't resolve (some OEM builds): open
    `Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS`.
- **Phone settings screen:** a row "Run unrestricted in background: On/Off". Tapping it re-fires
  the request when the app isn't exempt.
- **`/api/status`:** add `batteryOptimizationExempt: Boolean` (read live from `PowerManager`
  each call). Update [`../design/http-api.md`](../design/http-api.md).
- **Controller:** on the phone detail, show a small warning when
  `batteryOptimizationExempt == false`. Older phones without the field mean "unknown", so show
  nothing.

## Affected files

`phone-app/app/src/main/AndroidManifest.xml`, `MainActivity.kt`, the phone settings screen under
`ui/`, `http/routes/DeviceRoutes.kt` (status payload), `docs/design/http-api.md`,
`docs/design/components/phone-service-and-http.md`; controller `internal/phoneapi` (status
struct) and the phone-detail screen in `frontend/`.

## Testing

- Unit-test the decision of whether to prompt (exempt / not exempt / previously declined).
- On the Pixel 7 Pro: remove the exemption with
  `adb shell dumpsys deviceidle whitelist -com.panopticon.phoneapp` and relaunch. Check that the
  dialog appears, that Allow puts the app back on the allowlist (`whitelist` shows it again) and
  that `/api/status` reports `true`. Repeat with Deny: no re-prompt on the next launch, and the
  settings row offers it.
- Controller: a fake phone returns `false` and the warning shows; no field shows no warning.

## Acceptance

A fresh install on any test phone ends up exempt after one tap. Declining is respected. The
controller shows which phones aren't exempt.

## Not in scope

Exempting other apps (Tailscale): that's a manual per-phone step. OEM-specific auto-start
managers (Xiaomi/Huawei "autostart" screens). Silent exemption via device-owner/MDM.
