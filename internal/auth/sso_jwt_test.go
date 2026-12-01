package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSSOJWTVerifierAllowsAnyAudienceAndCustomUserIDClaim(t *testing.T) {
	privateKey, publicKeyPEM := testJWTKey(t)
	verifier, err := NewSSOJWTVerifier(SSOJWTConfig{
		Issuer:           "https://issuer.example.test/oidc",
		UserIDClaim:      "userId",
		AllowAnyAudience: true,
		PublicKeyPEM:     publicKeyPEM,
	})
	if err != nil {
		t.Fatalf("new verifier: %v", err)
	}
	now := time.Now().UTC()
	token := signJWTClaims(t, privateKey, map[string]any{
		"iss":    "https://issuer.example.test/oidc",
		"aud":    "unrelated-client",
		"userId": "external-user-42",
		"email":  "user@example.test",
		"iat":    now.Add(-time.Minute).Unix(),
		"nbf":    now.Add(-time.Minute).Unix(),
		"exp":    now.Add(time.Hour).Unix(),
	})

	principal, err := verifier.Verify(token, now)
	if err != nil {
		t.Fatalf("verify relaxed token: %v", err)
	}
	if principal.UserID != "external-user-42" || principal.Email != "user@example.test" {
		t.Fatalf("unexpected principal: %+v", principal)
	}
	if !principal.ExpiresAt.Equal(time.Unix(now.Add(time.Hour).Unix(), 0).UTC()) {
		t.Fatalf("expiresAt = %s", principal.ExpiresAt)
	}
}

func TestSSOJWTVerifierStillRejectsFutureTokenInRelaxedAudienceMode(t *testing.T) {
	privateKey, publicKeyPEM := testJWTKey(t)
	verifier, err := NewSSOJWTVerifier(SSOJWTConfig{
		Issuer:           "https://issuer.example.test/oidc",
		UserIDClaim:      "sub",
		AllowAnyAudience: true,
		PublicKeyPEM:     publicKeyPEM,
	})
	if err != nil {
		t.Fatalf("new verifier: %v", err)
	}
	now := time.Now().UTC()
	token := signJWTClaims(t, privateKey, map[string]any{
		"iss": "https://issuer.example.test/oidc",
		"sub": "external-user-42",
		"nbf": now.Add(5 * time.Minute).Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})

	if _, err := verifier.Verify(token, now); err == nil {
		t.Fatal("future token was accepted")
	}
}

func testJWTKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return privateKey, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}))
}

func TestSSOJWTVerifierIgnoresLegacyLoginSessionTime(t *testing.T) {
	key, public := testJWTKey(t)
	v, err := NewSSOJWTVerifier(SSOJWTConfig{Issuer: "https://issuer.example.test", Audience: "tunnel", PublicKeyPEM: public})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	claims := map[string]any{"iss": "https://issuer.example.test", "aud": "tunnel", "sub": "42", "exp": now.Add(time.Hour).Unix()}
	for _, legacy := range []any{nil, now.Add(-time.Hour).UnixMilli()} {
		if legacy != nil {
			claims["session_started_at_ms"] = legacy
		}
		principal, err := v.Verify(signJWTClaims(t, key, claims), now)
		if err != nil || principal.UserID != "42" {
			t.Fatalf("verify identity: %+v, %v", principal, err)
		}
	}
}

func signJWTClaims(t *testing.T, privateKey *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	headerJSON, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	header := base64.RawURLEncoding.EncodeToString(headerJSON)
	payload := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signed := header + "." + payload
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign JWT: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestConfiguredUserClaimCannotBeOverriddenByAccountID(t *testing.T) {
	key, pem := testJWTKey(t)
	now := time.Now()
	for _, claim := range []string{"sub", "user_id"} {
		v, err := NewSSOJWTVerifier(SSOJWTConfig{Issuer: "https://issuer.example.test", Audience: "tunnel", UserIDClaim: claim, PublicKeyPEM: pem})
		if err != nil {
			t.Fatal(err)
		}
		claims := map[string]any{"iss": "https://issuer.example.test", "aud": "tunnel", claim: "configured-owner", "account_id": "wrong-owner", "exp": now.Add(time.Hour).Unix()}
		principal, err := v.Verify(signJWTClaims(t, key, claims), now)
		if err != nil || principal.UserID != "configured-owner" {
			t.Fatal("configured claim overridden")
		}
		delete(claims, claim)
		if _, err = v.Verify(signJWTClaims(t, key, claims), now); err == nil {
			t.Fatal("missing configured claim fell back")
		}
	}
}

func TestSSOJWTVerifierPreservesExistingUserForUUIDSubject(t *testing.T) {
	key, pem := testJWTKey(t)
	now := time.Now().UTC()
	const issuer = "https://issuer.example.test"
	const subject = "6db6f525-a3b8-46e8-b619-57ad5faee37b"
	aliases := filepath.Join(t.TempDir(), "aliases.csv")
	if err := os.WriteFile(aliases, []byte("public_sub,legacy_sub\n"+subject+",user:42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := NewSSOJWTVerifier(SSOJWTConfig{Issuer: issuer, Audience: "tunnel", PublicKeyPEM: pem, SubjectAliasesFile: aliases})
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"user:42", subject} {
		token := signJWTClaims(t, key, map[string]any{"iss": issuer, "aud": "tunnel", "sub": sub, "exp": now.Add(time.Hour).Unix()})
		principal, err := v.Verify(token, now)
		if err != nil || principal.UserID != "user:42" {
			t.Fatalf("subject %q resolved to %q: %v", sub, principal.UserID, err)
		}
	}
}
