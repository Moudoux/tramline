// Package oidcfake is a small OpenID Connect provider for tests and the simulator. It
// signs in one made-up user without asking anything, so it must never be what a real
// server trusts: tramline serve only starts it with --sim.
package oidcfake

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"

	"tramline/internal/oidc"
)

// Provider is the fake. Set the fields before serving it.
type Provider struct {
	// Issuer is its own address, which goes in its tokens.
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is the only callback it sends codes to.
	RedirectURL string
	// Alg is RS256 or ES256, default RS256.
	Alg string
	// Subject, Username and Groups are the user it signs in.
	Subject  string
	Username string
	Groups   []string
	// AuthMethods is what its discovery says about sending the secret. Nil means
	// client_secret_basic and client_secret_post.
	AuthMethods []string
	// Tamper, if set, changes each ID token's header and claims before it's signed.
	Tamper func(header, claims map[string]any)
	// Now is the clock for its tokens.
	Now func() time.Time

	once   sync.Once
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
	kid    string

	mu    sync.Mutex
	codes map[string]grant
	// Tokens counts the codes swapped, and LastAuth is how the last one was paid for.
	Tokens   int
	LastAuth string
}

type grant struct {
	challenge, nonce, redirect, scope string
}

func (p *Provider) setup() {
	p.once.Do(func() {
		var err error
		if p.rsaKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if p.ecKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			panic(err)
		}
		p.kid = randomString()[:12]
		p.codes = map[string]grant{}
		if p.Alg == "" {
			p.Alg = "RS256"
		}
	})
}

func randomString() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// ServeHTTP is discovery, authorization, the token endpoint and the keys.
func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.setup()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		methods := p.AuthMethods
		if methods == nil {
			methods = []string{"client_secret_basic", "client_secret_post"}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                p.Issuer,
			"authorization_endpoint":                p.Issuer + "/authorize",
			"token_endpoint":                        p.Issuer + "/api/oidc/token",
			"jwks_uri":                              p.Issuer + "/.well-known/jwks.json",
			"response_types_supported":              []string{"code"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": methods,
			"id_token_signing_alg_values_supported": []string{p.Alg},
			"scopes_supported":                      []string{"openid", "profile", "email", "groups"},
		})
	case "/.well-known/jwks.json":
		writeJSON(w, http.StatusOK, map[string]any{"keys": []any{p.JWK()}})
	case "/authorize":
		p.authorize(w, r)
	case "/api/oidc/token":
		p.token(w, r)
	default:
		http.NotFound(w, r)
	}
}

// JWK is its public key.
func (p *Provider) JWK() map[string]any {
	p.setup()
	if p.Alg == "ES256" {
		pub := p.ecKey.PublicKey
		return map[string]any{"kty": "EC", "crv": "P-256", "kid": p.kid, "use": "sig", "alg": "ES256",
			"x": b64(pad(pub.X, 32)), "y": b64(pad(pub.Y, 32))}
	}
	return map[string]any{"kty": "RSA", "kid": p.kid, "use": "sig", "alg": "RS256",
		"n": b64(p.rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(p.rsaKey.E)).Bytes())}
}

func pad(n *big.Int, size int) []byte {
	b := make([]byte, size)
	return n.FillBytes(b)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case q.Get("client_id") != p.ClientID:
		http.Error(w, "unknown client", http.StatusBadRequest)
		return
	case q.Get("redirect_uri") != p.RedirectURL:
		http.Error(w, "that redirect isn't registered", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code", q.Get("code_challenge_method") != "S256", q.Get("code_challenge") == "":
		http.Error(w, "needs the code flow with PKCE S256", http.StatusBadRequest)
		return
	}
	code := randomString()
	p.mu.Lock()
	p.codes[code] = grant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri"), scope: q.Get("scope")}
	p.mu.Unlock()
	back, _ := url.Parse(p.RedirectURL)
	bq := back.Query()
	bq.Set("code", code)
	bq.Set("state", q.Get("state"))
	back.RawQuery = bq.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	id, secret, basic := r.BasicAuth()
	how := "client_secret_basic"
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret, how = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret"), "client_secret_post"
	}
	if id != p.ClientID || secret != p.ClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	p.mu.Lock()
	g, ok := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code"))
	p.mu.Unlock()
	if !ok || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != g.redirect {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if oidc.Challenge(r.PostForm.Get("code_verifier")) != g.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "PKCE verification failed"})
		return
	}
	now := p.now()
	claims := map[string]any{
		"iss": p.Issuer, "sub": p.Subject, "aud": p.ClientID,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "nonce": g.nonce,
		"preferred_username": p.Username, "name": p.Username,
	}
	if p.Groups != nil {
		claims["groups"] = p.Groups
	}
	header := map[string]any{"alg": p.Alg, "kid": p.kid, "typ": "JWT"}
	if p.Tamper != nil {
		p.Tamper(header, claims)
	}
	p.mu.Lock()
	p.Tokens++
	p.LastAuth = how
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": randomString(), "token_type": "Bearer", "expires_in": 3600,
		"id_token": p.Sign(header, claims),
	})
}

// Sign makes a token with its key, as the header's alg says. "none" gives no signature,
// and HS256 one made with the client secret, as an attacker might try.
func (p *Provider) Sign(header, claims map[string]any) string {
	p.setup()
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signed))
	var sig []byte
	switch header["alg"] {
	case "none":
	case "HS256":
		m := hmac.New(sha256.New, []byte(p.ClientSecret))
		m.Write([]byte(signed))
		sig = m.Sum(nil)
	case "ES256":
		r, s, err := ecdsa.Sign(rand.Reader, p.ecKey, sum[:])
		if err != nil {
			panic(err)
		}
		sig = append(pad(r, 32), pad(s, 32)...)
	default:
		var err error
		if sig, err = rsa.SignPKCS1v15(rand.Reader, p.rsaKey, crypto.SHA256, sum[:]); err != nil {
			panic(err)
		}
	}
	return signed + "." + b64(sig)
}

// Kid is its key's ID.
func (p *Provider) Kid() string {
	p.setup()
	return p.kid
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
