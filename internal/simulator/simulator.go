package simulator

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/security"
)

const (
	ModeHealthy      = "healthy"
	ModeFail503      = "fail_503"
	ModeRateLimit429 = "rate_limit_429"
	ModeSlowTimeout  = "slow_timeout"
)

// Receiver simulates a downstream n8n webhook endpoint with configurable fault injection and real HMAC verification.
type Receiver struct {
	mu         sync.RWMutex
	mode       string
	hmacSecret []byte
	received   int64
}

func NewReceiver(hmacSecret []byte) *Receiver {
	cp := make([]byte, len(hmacSecret))
	copy(cp, hmacSecret)
	return &Receiver{
		mode:       ModeHealthy,
		hmacSecret: cp,
	}
}

func (r *Receiver) Mode() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.mode
}

func (r *Receiver) SetMode(mode string) bool {
	switch mode {
	case ModeHealthy, ModeFail503, ModeRateLimit429, ModeSlowTimeout:
		r.mu.Lock()
		r.mode = mode
		r.mu.Unlock()
		return true
	default:
		return false
	}
}

func (r *Receiver) ReceivedCount() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.received
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed"}`))
		return
	}

	body, err := io.ReadAll(io.LimitReader(req.Body, security.MaxInboundBodyBytes))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"failed to read body"}`))
		return
	}

	sig := req.Header.Get("X-FlowWeaver-Sig")
	if !security.VerifyPayloadSignature(r.hmacSecret, sig, body, 5*time.Minute, time.Now().UTC()) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid or missing X-FlowWeaver-Sig HMAC"}`))
		return
	}

	// Allow per-request fault override header for deterministic testing, or fall back to current simulator mode.
	activeMode := req.Header.Get("X-Sim-Fault")
	if activeMode == "" {
		activeMode = r.Mode()
	}

	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
		if forceFault, ok := parsed["simulate_fault"].(string); ok && forceFault != "" {
			activeMode = forceFault
		}
		// Realistic schema validation defect for DLQ Patch-and-Replay testing.
		if cur, ok := parsed["currency"].(string); ok && strings.EqualFold(cur, "INVALID") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"schema validation failed: currency must be ISO-4217 (USD or EUR), got INVALID"}`))
			return
		}
	}

	switch activeMode {
	case ModeFail503:
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"simulated downstream n8n 503 service unavailable"}`))
		return
	case ModeRateLimit429:
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"simulated downstream OpenAI/n8n 429 rate limit exceeded"}`))
		return
	case ModeSlowTimeout:
		select {
		case <-time.After(1500 * time.Millisecond):
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"error":"simulated downstream execution timeout"}`))
		case <-req.Context().Done():
		}
		return
	}

	r.mu.Lock()
	r.received++
	count := r.received
	r.mu.Unlock()

	endpoint := strings.TrimPrefix(req.URL.Path, "/sim/n8n/")
	resp, _ := json.Marshal(map[string]any{
		"ok":          true,
		"receiver":    "n8n-simulator",
		"endpoint":    endpoint,
		"event_id":    req.Header.Get("X-FlowWeaver-Event-Id"),
		"replay":      req.Header.Get("X-FlowWeaver-Replay") == "true",
		"hmac_valid":  true,
		"exec_number": count,
	})
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp)
}
