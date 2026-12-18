package security

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ErrInvalidSlug     = errors.New("invalid workflow slug: must match ^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]?$")
	ErrInvalidTarget   = errors.New("invalid target URL")
	ErrSSRFBlocked     = errors.New("target URL blocked by anti-SSRF policy")
	ErrInvalidJSON     = errors.New("invalid JSON payload")
	slugPattern        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
	metadataIPv4Prefix = netip.MustParsePrefix("169.254.0.0/16")
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	awsIPv6Metadata    = netip.MustParseAddr("fd00:ec2::254")
)

const MaxInboundBodyBytes = 512 * 1024

// ValidateSlug ensures workflow slugs contain only lowercase alphanumeric characters and hyphens.
func ValidateSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return ErrInvalidSlug
	}
	return nil
}

// IsMetadataIP returns true if the address belongs to cloud instance metadata ranges.
func IsMetadataIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Is4() {
		return metadataIPv4Prefix.Contains(addr)
	}
	return addr == awsIPv6Metadata
}

// IsDisallowedRemoteIP returns true if the IP is private, loopback, link-local, CGNAT, multicast, or metadata.
func IsDisallowedRemoteIP(addr netip.Addr, allowLocalTargets bool) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() {
		return true
	}
	// Always block cloud metadata ranges even when local targets are allowed.
	if IsMetadataIP(addr) {
		return true
	}
	if allowLocalTargets {
		return false
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	if addr.Is4() && cgnatPrefix.Contains(addr) {
		return true
	}
	return false
}

// ValidateTargetURL validates scheme, hostname, and resolved IP addresses against the anti-SSRF policy.
func ValidateTargetURL(rawURL string, allowLocalTargets bool, lookup func(context.Context, string) ([]netip.Addr, error)) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: scheme must be http or https", ErrInvalidTarget)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: host is required", ErrInvalidTarget)
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "metadata.google.internal" || lowerHost == "metadata" {
		return nil, fmt.Errorf("%w: metadata hostname is forbidden", ErrSSRFBlocked)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if IsDisallowedRemoteIP(addr, allowLocalTargets) {
			return nil, fmt.Errorf("%w: address %s is not permitted", ErrSSRFBlocked, addr)
		}
		return u, nil
	}
	if !allowLocalTargets && (lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") || strings.HasSuffix(lowerHost, ".local") || strings.HasSuffix(lowerHost, ".internal")) {
		return nil, fmt.Errorf("%w: local hostname %s is not permitted", ErrSSRFBlocked, host)
	}
	if lookup != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		addrs, err := lookup(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("%w: dns lookup failed: %v", ErrInvalidTarget, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("%w: no addresses resolved", ErrInvalidTarget)
		}
		for _, a := range addrs {
			if IsDisallowedRemoteIP(a, allowLocalTargets) {
				return nil, fmt.Errorf("%w: resolved address %s is not permitted", ErrSSRFBlocked, a)
			}
		}
	}
	return u, nil
}

// DefaultLookupIP resolves hostnames using net.DefaultResolver.
func DefaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	return ips, nil
}

// NewSafeHTTPClient builds an HTTP client that verifies target IPs at TCP dial time and on redirects.
func NewSafeHTTPClient(timeout time.Duration, allowLocalTargets bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%w: invalid dial ip %s", ErrSSRFBlocked, host)
			}
			if IsDisallowedRemoteIP(addr, allowLocalTargets) {
				return fmt.Errorf("%w: dial ip %s blocked", ErrSSRFBlocked, addr)
			}
			return nil
		},
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("stopped after 3 redirects")
			}
			if _, err := ValidateTargetURL(req.URL.String(), allowLocalTargets, DefaultLookupIP); err != nil {
				return err
			}
			return nil
		},
	}
}

// RedactHeaders copies headers and masks sensitive credentials or signatures before storage or UI display.
func RedactHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		lower := strings.ToLower(k)
		if isSensitiveHeader(lower) {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = strings.Join(vals, ", ")
	}
	return out
}

func isSensitiveHeader(lower string) bool {
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie",
		"x-api-key", "x-stripe-signature", "x-auth-token", "x-flowweaver-sig",
		"x-hub-signature", "x-hub-signature-256", "x-shopify-hmac-sha256":
		return true
	}
	for _, needle := range []string{"secret", "token", "key", "password", "auth", "credential"} {
		if strings.Contains(lower, needle) && lower != "x-idempotency-key" {
			return true
		}
	}
	return false
}

// SignPayload creates an HMAC-SHA256 signature header in the form "t=<unix>,v1=<hex>".
func SignPayload(secret []byte, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("t=%d,v1=%s", timestamp, sig)
}

// VerifyPayloadSignature checks an X-FlowWeaver-Sig header using constant-time HMAC comparison.
func VerifyPayloadSignature(secret []byte, sigHeader string, body []byte, maxSkew time.Duration, now time.Time) bool {
	if len(secret) == 0 || sigHeader == "" {
		return false
	}
	var tsStr, v1Str string
	for _, part := range strings.Split(sigHeader, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			tsStr = kv[1]
		case "v1":
			v1Str = kv[1]
		}
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || v1Str == "" {
		return false
	}
	if maxSkew > 0 {
		diff := now.Unix() - ts
		if diff < 0 {
			diff = -diff
		}
		if time.Duration(diff)*time.Second > maxSkew {
			return false
		}
	}
	expected := SignPayload(secret, ts, body)
	expectedV1 := strings.TrimPrefix(expected, fmt.Sprintf("t=%d,v1=", ts))
	gotBytes, err1 := hex.DecodeString(v1Str)
	expBytes, err2 := hex.DecodeString(expectedV1)
	if err1 != nil || err2 != nil || len(gotBytes) != len(expBytes) {
		return false
	}
	return hmac.Equal(gotBytes, expBytes)
}

// CanonicalizeJSON parses JSON while preserving number precision and sorts all object keys deterministically.
func CanonicalizeJSON(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw, false
	}
	// Ensure there is no trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return raw, false
	}
	var buf bytes.Buffer
	if err := encodeCanonical(&buf, v); err != nil {
		return raw, false
	}
	return buf.Bytes(), true
}

func encodeCanonical(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := encodeCanonical(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := encodeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case json.Number:
		buf.WriteString(val.String())
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

// HashPayload returns SHA-256 hex digest of "<workflowSlug>:<canonicalPayload>".
func HashPayload(workflowSlug string, raw []byte) string {
	canonical, ok := CanonicalizeJSON(raw)
	if !ok {
		canonical = raw
	}
	h := sha256.New()
	h.Write([]byte(workflowSlug))
	h.Write([]byte(":"))
	h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil))
}

// USDToMicroUSD converts a non-negative finite USD amount into integer micro-dollars using rounding.
func USDToMicroUSD(usd float64) (int64, error) {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return 0, errors.New("USD amount must be a finite non-negative number")
	}
	if usd > 9_000_000 {
		return 0, errors.New("USD amount exceeds supported cap")
	}
	return int64(math.Round(usd * 1_000_000)), nil
}

// ExtractForwardableHeaders selects safe correlation headers to propagate downstream to n8n.
func ExtractForwardableHeaders(h http.Header) map[string]string {
	out := make(map[string]string)
	for _, key := range []string{"X-Request-Id", "X-Correlation-Id", "Traceparent", "Tracestate"} {
		if v := strings.TrimSpace(h.Get(key)); v != "" {
			out[key] = v
		}
	}
	return out
}

// ParseSafeHeadersJSON extracts only safe correlation headers from stored JSON header maps.
func ParseSafeHeadersJSON(headersJSON string) map[string]string {
	if strings.TrimSpace(headersJSON) == "" {
		return nil
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(headersJSON), &raw); err != nil {
		return nil
	}
	out := make(map[string]string)
	for k, v := range raw {
		switch strings.ToLower(k) {
		case "x-request-id", "x-correlation-id", "traceparent", "tracestate":
			if strings.TrimSpace(v) != "" && v != "[REDACTED]" {
				out[k] = v
			}
		}
	}
	return out
}

// RateLimiter implements a per-key token bucket rate limiter safe for concurrent access.
type RateLimiter struct {
	mu      sync.Mutex
	rps     float64
	burst   float64
	buckets map[string]*tokenBucket
	lastGC  time.Time
}

type tokenBucket struct {
	tokens     float64
	lastRefill time.Time
}

// NewRateLimiter creates a token-bucket rate limiter with the given refill rate and burst capacity.
func NewRateLimiter(rps, burst float64) *RateLimiter {
	if rps <= 0 {
		rps = 50
	}
	if burst < 1 {
		burst = 100
	}
	return &RateLimiter{
		rps:     rps,
		burst:   burst,
		buckets: make(map[string]*tokenBucket),
		lastGC:  time.Now(),
	}
}

// Allow checks and consumes one token for the provided key.
func (rl *RateLimiter) Allow(key string, now time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastGC) > 5*time.Minute {
		for k, b := range rl.buckets {
			if now.Sub(b.lastRefill) > 10*time.Minute {
				delete(rl.buckets, k)
			}
		}
		rl.lastGC = now
	}

	b, ok := rl.buckets[key]
	if !ok {
		rl.buckets[key] = &tokenBucket{
			tokens:     rl.burst - 1,
			lastRefill: now,
		}
		return true
	}

	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * rl.rps
		if b.tokens > rl.burst {
			b.tokens = rl.burst
		}
		b.lastRefill = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}
