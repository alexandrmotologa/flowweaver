package security

import (
	"context"
	"math"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

func TestValidateSlug(t *testing.T) {
	valid := []string{"a", "stripe-order-sync", "ai-ticket-triage-1", "wf01"}
	for _, s := range valid {
		if err := ValidateSlug(s); err != nil {
			t.Fatalf("expected valid slug %q, got %v", s, err)
		}
	}

	invalid := []string{"", "-abc", "abc-", "ABC", "bad_slug", "../etc/passwd", "a/b"}
	for _, s := range invalid {
		if err := ValidateSlug(s); err == nil {
			t.Fatalf("expected error for invalid slug %q", s)
		}
	}
}

func TestValidateTargetURLAntiSSRF(t *testing.T) {
	staticLookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "n8n.example.com":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "evil-rebind.example.com":
			return []netip.Addr{netip.MustParseAddr("10.0.0.12")}, nil
		default:
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
	}

	if _, err := ValidateTargetURL("https://n8n.example.com/webhook/orders", false, staticLookup); err != nil {
		t.Fatalf("expected public https URL to pass, got %v", err)
	}

	blocked := []string{
		"http://127.0.0.1:5678/webhook",
		"http://10.0.0.5/webhook",
		"http://172.16.0.1/webhook",
		"http://192.168.1.50/webhook",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://evil-rebind.example.com/webhook",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		if _, err := ValidateTargetURL(raw, false, staticLookup); err == nil {
			t.Fatalf("expected SSRF block for %q", raw)
		}
	}

	// Local targets allowed for local n8n/simulator, while metadata remains blocked.
	if _, err := ValidateTargetURL("http://127.0.0.1:8090/sim/n8n/orders", true, staticLookup); err != nil {
		t.Fatalf("expected loopback allowed when allowLocalTargets=true, got %v", err)
	}
	if _, err := ValidateTargetURL("http://169.254.169.254/latest/meta-data/", true, staticLookup); err == nil {
		t.Fatalf("expected cloud metadata to remain blocked even when allowLocalTargets=true")
	}
}

func TestCanonicalJSONAndHashing(t *testing.T) {
	a := []byte(`{ "z": 1, "a": { "d": true, "b": [2, 1] }, "id": 9007199254740993 }`)
	b := []byte(`{"id":9007199254740993,"a":{"b":[2,1],"d":true},"z":1}`)

	ha := HashPayload("orders", a)
	hb := HashPayload("orders", b)
	if ha != hb {
		t.Fatalf("expected identical canonical hashes, got %s vs %s", ha, hb)
	}

	hc := HashPayload("orders", []byte(`{"z":1,"a":{"b":[1,2],"d":true},"id":9007199254740993}`))
	if ha == hc {
		t.Fatalf("expected array order difference to change hash")
	}
}

func TestSignAndVerifyPayloadSignature(t *testing.T) {
	secret := []byte("super-secret-hmac-key")
	now := time.Unix(1735000000, 0)
	body := []byte(`{"event_id":"evt_1","amount_usd":42.50}`)

	sig := SignPayload(secret, now.Unix(), body)
	if !VerifyPayloadSignature(secret, sig, body, 5*time.Minute, now) {
		t.Fatalf("expected signature verification to pass")
	}
	if VerifyPayloadSignature(secret, sig, []byte(`{"event_id":"evt_2"}`), 5*time.Minute, now) {
		t.Fatalf("expected tampered body to fail verification")
	}
	if VerifyPayloadSignature(secret, sig, body, 5*time.Minute, now.Add(10*time.Minute)) {
		t.Fatalf("expected expired timestamp to fail verification")
	}
}

func TestRedactHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer sk-12345")
	h.Set("X-Stripe-Signature", "t=1,v1=abc")
	h.Set("X-Idempotency-Key", "idem_991")
	h.Set("Content-Type", "application/json")

	redacted := RedactHeaders(h)
	if redacted["Authorization"] != "[REDACTED]" {
		t.Fatalf("expected Authorization redacted, got %q", redacted["Authorization"])
	}
	if redacted["X-Stripe-Signature"] != "[REDACTED]" {
		t.Fatalf("expected X-Stripe-Signature redacted, got %q", redacted["X-Stripe-Signature"])
	}
	if redacted["X-Idempotency-Key"] != "idem_991" {
		t.Fatalf("expected X-Idempotency-Key preserved, got %q", redacted["X-Idempotency-Key"])
	}
}

func TestRateLimiter(t *testing.T) {
	rl := NewRateLimiter(1, 2)
	now := time.Unix(1000, 0)
	if !rl.Allow("wf1", now) {
		t.Fatal("first request should be allowed")
	}
	if !rl.Allow("wf1", now) {
		t.Fatal("second burst request should be allowed")
	}
	if rl.Allow("wf1", now) {
		t.Fatal("third immediate request should be rate limited")
	}
	if !rl.Allow("wf1", now.Add(1100*time.Millisecond)) {
		t.Fatal("request after refill should be allowed")
	}
}

func TestUSDToMicroUSDRoundingAndForwardHeaders(t *testing.T) {
	v, err := USDToMicroUSD(0.29)
	if err != nil || v != 290_000 {
		t.Fatalf("expected 290000 for $0.29, got %d err=%v", v, err)
	}
	if _, err := USDToMicroUSD(-1); err == nil {
		t.Fatal("expected error for negative USD")
	}
	if _, err := USDToMicroUSD(math.NaN()); err == nil {
		t.Fatal("expected error for NaN USD")
	}

	h := http.Header{}
	h.Set("X-Correlation-Id", "corr-99")
	h.Set("Authorization", "Bearer secret")
	fwd := ExtractForwardableHeaders(h)
	if fwd["X-Correlation-Id"] != "corr-99" || fwd["Authorization"] != "" {
		t.Fatalf("unexpected forwardable headers: %+v", fwd)
	}
}
