package simulator

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/security"
)

func TestSimulatorHMACAndFaultInjection(t *testing.T) {
	secret := []byte("sim-secret-123")
	rec := NewReceiver(secret)

	body := []byte(`{"event_id":"e1","currency":"USD"}`)
	reqNoSig := httptest.NewRequest(http.MethodPost, "/sim/n8n/orders", bytes.NewReader(body))
	w1 := httptest.NewRecorder()
	rec.ServeHTTP(w1, reqNoSig)
	if w1.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without HMAC signature, got %d", w1.Code)
	}

	reqValid := httptest.NewRequest(http.MethodPost, "/sim/n8n/orders", bytes.NewReader(body))
	reqValid.Header.Set("X-FlowWeaver-Sig", security.SignPayload(secret, time.Now().Unix(), body))
	w2 := httptest.NewRecorder()
	rec.ServeHTTP(w2, reqValid)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid HMAC signature, got %d", w2.Code)
	}

	rec.SetMode(ModeFail503)
	req503 := httptest.NewRequest(http.MethodPost, "/sim/n8n/orders", bytes.NewReader(body))
	req503.Header.Set("X-FlowWeaver-Sig", security.SignPayload(secret, time.Now().Unix(), body))
	w3 := httptest.NewRecorder()
	rec.ServeHTTP(w3, req503)
	if w3.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when mode=fail_503, got %d", w3.Code)
	}
}
