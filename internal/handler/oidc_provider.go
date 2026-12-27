package handler

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type PortalOIDC struct {
	issuer, clientID, secret, callback string
	origin                            string
	http                              *http.Client
	mu                                sync.Mutex
	discovery                         oidcDiscovery
	discoveredAt                      time.Time
	keys                              map[string]*rsa.PublicKey
	keysAt, lastKeyFetch              time.Time
}

type oidcDiscovery struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	JWKS          string `json:"jwks_uri"`
}

type oidcIdentity struct {
	Email string `json:"email"`
	Nonce           string `json:"nonce"`
	AuthorizedParty string `json:"azp"`
	jwt.RegisteredClaims
}

// NewPortalOIDC trusts a single deployment-configured HTTPS origin. Discovery
// cannot delegate requests or credentials to other hosts.
func NewPortalOIDC(issuer, clientID, secret, baseURL string) (*PortalOIDC, error) {
	if issuer == "" && clientID == "" && secret == "" {
		return nil, nil
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || clientID == "" || secret == "" {
		return nil, errors.New("OIDC requires an HTTPS issuer, client ID and client secret")
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.ForceQuery || base.RawQuery != "" || base.Fragment != "" || strings.Trim(base.Path, "/") != "" {
		return nil, errors.New("OIDC requires an HTTPS BASE_URL at the site root")
	}
	return &PortalOIDC{
		issuer: issuer, clientID: clientID, secret: secret,
		callback: strings.TrimRight(baseURL, "/") + oidcCallbackPath,
		origin: u.Host,
		http: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{MaxIdleConnsPerHost: 2, IdleConnTimeout: time.Minute},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (p *PortalOIDC) endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != p.origin || u.User != nil || u.Fragment != "" {
		return nil, errors.New("OIDC endpoint must use the configured issuer origin")
	}
	return u, nil
}

func (p *PortalOIDC) request(ctx context.Context, endpoint string, form url.Values, out any) error {
	u, err := p.endpoint(endpoint)
	if err != nil {
		return err
	}
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(url.QueryEscape(p.clientID), url.QueryEscape(p.secret))
	}
	res, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("OIDC provider returned an unsuccessful response")
	}
	const maxBody = 1 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(data) > maxBody {
		return errors.New("OIDC provider response is too large")
	}
	return json.Unmarshal(data, out)
}

func (p *PortalOIDC) metadata(ctx context.Context) (oidcDiscovery, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.discoveredAt) < time.Hour {
		return p.discovery, nil
	}
	var d oidcDiscovery
	if err := p.request(ctx, strings.TrimRight(p.issuer, "/")+"/.well-known/openid-configuration", nil, &d); err != nil {
		return d, err
	}
	if d.Issuer != p.issuer {
		return d, errors.New("OIDC discovery issuer mismatch")
	}
	for _, endpoint := range []string{d.Authorization, d.Token, d.JWKS} {
		if _, err := p.endpoint(endpoint); err != nil {
			return d, err
		}
	}
	if d.JWKS != p.discovery.JWKS {
		p.keys = nil
		p.lastKeyFetch = time.Time{}
	}
	p.discovery, p.discoveredAt = d, time.Now()
	return d, nil
}

func (p *PortalOIDC) signingKey(ctx context.Context, endpoint, kid string) (*rsa.PublicKey, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if key := p.keys[kid]; key != nil && time.Since(p.keysAt) < time.Hour {
		return key, nil
	}
	if time.Since(p.lastKeyFetch) < 10*time.Second {
		return nil, errors.New("OIDC signing key unavailable")
	}
	p.lastKeyFetch = time.Now()
	var document struct {
		Keys []struct {
			ID       string `json:"kid"`
			Type     string `json:"kty"`
			Use      string `json:"use"`
			Alg      string `json:"alg"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if err := p.request(ctx, endpoint, nil, &document); err != nil {
		return nil, err
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, jwk := range document.Keys {
		if jwk.ID == "" || jwk.Type != "RSA" || (jwk.Use != "" && jwk.Use != "sig") ||
			(jwk.Alg != "" && jwk.Alg != "RS256") {
			continue
		}
		n, nErr := base64.RawURLEncoding.DecodeString(jwk.Modulus)
		e, eErr := base64.RawURLEncoding.DecodeString(jwk.Exponent)
		modulus, exponent := new(big.Int).SetBytes(n), new(big.Int).SetBytes(e)
		if nErr != nil || eErr != nil || modulus.BitLen() < 2048 || modulus.BitLen() > 8192 ||
			!exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 1<<31-1 || exponent.Bit(0) != 1 {
			continue
		}
		if keys[jwk.ID] != nil {
			return nil, errors.New("duplicate OIDC signing key ID")
		}
		keys[jwk.ID] = &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}
	}
	p.keys, p.keysAt = keys, time.Now()
	if key := keys[kid]; key != nil {
		return key, nil
	}
	return nil, errors.New("unknown OIDC signing key")
}

func (p *PortalOIDC) exchange(ctx context.Context, code, verifier, nonce string) (*oidcIdentity, error) {
	d, err := p.metadata(ctx)
	if err != nil {
		return nil, err
	}
	var payload struct {
		IDToken string `json:"id_token"`
	}
	if err := p.request(ctx, d.Token, url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {p.callback}, "code_verifier": {verifier},
	}, &payload); err != nil {
		return nil, err
	}
	claims := new(oidcIdentity)
	_, err = jwt.ParseWithClaims(payload.IDToken, claims, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("missing OIDC signing key ID")
		}
		return p.signingKey(ctx, d.JWKS, kid)
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.clientID), jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(30*time.Second))
	if err != nil {
		return nil, err
	}
	if len(claims.Audience) != 1 || (claims.AuthorizedParty != "" && claims.AuthorizedParty != p.clientID) ||
		claims.IssuedAt == nil || claims.Subject == "" ||
		len(claims.Subject) > 255 || nonce == "" || claims.Nonce != nonce {
		return nil, errors.New("invalid OIDC identity claims")
	}
	return claims, nil
}
