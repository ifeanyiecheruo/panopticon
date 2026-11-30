// Package phoneapi is the controller's HTTP client for the phone-side API
// defined in docs/design/http-api.md.
//
// Every call here uses an explicit context timeout — Go's http.Client does
// NOT default to one, and the old prototype (see panopticon-prototype's
// QUIRKS.md, "fetch() to the phone can hang indefinitely") learned the hard
// way that a stalled-but-not-disconnected phone (weak wifi, phone busy) can
// hang a bare fetch/request forever. Timeouts here are tuned per call type,
// mirroring that prototype's own tuning: short for metadata, long for file
// downloads.
package phoneapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	metadataTimeout  = 10 * time.Second
	fileTimeout      = 60 * time.Second
	thumbnailTimeout = 20 * time.Second
	liveTimeout      = 15 * time.Second
)

// Sentinel errors a caller can distinguish with errors.Is. HTTPError (below)
// carries the underlying status code for anything not covered here.
var (
	// ErrUnreachable means the request never got an HTTP response at all —
	// DNS failure, connection refused, or the context deadline expired
	// mid-flight. This is the "Could not reach <address> on the network"
	// case from the Add-phone flow.
	ErrUnreachable = errors.New("phone unreachable")

	// ErrUnauthorized is a 401: missing/unknown/revoked bearer token.
	ErrUnauthorized = errors.New("unauthorized")

	// ErrInvalidInvite covers POST /api/pair's 404 (unknown code) and 410
	// (expired/already used) — the "Invalid or expired invite code" case.
	ErrInvalidInvite = errors.New("invalid or expired invite code")

	// ErrEvicted is a 404 on a clip file/thumbnail download — the phone has
	// already evicted this clip from its ring buffer. Per docs/design/http-api.md
	// and the old prototype's lesson, this is a normal skip, not a failure.
	ErrEvicted = errors.New("clip evicted from phone")
)

// HTTPError is returned for any non-2xx response not covered by a sentinel
// above, carrying the status code and phone-supplied body for diagnostics.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("phone returned HTTP %d: %s", e.StatusCode, e.Body)
}

// Client talks to one paired (or being-paired) phone.
type Client struct {
	BaseURL string // normalized, e.g. "http://192.168.1.87", no trailing slash
	Token   string // bearer token; empty is fine for the pre-pairing Pair() call
	HTTP    *http.Client
}

// New builds a client for a phone at baseURL (already normalized via
// NormalizeAddress) with the given bearer token.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: baseURL,
		Token:   token,
		// No blanket Timeout here — each call below sets its own deadline via
		// context, since different call types warrant very different budgets
		// (a metadata GET vs. a multi-MB clip download).
		HTTP: &http.Client{},
	}
}

// NormalizeAddress turns a user-entered "phone address" (bare IP/hostname,
// optionally with a scheme and/or port) into a normalized "scheme://host"
// base URL with no path. Mirrors the controller-ux-mock.html's own
// parseInviteUrl behavior: an address with no scheme defaults to plain
// http://, not https:// — the design doc's own example URL happens to be
// https, but the mock (ground truth for exact behavior per docs/design/decisions/0003-pairing-and-unpairing.md)
// treats a bare address as http, and this codebase follows the mock.
func NormalizeAddress(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" {
		return addr
	}
	return u.Scheme + "://" + u.Host
}

// ParseInviteURL extracts (address, inviteCode) from a full invite URL, e.g.
// "https://192.168.1.87/api/connect?invite=XYZF-EBDO-ORMS". Returns ok=false
// if raw doesn't look like an invite URL (no "invite=" query param) — a bare
// short code has no address embedded and must be entered separately, per
// docs/design/decisions/0003-pairing-and-unpairing.md's Add-phone flow.
func ParseInviteURL(raw string) (address, code string, ok bool) {
	str := strings.TrimSpace(raw)
	if str == "" || !strings.Contains(strings.ToLower(str), "invite=") {
		return "", "", false
	}
	if !strings.Contains(str, "://") {
		str = "http://" + str
	}
	u, err := url.Parse(str)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	invite := u.Query().Get("invite")
	if invite == "" {
		return "", "", false
	}
	return u.Host, invite, true
}

// extraHeaders is variadic (rather than a plain http.Header) purely so the
// many callers that don't need one can omit it instead of passing nil.
func (c *Client) request(ctx context.Context, method, path string, query url.Values, body any, extraHeaders ...http.Header) (*http.Response, error) {
	full := c.BaseURL + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, full, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, headers := range extraHeaders {
		for k, vs := range headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Any transport-level failure (dial refused, DNS, TLS, or the
		// context deadline firing mid-request) is exactly the "can't reach
		// this phone at all" case — collapse it to one sentinel rather than
		// exposing net/http's many underlying error shapes to callers.
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return resp, nil
}

// doJSON performs a request and decodes a JSON response body into out (if
// non-nil), translating well-known status codes to sentinel errors.
func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	resp, err := c.request(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// ---- Pairing ----

type PairRequest struct {
	PublicKey string `json:"publicKey"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
}

type PairResponse struct {
	ControllerID string `json:"controllerId"`
	Token        string `json:"token"`
	Phone        struct {
		PhoneID string `json:"phoneId"`
		Name    string `json:"name"`
	} `json:"phone"`
}

// Pair redeems an invite code against POST /api/pair. Distinguishes an
// unreachable address (ErrUnreachable) from a bad invite (ErrInvalidInvite,
// covering both 404 unknown-code and 410 expired/used) so the Add-phone flow
// can show the two distinct error messages docs/design/decisions/0003-pairing-and-unpairing.md calls for.
func (c *Client) Pair(ctx context.Context, inviteCode string, req PairRequest) (PairResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()

	var out PairResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/pair", url.Values{"invite": {inviteCode}}, req, &out)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusGone) {
			return PairResponse{}, ErrInvalidInvite
		}
		return PairResponse{}, err
	}
	return out, nil
}

// Unpair calls DELETE /api/pair (self-revoke).
func (c *Client) Unpair(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	return c.doJSON(ctx, http.MethodDelete, "/api/pair", nil, nil, nil)
}

// ---- Device identity & status ----

type DeviceInfo struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Device       string `json:"device"`
}

func (c *Client) Device(ctx context.Context) (DeviceInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out DeviceInfo
	err := c.doJSON(ctx, http.MethodGet, "/api/device", nil, nil, &out)
	return out, err
}

type BuildInfo struct {
	AppVersionName string `json:"appVersionName"`
	AppVersionCode int    `json:"appVersionCode"`
	BuildType      string `json:"buildType"`
	GitSha         string `json:"gitSha"`
}

func (c *Client) BuildInfoCall(ctx context.Context) (BuildInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out BuildInfo
	err := c.doJSON(ctx, http.MethodGet, "/api/build-info", nil, nil, &out)
	return out, err
}

type Status struct {
	Mode             string `json:"mode"`
	Status           string `json:"status"`
	CameraHealthy    bool   `json:"cameraHealthy"`
	LiveViewers      int    `json:"liveViewers"`
	StorageUsedBytes int64  `json:"storageUsedBytes"`
	StorageCapBytes  int64  `json:"storageCapBytes"`
	BatteryPercent   int    `json:"batteryPercent"`
	Charging         bool   `json:"charging"` // the charge status: false on a charger too weak for the load
	// Plugged is whether the phone is on external power at all, from PowerSource
	// (ac|usb|wireless|dock|none). Missing from phones on older app builds: false/"".
	Plugged     bool   `json:"plugged"`
	PowerSource string `json:"powerSource"`
	// BatteryCurrentMa is the net battery current averaged over about a minute:
	// positive = gaining charge, negative = draining. Nil when the phone can't
	// report it (or runs an app build that doesn't).
	BatteryCurrentMa *int          `json:"batteryCurrentMa"`
	Thermal          ThermalStatus `json:"thermal"`
	// ThermalShutdown is the phone's thermal guard. Nil from phones on app builds that
	// predate it. While Active, Status is "overheated" and the camera is off.
	ThermalShutdown *ThermalShutdown `json:"thermalShutdown"`
	ServerTimeMs    int64            `json:"serverTimeMs"`
}

// ThermalShutdown is the phone shutting its camera work down because it got too hot,
// and bringing it back once it has cooled.
type ThermalShutdown struct {
	Active bool `json:"active"`
	// Source is what the phone judges by: "thermalStatus" (Android's own thermal status,
	// Android 10+, the only signal used where it exists), "batteryTemperature" (the
	// fallback on older phones), or "none" (can never trip).
	Source string `json:"source"`
	// Reason is the Source that tripped it; empty while not Active.
	Reason  string `json:"reason,omitempty"`
	SinceMs *int64 `json:"sinceMs"`
	// Level is the current thermal-status name when Source is "thermalStatus";
	// CriticalLevel/SafeLevel are where it trips and resumes.
	Level         string `json:"level,omitempty"`
	CriticalLevel string `json:"criticalLevel"`
	SafeLevel     string `json:"safeLevel"`
	// BatteryTempC is the last reading when Source is "batteryTemperature", else nil.
	// CriticalTempC/SafeTempC are the configured fallback thresholds, only applied then.
	BatteryTempC  *float32 `json:"batteryTempC"`
	CriticalTempC float32  `json:"criticalTempC"`
	SafeTempC     float32  `json:"safeTempC"`
}

// ThermalStatus is how close the phone is to thermal throttling. Deliberately not a
// temperature: degrees are privileged on Android and are not the useful signal anyway.
// Supported is false on phones that cannot report it at all (API < 29) — the UI draws no
// thermal icon for those rather than a guessed one, since "cannot say" is not "cold".
type ThermalStatus struct {
	Supported bool   `json:"supported"`
	Severity  int    `json:"severity"` // PowerManager 0..6, -1 when unsupported
	Level     string `json:"level"`    // none|light|moderate|severe|critical|emergency|shutdown|unknown
	// Headroom is a 0..1+ forecast to the throttling threshold (Android 11+), nil where the
	// phone cannot report it. A pointer because 0.0 is a real reading (stone cold), not absence.
	Headroom *float32 `json:"headroom"`
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out Status
	err := c.doJSON(ctx, http.MethodGet, "/api/status", nil, nil, &out)
	return out, err
}

type Config struct {
	DeviceName         string `json:"deviceName"`
	MotionSensitivity  string `json:"motionSensitivity"`
	StorageCapBytes    int64  `json:"storageCapBytes"`
	RingBufferMaxAgeMs int64  `json:"ringBufferMaxAgeMs"`
	// Thermal guard thresholds (docs/design/decisions/0014-thermal-safety-shutdown.md).
	// The levels apply on phones with Android's thermal-status API, the temperatures only
	// on phones without it. Empty/zero from phones on builds that predate them.
	ThermalCriticalLevel string  `json:"thermalCriticalLevel"` // default "severe"
	ThermalSafeLevel     string  `json:"thermalSafeLevel"`     // default "moderate"
	ThermalCriticalTempC float32 `json:"thermalCriticalTempC"`
	ThermalSafeTempC     float32 `json:"thermalSafeTempC"`
	// JPEG quality (10..100) of the stills a recording phone serves. Zero from phones on
	// builds that predate it.
	SnapshotJpegQuality int `json:"snapshotJpegQuality"`
}

func (c *Client) Config(ctx context.Context) (Config, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out Config
	err := c.doJSON(ctx, http.MethodGet, "/api/config", nil, nil, &out)
	return out, err
}

// ConfigPatch is POST /api/config's body: any subset of device config. A nil
// field is left untouched on the phone. (rotationDegrees lives on the camera
// state routes - see phoneapi/camera.go's CameraStatePatch.)
type ConfigPatch struct {
	DeviceName         *string `json:"deviceName,omitempty"`
	MotionSensitivity  *string `json:"motionSensitivity,omitempty"`
	StorageCapBytes    *int64  `json:"storageCapBytes,omitempty"`
	RingBufferMaxAgeMs *int64  `json:"ringBufferMaxAgeMs,omitempty"`
	// Levels are PowerManager thermal-status names (none..shutdown): critical must be
	// light..critical and safe below it, else the phone answers 400.
	ThermalCriticalLevel *string  `json:"thermalCriticalLevel,omitempty"`
	ThermalSafeLevel     *string  `json:"thermalSafeLevel,omitempty"`
	ThermalCriticalTempC *float32 `json:"thermalCriticalTempC,omitempty"`
	ThermalSafeTempC     *float32 `json:"thermalSafeTempC,omitempty"`
	// 10..100, else the phone answers 400.
	SnapshotJpegQuality *int `json:"snapshotJpegQuality,omitempty"`
}

// SetConfig batch-updates device config and returns the full resulting document.
func (c *Client) SetConfig(ctx context.Context, patch ConfigPatch) (Config, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out Config
	err := c.doJSON(ctx, http.MethodPost, "/api/config", nil, patch, &out)
	return out, err
}

// ---- Live view (plain HLS) ----
//
// SetMode (POST /api/mode) lives in calibration.go. StartLivePreview uses it to
// move a standby phone into "live"; "live" from "record" is a 409 there,
// surfaced as an *HTTPError.

// LiveStartResponse is POST /api/live/start's body.
type LiveStartResponse struct {
	Started     bool `json:"started"`
	ViewerCount int  `json:"viewerCount"`
}

// LiveStart idempotently begins broadcasting. 409 (not in live mode) surfaces
// as an *HTTPError. maxSize is the viewer's display box, "<w>x<h>" in physical
// pixels, or "" for no preference - sent on start too so the phone's live
// encoder opens at the right size rather than correcting itself a moment later.
func (c *Client) LiveStart(ctx context.Context, maxSize string) (LiveStartResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, liveTimeout)
	defer cancel()
	var query url.Values
	if maxSize != "" {
		query = url.Values{"maxSize": {maxSize}}
	}
	var out LiveStartResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/live/start", query, struct{}{}, &out)
	return out, err
}

// liveRetryBody is the phone's 503 payload while the camera is still coming up:
// {"error":"camera still starting","retryAfterMs":2000}.
type liveRetryBody struct {
	Error        string `json:"error"`
	RetryAfterMs int    `json:"retryAfterMs"`
}

// LiveStartAwaitReady calls LiveStart, retrying while the phone answers 503 with
// a retryAfterMs hint (its camera is still arming — common on a cold
// front-facing camera). It gives up after maxWait and returns the last error.
// Any non-retryable error (409, unreachable, …) is returned immediately.
func (c *Client) LiveStartAwaitReady(ctx context.Context, maxWait time.Duration, maxSize string) (LiveStartResponse, error) {
	deadline := time.Now().Add(maxWait)
	for attempt := 0; ; attempt++ {
		out, err := c.LiveStart(ctx, maxSize)
		if err == nil {
			return out, nil
		}
		wait, ok := retryAfterFromLiveErr(err)
		if !ok || time.Now().Add(wait).After(deadline) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// retryAfterFromLiveErr reports whether err is a retryable "camera still
// starting" 503 and, if so, how long to wait before retrying.
func retryAfterFromLiveErr(err error) (time.Duration, bool) {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		return 0, false
	}
	var body liveRetryBody
	if json.Unmarshal([]byte(httpErr.Body), &body) == nil && body.RetryAfterMs > 0 {
		return time.Duration(body.RetryAfterMs) * time.Millisecond, true
	}
	// A 503 with no hint (e.g. {"error":"live camera unavailable"}) is a hard
	// failure — don't retry.
	return 0, false
}

// LiveStop returns the phone's live pipeline to armed-idle. Best-effort — a
// non-2xx is returned but callers generally ignore it (the phone's own
// inactivity watchdog is the real stop).
func (c *Client) LiveStop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, liveTimeout)
	defer cancel()
	return c.doJSON(ctx, http.MethodDelete, "/api/live/stop", nil, nil, nil)
}

// LivePlaylist fetches the current GET /live/live.m3u8 body. msn/part mirror
// the phone's LL-HLS blocking-reload query params (`_HLS_msn`/`_HLS_part`,
// RFC 8216bis) — pass msn == nil for a plain, non-blocking reload. A 404
// (live not started yet) surfaces as an *HTTPError with StatusCode 404 so the
// proxy can pass it straight through. maxSize is the viewer's display box,
// "<w>x<h>" in physical pixels, or "" for no preference: the phone encodes the
// live view no larger than its smallest current viewer needs.
func (c *Client) LivePlaylist(ctx context.Context, msn, part *int, maxSize string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, liveTimeout)
	defer cancel()
	query := url.Values{}
	if msn != nil {
		query.Set("_HLS_msn", strconv.Itoa(*msn))
		if part != nil {
			query.Set("_HLS_part", strconv.Itoa(*part))
		}
	}
	if maxSize != "" {
		query.Set("maxSize", maxSize)
	}
	if len(query) == 0 {
		query = nil
	}
	resp, err := c.request(ctx, http.MethodGet, "/live/live.m3u8", query, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// LiveSegmentResult is one GET /live/live-<n>.ts response: either a finalized
// segment file (200) or an LL-HLS part/preload-hint byte range served out of
// the segment still being encoded (206, with ContentRange set).
type LiveSegmentResult struct {
	StatusCode   int
	ContentRange string // set on a 206; "" otherwise
	Body         io.ReadCloser
}

// LiveSegment streams one GET /live/live-<n>.ts, optionally forwarding an
// LL-HLS part/preload-hint byte-range request (rangeHeader, e.g.
// "bytes=100-199") against a segment still being encoded. The caller owns
// Body and MUST close it (it wraps a per-request context timeout). A 404
// (fully evicted) surfaces as ErrEvicted; a 416 (range not muxed yet)
// surfaces as an *HTTPError with StatusCode 416 so the proxy can pass it
// straight through.
func (c *Client) LiveSegment(ctx context.Context, name, rangeHeader string) (*LiveSegmentResult, error) {
	ctx, cancel := context.WithTimeout(ctx, liveTimeout)
	var headers http.Header
	if rangeHeader != "" {
		headers = http.Header{"Range": {rangeHeader}}
	}
	resp, err := c.request(ctx, http.MethodGet, "/live/"+url.PathEscape(name), nil, nil, headers)
	if err != nil {
		cancel()
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		return &LiveSegmentResult{
			StatusCode:   resp.StatusCode,
			ContentRange: resp.Header.Get("Content-Range"),
			Body:         &cancelOnCloseReader{ReadCloser: resp.Body, cancel: cancel},
		}, nil
	case http.StatusNotFound:
		resp.Body.Close()
		cancel()
		return nil, ErrEvicted
	case http.StatusUnauthorized:
		resp.Body.Close()
		cancel()
		return nil, ErrUnauthorized
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		cancel()
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(b)}
	}
}

// ---- Segments (sync) ----
//
// A "segment" is one recorded file. Grouping contiguous segments into "clips"
// is a controller-side concern (see internal/syncer + dbstore) - the phone API
// only knows segments.

type SegmentMeta struct {
	Filename    string `json:"filename"`
	URL         string `json:"url"`
	CreatedAtMs int64  `json:"createdAtMs"`
	DurationMs  int64  `json:"durationMs"`
	EndMs       int64  `json:"endMs"`
	SizeBytes   int64  `json:"sizeBytes"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
}

type SegmentsResponse struct {
	Segments []SegmentMeta `json:"segments"`
}

// Segments performs the delta-pull: GET /api/segments?since=<sinceMs>.
func (c *Client) Segments(ctx context.Context, sinceMs int64) (SegmentsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out SegmentsResponse
	err := c.doJSON(ctx, http.MethodGet, "/api/segments", url.Values{"since": {strconv.FormatInt(sinceMs, 10)}}, nil, &out)
	return out, err
}

// downloadBinary is the shared implementation for segment file/thumbnail
// downloads: on success the caller owns the returned ReadCloser and MUST
// close it. A 404 becomes ErrEvicted — per docs/design/http-api.md ("404 if
// evicted") and the old prototype's lesson, this is a normal skip, not a
// retryable failure.
func (c *Client) downloadBinary(ctx context.Context, path string, timeout time.Duration) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	resp, err := c.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		cancel()
		return nil, ErrEvicted
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		cancel()
		return nil, ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		cancel()
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	// Wrap so cancel() runs once the caller finishes reading/closes the body
	// — otherwise the context (and its timer) would leak for the life of the
	// download.
	return &cancelOnCloseReader{ReadCloser: resp.Body, cancel: cancel}, nil
}

type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelOnCloseReader) Close() error {
	defer r.cancel()
	return r.ReadCloser.Close()
}

// DownloadSegmentFile fetches GET /api/segments/:filename/file.
func (c *Client) DownloadSegmentFile(ctx context.Context, filename string) (io.ReadCloser, error) {
	return c.downloadBinary(ctx, "/api/segments/"+url.PathEscape(filename)+"/file", fileTimeout)
}

// MaxSegmentsMissingBatch is the most filenames one SegmentsMissing call may
// send - the phone refuses bigger batches.
const MaxSegmentsMissingBatch = 1000

type segmentsMissingRequest struct {
	Filenames []string `json:"filenames"`
}

type segmentsMissingResponse struct {
	Missing []int `json:"missing"`
}

// SegmentsMissing asks the phone which of filenames it no longer has
// (POST /api/segments/missing), returning their indices into filenames -
// exactly the segments whose /file would 404. At most
// MaxSegmentsMissingBatch filenames per call. A phone on an app build without
// the route answers 404, which surfaces as an error like any other, never as
// "all missing".
func (c *Client) SegmentsMissing(ctx context.Context, filenames []string) ([]int, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var out segmentsMissingResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/segments/missing", nil, segmentsMissingRequest{Filenames: filenames}, &out)
	if err != nil {
		return nil, err
	}
	for _, i := range out.Missing {
		if i < 0 || i >= len(filenames) {
			return nil, fmt.Errorf("segments/missing: index %d out of range for %d filenames", i, len(filenames))
		}
	}
	return out.Missing, nil
}

// DownloadSegmentThumbnail fetches GET /api/segments/:filename/thumbnail.
func (c *Client) DownloadSegmentThumbnail(ctx context.Context, filename string) (io.ReadCloser, error) {
	return c.downloadBinary(ctx, "/api/segments/"+url.PathEscape(filename)+"/thumbnail", thumbnailTimeout)
}

// SegmentAOI fetches GET /api/segments/:filename/aoi: the area of interest the
// segment began with, in the recorded frame's 0..1 coordinates, or nil when it
// had none (204). ErrEvicted on 404 - which is also what a phone on an app
// build without the route answers.
func (c *Client) SegmentAOI(ctx context.Context, filename string) (*RectNorm, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	resp, err := c.request(ctx, http.MethodGet, "/api/segments/"+url.PathEscape(filename)+"/aoi", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return nil, nil
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrEvicted
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, ErrUnauthorized
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	var r RectNorm
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&r); err != nil {
		return nil, fmt.Errorf("segment aoi: %w", err)
	}
	if !(0 <= r.L && r.L < r.R && r.R <= 1 && 0 <= r.T && r.T < r.B && r.B <= 1) {
		return nil, fmt.Errorf("segment aoi: not a sub-rect of 0..1: %+v", r)
	}
	return &r, nil
}
