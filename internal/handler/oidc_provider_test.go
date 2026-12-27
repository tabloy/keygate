package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newTestOIDCProvider(t *testing.T, email string) *PortalOIDC {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(oidcDiscovery{
				Issuer: server.URL, Authorization: server.URL + "/authorize",
				Token: server.URL + "/token", JWKS: server.URL + "/keys",
			})
		case "/token":
			client, secret, ok := r.BasicAuth()
			if !ok || client != "keygate" || secret != "secret" ||
				r.FormValue("code_verifier") != "verifier" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			claims := oidcIdentity{
				Email: email,
				Nonce: "nonce",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer: server.URL, Subject: "customer-1", Audience: jwt.ClaimStrings{"keygate"},
					ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
					IssuedAt:  jwt.NewNumericDate(time.Now()),
				},
			}
			switch r.FormValue("code") {
			case "bad-issuer":
				claims.Issuer += "/wrong"
			case "bad-audience":
				claims.Audience = jwt.ClaimStrings{"another-client"}
			}
			if r.FormValue("code") == "changed-email" {
				claims.Email = "changed@example.com"
			}
			var method jwt.SigningMethod = jwt.SigningMethodRS256
			var signingKey any = key
			if r.FormValue("code") == "bad-alg" {
				method, signingKey = jwt.SigningMethodHS256, []byte("not an RSA key")
			}
			token := jwt.NewWithClaims(method, claims)
			token.Header["kid"] = "test-key"
			signed, err := token.SignedString(signingKey)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"id_token": signed})
		case "/keys":
			encode := base64.RawURLEncoding.EncodeToString
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kid": "test-key", "kty": "RSA", "alg": "RS256",
				"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	provider, err := NewPortalOIDC(server.URL, "keygate", "secret", "https://keygate.example.com")
	if err != nil {
		t.Fatal(err)
	}
	provider.http = server.Client()
	return provider
}

func TestPortalOIDCExchange(t *testing.T) {
	provider := newTestOIDCProvider(t, "test@example.com")
	identity, err := provider.exchange(context.Background(), "test-code", "verifier", "nonce")
	if err != nil || identity.Subject != "customer-1" {
		t.Fatalf("exchange got identity %v, error %v", identity, err)
	}
	if _, err := provider.exchange(context.Background(), "test-code", "verifier", "wrong-nonce"); err == nil {
		t.Fatal("accepted a mismatched nonce")
	}
	for _, code := range []string{"bad-issuer", "bad-audience", "bad-alg"} {
		if _, err := provider.exchange(context.Background(), code, "verifier", "nonce"); err == nil {
			t.Errorf("accepted token for %s", code)
		}
	}
	if _, err := provider.endpoint("https://another.example.com/keys"); err == nil {
		t.Fatal("accepted a cross-origin endpoint")
	}
}
