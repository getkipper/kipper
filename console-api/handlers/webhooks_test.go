package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/controller/pkg/deployhistory"
)

func TestVerifyHMAC(t *testing.T) {
	secret := "webhook-secret-token"
	payload := []byte(`{"image":"app:v2","commit":"abc123"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	tests := []struct {
		name      string
		payload   []byte
		signature string
		secret    string
		expected  bool
	}{
		{
			name:      "valid signature",
			payload:   payload,
			signature: validSig,
			secret:    secret,
			expected:  true,
		},
		{
			name:      "invalid signature",
			payload:   payload,
			signature: "sha256=0000000000000000000000000000000000000000000000000000000000000000",
			secret:    secret,
			expected:  false,
		},
		{
			name:      "wrong secret",
			payload:   payload,
			signature: validSig,
			secret:    "wrong-secret",
			expected:  false,
		},
		{
			name:      "empty signature",
			payload:   payload,
			signature: "",
			secret:    secret,
			expected:  false,
		},
		{
			name:      "tampered payload",
			payload:   []byte(`{"image":"app:v3"}`),
			signature: validSig,
			secret:    secret,
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := verifyHMAC(tt.payload, tt.signature, tt.secret)
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestPromotionHistoryNamesTheSourceEnvironment(t *testing.T) {
	history := deployhistory.Load(promotionHistory(nil, "app:v1", "app:v2", "staging"))

	require.Len(t, history, 2)
	assert.Equal(t, "app:v2", history[0].Image)
	assert.Equal(t, "promote:staging", history[0].Trigger)
	assert.Equal(t, "app:v1", history[1].Image, "the image it replaces stays a rollback target")
}

func TestPromotingTheRunningImageAgainAddsNoRelease(t *testing.T) {
	assert.Len(t, deployhistory.Load(promotionHistory(nil, "app:v1", "app:v1", "staging")), 1, "a missing history starts with the running image")
	first := promotionHistory(nil, "app:v1", "app:v2", "staging")
	assert.Equal(t, first, promotionHistory(first, "app:v2", "app:v2", "staging"))
}
