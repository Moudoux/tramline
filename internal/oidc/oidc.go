// Package oidc signs users in with an OpenID Connect provider, such as Pocket ID, by the
// authorization code flow with PKCE, as a confidential client. It's the standard library
// only: discovery, the code exchange, the provider's keys (JWKS) and checking ID tokens.
//
// An ID token is only taken from the provider's token endpoint, over TLS, in exchange for
// a code with the client secret and the PKCE verifier. Its signature is still checked
// against the provider's keys, along with its issuer, audience, times and nonce, so a
// token is never trusted for where it came from alone.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// Skew is how far the provider's clock may be from this one.
	Skew = time.Minute
	// metadataLife is how long discovery and the keys are kept before being fetched again.
	metadataLife = 24 * time.Hour
	// refetchKeysEvery limits fetching the keys again for a key ID that isn't known.
	refetchKeysEvery = 30 * time.Second
	// maxResponse is plenty for any of the provider's answers.
	maxResponse = 1 << 20
	// maxSecret is plenty for a client secret.
	maxSecret   = 4096
	httpTimeout = 15 * time.Second
)

// Metadata is what's used from the provider's discovery document.
type Metadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
	ResponseTypes         []string `json:"response_types_supported"`
}

// Claims are what's used from a checked ID token.
type Claims struct {
	Issuer            string   `json:"iss"`
	Subject           string   `json:"sub"`
	Nonce             string   `json:"nonce"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	Email             string   `json:"email"`
	Groups            []string `json:"groups"`
	Expiry            time.Time
	IssuedAt          time.Time
}

// User is how the claims name someone, for the page and the log.
func (c *Claims) User() string {
	for _, s := range []string{c.PreferredUsername, c.Name, c.Email} {
		if s != "" {
			return s
		}
	}
	return c.Subject
}

// Provider is one provider and this server's client there. Discovery and the keys are
// fetched when first needed, and again if that failed, so the provider being down when
// the server starts doesn't matter.
type Provider struct {
	Issuer   string
	ClientID string
	// Secret gives the client secret, read when it's needed, so a changed one is used
	// without a restart.
	Secret func() (string, error)
	// RedirectURL is the callback's address, made from the public URL.
	RedirectURL string
	Scopes      []string
	// HTTP is for talking to the provider. Nil means one that trusts the system's
	// certificate authorities.
	HTTP *http.Client
	// Now is the clock, replaced in tests.
	Now func() time.Time

	mu          sync.Mutex
	meta        *Metadata
	metaAt      time.Time
	keys        map[string]publicKey
	keyList     []publicKey
	keysAt      time.Time
	keysTriedAt time.Time
}

// SecretFile reads a client secret from a file, with surrounding space taken off.
func SecretFile(path string) func() (string, error) {
	return func() (string, error) {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("can't read the client secret: %w", err)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxSecret+1))
		if err != nil {
			return "", fmt.Errorf("can't read the client secret: %w", err)
		}
		if len(b) > maxSecret {
			return "", fmt.Errorf("the client secret file %s is too big", path)
		}
		secret := strings.TrimSpace(string(b))
		if secret == "" {
			return "", fmt.Errorf("the client secret file %s is empty", path)
		}
		return secret, nil
	}
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provider) client() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return DefaultHTTP()
}

// DefaultHTTP talks to a provider with the system's certificate authorities, and never
// follows a redirect, so nothing sent to the provider can be sent on elsewhere.
func DefaultHTTP() *http.Client {
	return &http.Client{
		Timeout: httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Login is one sign-in in progress: what the callback must match.
type Login struct {
	State    string
	Nonce    string
	Verifier string
}

// NewLogin makes a sign-in's random state, nonce and PKCE verifier.
func NewLogin() Login {
	return Login{State: random(), Nonce: random(), Verifier: random()}
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Challenge is the PKCE S256 challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Metadata fetches the discovery document, or gives the one already fetched.
func (p *Provider) Metadata(ctx context.Context) (*Metadata, error) {
	p.mu.Lock()
	if p.meta != nil && p.now().Sub(p.metaAt) < metadataLife {
		m := p.meta
		p.mu.Unlock()
		return m, nil
	}
	p.mu.Unlock()

	var m Metadata
	where := strings.TrimSuffix(p.Issuer, "/") + "/.well-known/openid-configuration"
	if err := p.getJSON(ctx, where, &m); err != nil {
		return nil, fmt.Errorf("can't fetch the provider's discovery document: %w", err)
	}
	if err := p.checkMetadata(&m); err != nil {
		return nil, fmt.Errorf("the provider's discovery document: %w", err)
	}
	p.mu.Lock()
	p.meta, p.metaAt = &m, p.now()
	p.mu.Unlock()
	return &m, nil
}

func (p *Provider) checkMetadata(m *Metadata) error {
	if m.Issuer != p.Issuer {
		return fmt.Errorf("its issuer is %q, not %q", m.Issuer, p.Issuer)
	}
	issuer, err := url.Parse(p.Issuer)
	if err != nil {
		return err
	}
	for name, raw := range map[string]string{
		"authorization_endpoint": m.AuthorizationEndpoint,
		"token_endpoint":         m.TokenEndpoint,
		"jwks_uri":               m.JWKSURI,
	} {
		u, err := url.Parse(raw)
		if err != nil || raw == "" || u.Host == "" {
			return fmt.Errorf("%s %q isn't an address", name, raw)
		}
		// Plain http only if the issuer is too, which is only allowed on loopback.
		if u.Scheme != "https" && !(u.Scheme == "http" && issuer.Scheme == "http") {
			return fmt.Errorf("%s %q must use https", name, raw)
		}
	}
	if len(m.CodeChallengeMethods) > 0 && !slices.Contains(m.CodeChallengeMethods, "S256") {
		return errors.New("it doesn't offer PKCE with S256")
	}
	if len(m.ResponseTypes) > 0 && !slices.Contains(m.ResponseTypes, "code") {
		return errors.New("it doesn't offer the authorization code flow")
	}
	if _, err := authMethod(m); err != nil {
		return err
	}
	return nil
}

// authMethod picks how to send the client secret. With none listed, the standard's
// default is client_secret_basic.
func authMethod(m *Metadata) (string, error) {
	switch {
	case len(m.TokenAuthMethods) == 0, slices.Contains(m.TokenAuthMethods, "client_secret_basic"):
		return "client_secret_basic", nil
	case slices.Contains(m.TokenAuthMethods, "client_secret_post"):
		return "client_secret_post", nil
	}
	return "", fmt.Errorf("it offers neither client_secret_basic nor client_secret_post, only %v", m.TokenAuthMethods)
}

func (p *Provider) getJSON(ctx context.Context, where string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, where, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", where, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(out)
}

// AuthURL is where to send the browser to sign in.
func (p *Provider) AuthURL(ctx context.Context, l Login) (string, error) {
	m, err := p.Metadata(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(m.AuthorizationEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.ClientID)
	q.Set("redirect_uri", p.RedirectURL)
	q.Set("scope", strings.Join(p.Scopes, " "))
	q.Set("state", l.State)
	q.Set("nonce", l.Nonce)
	q.Set("code_challenge", Challenge(l.Verifier))
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Exchange swaps a code for an ID token, and checks it.
func (p *Provider) Exchange(ctx context.Context, code string, l Login) (*Claims, error) {
	m, err := p.Metadata(ctx)
	if err != nil {
		return nil, err
	}
	method, err := authMethod(m)
	if err != nil {
		return nil, err
	}
	secret, err := p.Secret()
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.RedirectURL},
		"code_verifier": {l.Verifier},
	}
	if method == "client_secret_post" {
		form.Set("client_id", p.ClientID)
		form.Set("client_secret", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if method == "client_secret_basic" {
		// RFC 6749 2.3.1: each is form-encoded first.
		req.SetBasicAuth(url.QueryEscape(p.ClientID), url.QueryEscape(secret))
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach the token endpoint: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		IDToken     string `json:"id_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&out); err != nil {
		return nil, fmt.Errorf("the token endpoint answered %s, which can't be read", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the token endpoint refused the code: %s %q %q", resp.Status, clip(out.Error), clip(out.Description))
	}
	if out.IDToken == "" {
		return nil, errors.New("the token endpoint gave no ID token")
	}
	return p.Verify(ctx, out.IDToken, l.Nonce)
}

// clip keeps what the provider says short in the log.
func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

// Verify checks an ID token: its signature against the provider's keys, its issuer,
// audience and times, and that its nonce is this sign-in's.
func (p *Provider) Verify(ctx context.Context, raw, nonce string) (*Claims, error) {
	header, payload, signed, sig, err := split(raw)
	if err != nil {
		return nil, err
	}
	alg, ok := algs[header.Alg]
	if !ok {
		return nil, fmt.Errorf("ID token: the %q algorithm isn't accepted", header.Alg)
	}
	if len(header.Crit) > 0 {
		return nil, errors.New("ID token: it has critical header fields, which aren't understood")
	}
	key, err := p.key(ctx, header.Kid, alg)
	if err != nil {
		return nil, err
	}
	if err := alg.verify(key.key, []byte(signed), sig); err != nil {
		return nil, fmt.Errorf("ID token: %w", err)
	}
	return p.checkClaims(payload, nonce)
}

type tokenHeader struct {
	Alg  string   `json:"alg"`
	Kid  string   `json:"kid"`
	Crit []string `json:"crit"`
}

// split takes a compact JWS apart.
func split(raw string) (h tokenHeader, payload []byte, signed string, sig []byte, err error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return h, nil, "", nil, errors.New("ID token: it isn't a signed JWT")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return h, nil, "", nil, errors.New("ID token: its header can't be read")
	}
	if err := json.Unmarshal(hb, &h); err != nil {
		return h, nil, "", nil, errors.New("ID token: its header can't be read")
	}
	payload, err = base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return h, nil, "", nil, errors.New("ID token: its claims can't be read")
	}
	sig, err = base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return h, nil, "", nil, errors.New("ID token: its signature can't be read")
	}
	return h, payload, parts[0] + "." + parts[1], sig, nil
}

// audience is a string or a list of them.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("aud must be a string or a list of strings")
	}
	*a = many
	return nil
}

// numericDate is seconds since 1970, which JSON may give with a fraction.
type numericDate struct {
	set bool
	t   time.Time
}

func (d *numericDate) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err != nil || f < 0 || f > 1e11 {
		return errors.New("a time must be a number of seconds")
	}
	sec := math.Floor(f)
	d.set = true
	d.t = time.Unix(int64(sec), int64((f-sec)*1e9))
	return nil
}

func (p *Provider) checkClaims(payload []byte, nonce string) (*Claims, error) {
	var c struct {
		Claims
		Audience  audience    `json:"aud"`
		AZP       string      `json:"azp"`
		Exp       numericDate `json:"exp"`
		Iat       numericDate `json:"iat"`
		Nbf       numericDate `json:"nbf"`
		RawGroups any         `json:"groups"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("ID token: its claims can't be read: %w", err)
	}
	now := p.now()
	switch {
	case c.Issuer != p.Issuer:
		return nil, fmt.Errorf("ID token: it was issued by %q, not %q", c.Issuer, p.Issuer)
	case c.Subject == "":
		return nil, errors.New("ID token: it has no subject")
	case !slices.Contains(c.Audience, p.ClientID):
		return nil, errors.New("ID token: it's for another client")
	case len(c.Audience) > 1 && c.AZP != p.ClientID:
		return nil, errors.New("ID token: it has several audiences and isn't authorized for this client")
	case c.AZP != "" && c.AZP != p.ClientID:
		return nil, errors.New("ID token: it was authorized for another client")
	case !c.Exp.set:
		return nil, errors.New("ID token: it has no expiry")
	case !now.Before(c.Exp.t.Add(Skew)):
		return nil, errors.New("ID token: it has expired")
	case !c.Iat.set:
		return nil, errors.New("ID token: it has no issue time")
	case c.Iat.t.After(now.Add(Skew)):
		return nil, errors.New("ID token: it was issued in the future")
	case c.Nbf.set && c.Nbf.t.After(now.Add(Skew)):
		return nil, errors.New("ID token: it isn't valid yet")
	case nonce == "" || len(c.Nonce) != len(nonce) || !constantEqual(c.Nonce, nonce):
		return nil, errors.New("ID token: its nonce isn't this sign-in's")
	}
	out := c.Claims
	out.Expiry, out.IssuedAt = c.Exp.t, c.Iat.t
	// Groups may be a list or, from some providers, one string.
	switch g := c.RawGroups.(type) {
	case string:
		out.Groups = []string{g}
	case []any:
		out.Groups = nil
		for _, v := range g {
			if s, ok := v.(string); ok {
				out.Groups = append(out.Groups, s)
			}
		}
	default:
		out.Groups = nil
	}
	return &out, nil
}

// key finds the key for a token, fetching the keys again once if its ID isn't known,
// as the provider may have rotated them.
func (p *Provider) key(ctx context.Context, kid string, alg algorithm) (publicKey, error) {
	if k, ok := p.findKey(kid, alg); ok {
		return k, nil
	}
	p.mu.Lock()
	tooSoon := !p.keysTriedAt.IsZero() && p.now().Sub(p.keysTriedAt) < refetchKeysEvery && p.keys != nil
	p.mu.Unlock()
	if tooSoon {
		return publicKey{}, fmt.Errorf("ID token: no key %q of the provider's for %s", kid, alg.name)
	}
	if err := p.fetchKeys(ctx); err != nil {
		return publicKey{}, err
	}
	if k, ok := p.findKey(kid, alg); ok {
		return k, nil
	}
	return publicKey{}, fmt.Errorf("ID token: no key %q of the provider's for %s", kid, alg.name)
}

func (p *Provider) findKey(kid string, alg algorithm) (publicKey, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys == nil || p.now().Sub(p.keysAt) >= metadataLife {
		return publicKey{}, false
	}
	usable := func(k publicKey) bool { return k.fits(alg) }
	if kid != "" {
		k, ok := p.keys[kid]
		return k, ok && usable(k)
	}
	// With no key ID, only a single key that fits will do.
	var found []publicKey
	for _, k := range p.keyList {
		if usable(k) {
			found = append(found, k)
		}
	}
	if len(found) != 1 {
		return publicKey{}, false
	}
	return found[0], true
}

func (p *Provider) fetchKeys(ctx context.Context) error {
	m, err := p.Metadata(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.keysTriedAt = p.now()
	p.mu.Unlock()
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := p.getJSON(ctx, m.JWKSURI, &set); err != nil {
		return fmt.Errorf("can't fetch the provider's keys: %w", err)
	}
	keys := map[string]publicKey{}
	var list []publicKey
	for _, raw := range set.Keys {
		k, err := parseJWK(raw)
		if err != nil {
			// A key of a kind that isn't used here doesn't spoil the others.
			continue
		}
		list = append(list, k)
		if k.kid != "" {
			keys[k.kid] = k
		}
	}
	if len(list) == 0 {
		return errors.New("the provider's keys have none that can be used")
	}
	p.mu.Lock()
	p.keys, p.keyList, p.keysAt = keys, list, p.now()
	p.mu.Unlock()
	return nil
}
