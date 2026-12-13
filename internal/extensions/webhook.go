package extensions

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

var WebhookKinds = []string{"post", "create", "update", "members", "archive", "protocol", "binding"}

var (
	envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	digitsOnlyRe = regexp.MustCompile(`^\d+$`)
)

var reservedWebhookHeaders = map[string]struct{}{
	"host":                    {},
	"content-type":            {},
	"content-length":          {},
	"x-agent-bus-event":       {},
	"x-agent-bus-delivery":    {},
	"x-agent-bus-timestamp":   {},
	"x-agent-bus-signature-256": {},
}

// WebhookOptions configures NewWebhookExtension.
type WebhookOptions struct {
	Name         string
	Mode         string
	URL          string
	HealthURL    string
	HealthMethod string
	SecretEnv    string
	Env          map[string]string
	IncludeKinds []string
	Headers      map[string]string
	TimeoutMS    int
	MaxRetries   int
	BatchSize    int
	AllowHTTP    bool
	AllowPrivate bool
	Rooms        []string
	Markers      []string
	Enabled      *bool
	HTTPClient   *http.Client
	Now          func() time.Time
}

func computeWebhookSig(key, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSignature verifies X-Agent-Bus-Signature-256 in constant time with replay-skew protection.
func VerifyWebhookSignature(body []byte, timestamp, signature, key string, maxSkewSeconds *int, now time.Time) bool {
	if key == "" || !strings.HasPrefix(signature, "sha256=") {
		return false
	}
	tsStr := strings.TrimSpace(timestamp)
	if !digitsOnlyRe.MatchString(tsStr) {
		return false
	}
	tsSec, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return false
	}
	if maxSkewSeconds != nil {
		diff := now.Unix() - tsSec
		if diff < 0 {
			diff = -diff
		}
		if diff > int64(*maxSkewSeconds) {
			return false
		}
	}
	expected := computeWebhookSig(key, tsStr, body)
	return hmac.Equal([]byte(signature), []byte(expected))
}

func isPrivateOrSpecialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 100.64.0.0/10 CGNAT & 198.18.0.0/15 benchmarking & 240/4 reserved
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
			return true
		}
		if ip4[0] >= 224 {
			return true
		}
	}
	return false
}

func isLoopbackHostname(host string) bool {
	low := strings.ToLower(strings.Trim(host, "[]"))
	if low == "localhost" || strings.HasSuffix(low, ".localhost") {
		return true
	}
	if ip := net.ParseIP(low); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ValidateEndpointURL enforces HTTPS, no embedded credentials, and SSRF protection matching Node http-client.mjs.
func ValidateEndpointURL(rawURL string, allowHTTP, allowPrivate bool) (*url.URL, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, buserr.New("invalid_url", "endpoint URL must be a non-empty string")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, buserr.New("invalid_url", "endpoint URL is not a valid URL")
	}
	if u.User != nil {
		return nil, buserr.New("invalid_url", "endpoint URL must not contain embedded credentials")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, buserr.New("invalid_url", fmt.Sprintf("unsupported URL scheme %q (expected https)", scheme))
	}
	host := u.Hostname()
	if host == "" {
		return nil, buserr.New("invalid_url", "endpoint URL must include a hostname")
	}
	loopback := isLoopbackHostname(host)
	if scheme == "http" {
		if !allowHTTP {
			return nil, buserr.New("invalid_url", "plain HTTP endpoints require allow_http: true")
		}
		if !loopback && !allowPrivate {
			return nil, buserr.New("invalid_url", "plain HTTP is only allowed for loopback hosts unless allow_private: true")
		}
	}
	if !allowPrivate {
		allowLoopbackOnly := scheme == "http" && allowHTTP && loopback
		if !allowLoopbackOnly {
			if loopback {
				return nil, buserr.New("ssrf_blocked", "endpoint host targets loopback address")
			}
			if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && isPrivateOrSpecialIP(ip) {
				return nil, buserr.New("ssrf_blocked", "endpoint host targets a private, link-local, or non-routable IP")
			}
		}
	}
	return u, nil
}

// WebhookExtension delivers secret-scrubbed canonical events over signed HTTPS/loopback-HTTP POSTs.
type WebhookExtension struct {
	mu             sync.Mutex
	name           string
	mode           string
	enabled        bool
	rooms          []string
	markers        []string
	url            string
	healthURL      string
	healthMethod   string
	secretEnv      string
	headers        map[string]string
	includeKinds   []string
	timeoutMS      int
	maxRetries     int
	batchSize      int
	allowHTTP      bool
	allowPrivate   bool
	env            map[string]string
	httpClient     *http.Client
	now            func() time.Time
	seen           map[string]struct{}
	seenOrder      []string
	DeliveredCount int
}

// NewWebhookExtension builds a WebhookExtension (`replicate` or `tap`).
func NewWebhookExtension(opts WebhookOptions) (*WebhookExtension, error) {
	name := opts.Name
	if name == "" {
		name = "webhook"
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeReplicate
	}
	if mode != ModeReplicate && mode != ModeTap {
		return nil, buserr.New("bad_config", fmt.Sprintf("webhook extension %q only supports mode replicate or tap", name))
	}
	batchSize := opts.BatchSize
	if batchSize == 0 {
		batchSize = 50
	}
	if batchSize < 1 {
		return nil, buserr.New("bad_config", fmt.Sprintf("webhook extension %q batch_size must be positive", name))
	}
	u, err := ValidateEndpointURL(opts.URL, opts.AllowHTTP, opts.AllowPrivate)
	if err != nil {
		return nil, err
	}
	if opts.HealthURL != "" {
		if _, err := ValidateEndpointURL(opts.HealthURL, opts.AllowHTTP, opts.AllowPrivate); err != nil {
			return nil, err
		}
	}
	if opts.SecretEnv != "" && !envVarNameRe.MatchString(opts.SecretEnv) {
		return nil, buserr.New("bad_config", fmt.Sprintf("webhook extension %q secret_env must be a valid env var name", name))
	}
	for _, k := range opts.IncludeKinds {
		if !slices.Contains(WebhookKinds, k) {
			return nil, buserr.New("bad_config", fmt.Sprintf("webhook invalid include_kind %q", k))
		}
	}
	cleanHeaders := make(map[string]string, len(opts.Headers))
	for k, v := range opts.Headers {
		if strings.TrimSpace(k) == "" {
			return nil, buserr.New("bad_config", fmt.Sprintf("webhook extension %q has blank header name", name))
		}
		if _, res := reservedWebhookHeaders[strings.ToLower(k)]; res {
			return nil, buserr.New("bad_config", fmt.Sprintf("webhook extension %q cannot override reserved header %q", name, k))
		}
		if hits := secrets.Scan(v); len(hits) > 0 {
			return nil, buserr.New("secret_detected", fmt.Sprintf("webhook extension %q static header %q contains secret pattern", name, k))
		}
		cleanHeaders[k] = v
	}

	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 10000
	}
	hm := strings.ToUpper(opts.HealthMethod)
	if hm == "" {
		hm = http.MethodGet
	}
	client := opts.HTTPClient
	if client == nil {
		dialer := &net.Dialer{Timeout: time.Duration(timeoutMS) * time.Millisecond}
		transport := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if !opts.AllowPrivate {
					h, port, _ := net.SplitHostPort(addr)
					ips, rErr := net.DefaultResolver.LookupIPAddr(ctx, h)
					if rErr != nil {
						return nil, rErr
					}
					for _, ip := range ips {
						if isPrivateOrSpecialIP(ip.IP) && !(opts.AllowHTTP && u.Scheme == "http" && ip.IP.IsLoopback()) {
							return nil, buserr.New("ssrf_blocked", "DNS resolved endpoint to blocked private IP")
						}
					}
					_ = port
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}
		client = &http.Client{
			Timeout:   time.Duration(timeoutMS) * time.Millisecond,
			Transport: transport,
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}
	upperMarkers := make([]string, len(opts.Markers))
	for i, m := range opts.Markers {
		upperMarkers[i] = strings.ToUpper(m)
	}
	w := &WebhookExtension{
		name:         name,
		mode:         mode,
		enabled:      enabled,
		rooms:        slices.Clone(opts.Rooms),
		markers:      upperMarkers,
		url:          u.String(),
		healthURL:    opts.HealthURL,
		healthMethod: hm,
		secretEnv:    opts.SecretEnv,
		headers:      cleanHeaders,
		includeKinds: slices.Clone(opts.IncludeKinds),
		timeoutMS:    timeoutMS,
		maxRetries:   opts.MaxRetries,
		batchSize:    batchSize,
		allowHTTP:    opts.AllowHTTP,
		allowPrivate: opts.AllowPrivate,
		env:          opts.Env,
		httpClient:   client,
		now:          nowFn,
		seen:         make(map[string]struct{}),
	}
	if key := w.signingKey(); key != "" {
		secrets.RegisterSecret(key)
	}
	if err := CheckExtension(w); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *WebhookExtension) Name() string          { return w.name }
func (w *WebhookExtension) Type() string          { return "webhook" }
func (w *WebhookExtension) Mode() string          { return w.mode }
func (w *WebhookExtension) Enabled() bool         { return w.enabled }
func (w *WebhookExtension) RoomFilters() []string { return w.rooms }
func (w *WebhookExtension) MarkerFilters() []string {
	return w.markers
}
func (w *WebhookExtension) Capabilities() Capabilities {
	return Capabilities{Replicate: true, Rooms: true, Tap: true}
}

func (w *WebhookExtension) signingKey() string {
	if w.secretEnv == "" {
		return ""
	}
	if w.env != nil {
		return w.env[w.secretEnv]
	}
	return os.Getenv(w.secretEnv)
}

func (w *WebhookExtension) remember(key string) {
	if key == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.seen[key]; ok {
		return
	}
	w.seen[key] = struct{}{}
	w.seenOrder = append(w.seenOrder, key)
	for len(w.seenOrder) > 4096 {
		old := w.seenOrder[0]
		w.seenOrder = w.seenOrder[1:]
		delete(w.seen, old)
	}
}

func (w *WebhookExtension) isSeen(key string) bool {
	if key == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.seen[key]
	return ok
}

func newDeliveryUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func (w *WebhookExtension) deliverPayload(ctx context.Context, eventHeader string, payload map[string]any) (map[string]any, error) {
	key := ""
	if w.secretEnv != "" {
		key = w.signingKey()
		if key == "" {
			return nil, buserr.New("credential_missing", fmt.Sprintf("webhook extension %q requires environment variable %s", w.name, w.secretEnv))
		}
		secrets.RegisterSecret(key)
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	deliveryID, _ := payload["delivery_id"].(string)
	tsSeconds := strconv.FormatInt(w.now().Unix(), 10)

	var lastStatus int
	var lastErr error
	attempts := w.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(rawBody))
		if err != nil {
			return nil, buserr.Wrap("invalid_url", "construct webhook request", err)
		}
		for hk, hv := range w.headers {
			req.Header.Set(hk, hv)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Agent-Bus-Event", eventHeader)
		req.Header.Set("X-Agent-Bus-Delivery", deliveryID)
		req.Header.Set("X-Agent-Bus-Timestamp", tsSeconds)
		if key != "" {
			req.Header.Set("X-Agent-Bus-Signature-256", computeWebhookSig(key, tsSeconds, rawBody))
		}

		resp, err := w.httpClient.Do(req)
		if err != nil {
			lastErr = buserr.Wrap("network", secrets.ScrubText(err.Error()), err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		lastStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return map[string]any{"status": resp.StatusCode, "delivery_id": deliveryID}, nil
		}
		lastErr = buserr.New("webhook_delivery_failed",
			secrets.ScrubText(fmt.Sprintf("webhook %q returned HTTP %d", w.name, resp.StatusCode)),
			map[string]any{"status": resp.StatusCode, "delivery_id": deliveryID})
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
			// Permanent 4xx should not retry blindly.
			break
		}
	}
	if lastErr == nil {
		lastErr = buserr.New("webhook_delivery_failed", fmt.Sprintf("webhook HTTP %d", lastStatus))
	}
	return nil, lastErr
}

func (w *WebhookExtension) Start(context.Context, ExtensionContext) error { return nil }

func (w *WebhookExtension) OnEvent(ctx context.Context, ev BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	if ev.Kind == "" {
		return nil, buserr.New("bad_extension", "webhook event must have a kind")
	}
	if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, w.name) {
		return map[string]any{"skipped": true, "reason": "loop"}, nil
	}
	if w.includeKinds != nil && !slices.Contains(w.includeKinds, ev.Kind) {
		return map[string]any{"skipped": true, "reason": "kind_filtered"}, nil
	}
	key := eventDedupeKey(ev)
	if w.isSeen(key) {
		return map[string]any{"skipped": true, "duplicate": true}, nil
	}

	proj := projectTapRecord(ev)
	deliveryID := newDeliveryUUID()
	payload := map[string]any{
		"schema":      1,
		"extension":   w.name,
		"delivery_id": deliveryID,
		"ts":          w.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"event":       proj,
	}
	rcp, err := w.deliverPayload(ctx, ev.Kind, payload)
	if err != nil {
		return nil, err
	}
	w.remember(key)
	w.mu.Lock()
	w.DeliveredCount++
	w.mu.Unlock()
	rcp["delivered"] = true
	rcp["seq"] = proj["seq"]
	rcp["kind"] = ev.Kind
	return rcp, nil
}

// OnBatch delivers multiple eligible events in chunks up to batchSize.
func (w *WebhookExtension) OnBatch(ctx context.Context, events []BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	type eligibleItem struct {
		key  string
		proj map[string]any
		kind string
	}
	var eligible []eligibleItem
	for _, ev := range events {
		if ev.Kind == "" {
			continue
		}
		if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, w.name) {
			continue
		}
		if w.includeKinds != nil && !slices.Contains(w.includeKinds, ev.Kind) {
			continue
		}
		key := eventDedupeKey(ev)
		if w.isSeen(key) {
			continue
		}
		eligible = append(eligible, eligibleItem{key: key, proj: projectTapRecord(ev), kind: ev.Kind})
	}
	if len(eligible) == 0 {
		return map[string]any{"delivered": 0, "deliveries": []any{}}, nil
	}

	var deliveries []map[string]any
	for i := 0; i < len(eligible); i += w.batchSize {
		end := i + w.batchSize
		if end > len(eligible) {
			end = len(eligible)
		}
		chunk := eligible[i:end]
		deliveryID := newDeliveryUUID()
		var rcp map[string]any
		var err error
		if w.batchSize == 1 && len(chunk) == 1 {
			rcp, err = w.deliverPayload(ctx, chunk[0].kind, map[string]any{
				"schema":      1,
				"extension":   w.name,
				"delivery_id": deliveryID,
				"ts":          w.now().UTC().Format("2006-01-02T15:04:05.000Z"),
				"event":       chunk[0].proj,
			})
		} else {
			evList := make([]map[string]any, len(chunk))
			for j, it := range chunk {
				evList[j] = it.proj
			}
			rcp, err = w.deliverPayload(ctx, "batch", map[string]any{
				"schema":      1,
				"extension":   w.name,
				"delivery_id": deliveryID,
				"ts":          w.now().UTC().Format("2006-01-02T15:04:05.000Z"),
				"count":       len(chunk),
				"events":      evList,
			})
		}
		if err != nil {
			return nil, err
		}
		for _, it := range chunk {
			w.remember(it.key)
		}
		w.mu.Lock()
		w.DeliveredCount += len(chunk)
		w.mu.Unlock()
		rcp["count"] = len(chunk)
		deliveries = append(deliveries, rcp)
	}
	return map[string]any{"delivered": len(eligible), "deliveries": deliveries}, nil
}

func (w *WebhookExtension) PollInbound(context.Context, ExtensionContext) (*InboundPollResult, error) {
	return &InboundPollResult{}, nil
}
func (w *WebhookExtension) AckInbound(context.Context, []InboundItem, ExtensionContext) error {
	return nil
}
func (w *WebhookExtension) NackInbound(context.Context, InboundItem, error, ExtensionContext) error {
	return nil
}
func (w *WebhookExtension) OnPause(context.Context, ExtensionContext) error  { return nil }
func (w *WebhookExtension) OnResume(context.Context, ExtensionContext) error { return nil }
func (w *WebhookExtension) Stop(context.Context) error                       { return nil }

func (w *WebhookExtension) Health(ctx context.Context) (map[string]any, error) {
	w.mu.Lock()
	deliv := w.DeliveredCount
	w.mu.Unlock()
	base := map[string]any{
		"mode":         w.mode,
		"capabilities": w.Capabilities(),
		"delivered":    deliv,
		"signed":       w.secretEnv != "",
	}
	if _, err := ValidateEndpointURL(w.url, w.allowHTTP, w.allowPrivate); err != nil {
		base["ok"] = false
		base["code"] = buserr.Classify(err).Code
		base["detail"] = secrets.ScrubText(err.Error())
		return base, nil
	}
	if w.secretEnv != "" && w.signingKey() == "" {
		base["ok"] = false
		base["code"] = "credential_missing"
		base["detail"] = "missing environment variable " + w.secretEnv
		return base, nil
	}
	if w.healthURL != "" {
		start := time.Now()
		req, _ := http.NewRequestWithContext(ctx, w.healthMethod, w.healthURL, nil)
		resp, err := w.httpClient.Do(req)
		base["ms"] = time.Since(start).Milliseconds()
		if err != nil {
			base["ok"] = false
			base["code"] = "health_probe_failed"
			base["detail"] = secrets.ScrubText(err.Error())
			return base, nil
		}
		_ = resp.Body.Close()
		base["status"] = resp.StatusCode
		base["ok"] = resp.StatusCode >= 200 && resp.StatusCode < 300
		if base["ok"] == false {
			base["code"] = "health_probe_failed"
			base["detail"] = fmt.Sprintf("health endpoint returned HTTP %d", resp.StatusCode)
		}
		return base, nil
	}
	base["ok"] = true
	return base, nil
}
