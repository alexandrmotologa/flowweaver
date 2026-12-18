package approval

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/store"
)

var (
	ErrInvalidToken    = errors.New("invalid approval token or HMAC signature")
	ErrExpiredToken    = errors.New("approval token has expired")
	ErrAlreadyConsumed = errors.New("approval request was already decided")
	ErrInvalidAction   = errors.New("approval action must be approve or reject")
)

const (
	ActionApprove = "approve"
	ActionReject  = "reject"
)

type TokenClaims struct {
	ApprovalID   string `json:"id"`
	WorkflowSlug string `json:"workflow_slug"`
	Action       string `json:"action"`
	Nonce        string `json:"nonce"`
	ExpiresAt    int64  `json:"expires_at"`
	Sig          string `json:"sig"`
}

type Manager struct {
	secret []byte
	store  *store.Store
}

func NewManager(secret []byte, st *store.Store) *Manager {
	cp := make([]byte, len(secret))
	copy(cp, secret)
	return &Manager{secret: cp, store: st}
}

func canonicalMessage(id, slug, action, nonce string, expiresAt int64) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d", id, slug, action, nonce, expiresAt)
}

func (m *Manager) signMessage(msg string) string {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// GenerateToken creates a compact signed token "<b64json>.<hmac>" or structured TokenClaims.
func (m *Manager) GenerateToken(req *store.ApprovalRequest, action string) (string, error) {
	if action != ActionApprove && action != ActionReject {
		return "", ErrInvalidAction
	}
	msg := canonicalMessage(req.ID, req.WorkflowSlug, action, req.Nonce, req.ExpiresAt)
	sig := m.signMessage(msg)
	claims := TokenClaims{
		ApprovalID:   req.ID,
		WorkflowSlug: req.WorkflowSlug,
		Action:       action,
		Nonce:        req.Nonce,
		ExpiresAt:    req.ExpiresAt,
		Sig:          sig,
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// VerifyAndConsume validates the HMAC signature via constant-time comparison, checks expiration,
// and atomically burns the single-use nonce in SQLite.
func (m *Manager) VerifyAndConsume(ctx context.Context, token string, decidedBy string, now time.Time) (*store.ApprovalRequest, string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return nil, "", ErrInvalidToken
	}
	var claims TokenClaims
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return nil, "", ErrInvalidToken
	}
	if claims.Action != ActionApprove && claims.Action != ActionReject {
		return nil, "", ErrInvalidAction
	}
	if claims.ApprovalID == "" || claims.WorkflowSlug == "" || claims.Nonce == "" || claims.Sig == "" {
		return nil, "", ErrInvalidToken
	}

	expectedSig := m.signMessage(canonicalMessage(claims.ApprovalID, claims.WorkflowSlug, claims.Action, claims.Nonce, claims.ExpiresAt))
	gotBytes, err1 := base64.RawURLEncoding.DecodeString(claims.Sig)
	expBytes, err2 := base64.RawURLEncoding.DecodeString(expectedSig)
	if err1 != nil || err2 != nil || len(gotBytes) != len(expBytes) || !hmac.Equal(gotBytes, expBytes) {
		return nil, "", ErrInvalidToken
	}

	req, err := m.store.GetApprovalRequest(ctx, claims.ApprovalID)
	if err != nil {
		return nil, "", err
	}
	if req.WorkflowSlug != claims.WorkflowSlug {
		return nil, "", ErrInvalidToken
	}

	if now.Unix() >= claims.ExpiresAt || now.Unix() >= req.ExpiresAt {
		_ = m.store.MarkApprovalExpired(ctx, req.ID, now)
		return req, claims.Action, ErrExpiredToken
	}

	if req.Status != store.ApprovalPending {
		return req, claims.Action, ErrAlreadyConsumed
	}

	newStatus := store.ApprovalApproved
	if claims.Action == ActionReject {
		newStatus = store.ApprovalRejected
	}
	if decidedBy == "" {
		decidedBy = "hmac-operator"
	}

	consumed, err := m.store.ConsumeApprovalNonce(ctx, req.ID, claims.Nonce, newStatus, decidedBy, now)
	if err != nil {
		return nil, "", err
	}
	if !consumed {
		return req, claims.Action, ErrAlreadyConsumed
	}

	updated, err := m.store.GetApprovalRequest(ctx, req.ID)
	if err != nil {
		return nil, "", err
	}
	return updated, claims.Action, nil
}

// AttachTokens populates ApproveToken and RejectToken on pending approval requests for the operator console.
func (m *Manager) AttachTokens(req *store.ApprovalRequest) {
	if req == nil || req.Status != store.ApprovalPending || strings.HasPrefix(req.Nonce, "CONSUMED:") {
		return
	}
	if tok, err := m.GenerateToken(req, ActionApprove); err == nil {
		req.ApproveToken = tok
	}
	if tok, err := m.GenerateToken(req, ActionReject); err == nil {
		req.RejectToken = tok
	}
}

// ParsePayloadAmountMicroUSD extracts amount_usd or estimated_cost_usd from a JSON payload if present.
func ParsePayloadAmountMicroUSD(payload []byte) int64 {
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return 0
	}
	for _, key := range []string{"amount_usd", "estimated_cost_usd", "total_usd", "refund_usd"} {
		if raw, ok := m[key]; ok {
			switch v := raw.(type) {
			case float64:
				if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
					return int64(math.Round(v * 1_000_000))
				}
			case string:
				if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
					return int64(math.Round(f * 1_000_000))
				}
			}
		}
	}
	return 0
}
