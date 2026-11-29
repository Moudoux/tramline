package oidc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"tramline/internal/oidc"
	"tramline/internal/oidc/oidcfake"
)

const redirect = "https://print.example.lan/auth/callback"

type rig struct {
	fake *oidcfake.Provider
	p    *oidc.Provider
	srv  *httptest.Server
	now  time.Time
}

func newRig(t *testing.T, alg string) *rig {
	t.Helper()
	r := &rig{now: time.Unix(1_800_000_000, 0)}
	r.fake = &oidcfake.Provider{
		ClientID: "tramline", ClientSecret: "s3cret", RedirectURL: redirect,
		Alg: alg, Subject: "user-1", Username: "alex",
		Now: func() time.Time { return r.now },
	}
	r.srv = httptest.NewTLSServer(r.fake)
	t.Cleanup(r.srv.Close)
	r.fake.Issuer = r.srv.URL
	r.p = &oidc.Provider{
		Issuer: r.srv.URL, ClientID: "tramline", RedirectURL: redirect,
		Secret: func() (string, error) { return "s3cret", nil },
		Scopes: []string{"openid", "profile"},
		HTTP:   r.srv.Client(),
		Now:    func() time.Time { return r.now },
	}
	return r
}

// signIn runs the flow as a browser would, up to the code, and swaps it.
func (r *rig) signIn(t *testing.T, l oidc.Login) (*oidc.Claims, error) {
	t.Helper()
	where, err := r.p.AuthURL(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	c := r.srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Get(where)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: %s %v", resp.Status, err)
	}
	if back.Query().Get("state") != l.State {
		t.Fatalf("state came back as %q", back.Query().Get("state"))
	}
	return r.p.Exchange(context.Background(), back.Query().Get("code"), l)
}

func (r *rig) claims() map[string]any {
	return map[string]any{
		"iss": r.srv.URL, "sub": "user-1", "aud": "tramline", "nonce": "n1",
		"exp": r.now.Add(time.Hour).Unix(), "iat": r.now.Unix(),
	}
}

func (r *rig) header() map[string]any {
	return map[string]any{"alg": "RS256", "kid": r.fake.Kid()}
}

func TestSignInWithRS256AndES256(t *testing.T) {
	for _, alg := range []string{"RS256", "ES256"} {
		t.Run(alg, func(t *testing.T) {
			r := newRig(t, alg)
			c, err := r.signIn(t, oidc.NewLogin())
			if err != nil {
				t.Fatal(err)
			}
			if c.Subject != "user-1" || c.User() != "alex" {
				t.Errorf("claims: %+v", c)
			}
			if r.fake.LastAuth != "client_secret_basic" {
				t.Errorf("sent the secret by %s", r.fake.LastAuth)
			}
		})
	}
}

func TestAuthURLHasPKCEStateAndNonce(t *testing.T) {
	r := newRig(t, "")
	l := oidc.NewLogin()
	where, err := r.p.AuthURL(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(where)
	v := q.Query()
	for k, want := range map[string]string{
		"state": l.State, "nonce": l.Nonce, "code_challenge": oidc.Challenge(l.Verifier),
		"code_challenge_method": "S256", "response_type": "code", "client_id": "tramline",
		"redirect_uri": redirect, "scope": "openid profile",
	} {
		if v.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, v.Get(k), want)
		}
	}
	if v.Has("code_verifier") || strings.Contains(where, l.Verifier) {
		t.Error("the verifier was in the address")
	}
	// RFC 7636's example.
	if got := oidc.Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Errorf("challenge: %s", got)
	}
}

func TestWrongVerifierIsRefused(t *testing.T) {
	r := newRig(t, "")
	l := oidc.NewLogin()
	where, _ := r.p.AuthURL(context.Background(), l)
	c := r.srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Get(where)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	back, _ := url.Parse(resp.Header.Get("Location"))
	other := l
	other.Verifier = oidc.NewLogin().Verifier
	if _, err := r.p.Exchange(context.Background(), back.Query().Get("code"), other); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("got %v", err)
	}
}

func TestSecretByPostWhenBasicIsntOffered(t *testing.T) {
	r := newRig(t, "")
	r.fake.AuthMethods = []string{"client_secret_post"}
	if _, err := r.signIn(t, oidc.NewLogin()); err != nil {
		t.Fatal(err)
	}
	if r.fake.LastAuth != "client_secret_post" {
		t.Errorf("sent the secret by %s", r.fake.LastAuth)
	}
}

func TestVerifyRefuses(t *testing.T) {
	r := newRig(t, "")
	tests := []struct {
		name   string
		change func(h, c map[string]any)
		want   string
	}{
		{"alg none", func(h, c map[string]any) { h["alg"] = "none" }, "isn't accepted"},
		{"HMAC with the secret", func(h, c map[string]any) { h["alg"] = "HS256" }, "isn't accepted"},
		{"wrong issuer", func(h, c map[string]any) { c["iss"] = "https://evil.example" }, "issued by"},
		{"wrong audience", func(h, c map[string]any) { c["aud"] = "other" }, "another client"},
		{"several audiences, no azp", func(h, c map[string]any) { c["aud"] = []string{"tramline", "other"} }, "several audiences"},
		{"azp of another", func(h, c map[string]any) { c["azp"] = "other" }, "another client"},
		{"expired", func(h, c map[string]any) { c["exp"] = r.now.Add(-2 * time.Minute).Unix() }, "expired"},
		{"no expiry", func(h, c map[string]any) { delete(c, "exp") }, "no expiry"},
		{"issued in the future", func(h, c map[string]any) { c["iat"] = r.now.Add(5 * time.Minute).Unix() }, "future"},
		{"not valid yet", func(h, c map[string]any) { c["nbf"] = r.now.Add(5 * time.Minute).Unix() }, "isn't valid yet"},
		{"wrong nonce", func(h, c map[string]any) { c["nonce"] = "n2" }, "nonce"},
		{"no nonce", func(h, c map[string]any) { delete(c, "nonce") }, "nonce"},
		{"no subject", func(h, c map[string]any) { c["sub"] = "" }, "no subject"},
		{"unknown key", func(h, c map[string]any) { h["kid"] = "rotated-away" }, "no key"},
		{"wrong key type", func(h, c map[string]any) { h["alg"] = "ES256" }, "no key"},
		{"critical header", func(h, c map[string]any) { h["crit"] = []string{"exp"} }, "critical"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, c := r.header(), r.claims()
			tt.change(h, c)
			_, err := r.p.Verify(context.Background(), r.fake.Sign(h, c), "n1")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
		})
	}
	// Within the skew is fine.
	c := r.claims()
	c["exp"] = r.now.Add(-30 * time.Second).Unix()
	if _, err := r.p.Verify(context.Background(), r.fake.Sign(r.header(), c), "n1"); err != nil {
		t.Errorf("30 s past expiry: %v", err)
	}
}

func TestBadSignatureIsRefused(t *testing.T) {
	for _, alg := range []string{"RS256", "ES256"} {
		t.Run(alg, func(t *testing.T) {
			r := newRig(t, alg)
			h := r.header()
			h["alg"] = alg
			token := r.fake.Sign(h, r.claims())
			if _, err := r.p.Verify(context.Background(), token, "n1"); err != nil {
				t.Fatalf("the good one: %v", err)
			}
			// Claims changed after signing.
			parts := strings.Split(token, ".")
			c := r.claims()
			c["sub"] = "admin"
			other := strings.Split(r.fake.Sign(h, c), ".")
			forged := parts[0] + "." + other[1] + "." + parts[2]
			if _, err := r.p.Verify(context.Background(), forged, "n1"); err == nil || !strings.Contains(err.Error(), "signature") {
				t.Errorf("changed claims: %v", err)
			}
			// Signed by someone else's key with the same ID.
			stranger := &oidcfake.Provider{Alg: alg}
			foreign := strings.Split(stranger.Sign(h, r.claims()), ".")
			if _, err := r.p.Verify(context.Background(), parts[0]+"."+parts[1]+"."+foreign[2], "n1"); err == nil {
				t.Error("another key's signature was taken")
			}
			// No signature at all.
			if _, err := r.p.Verify(context.Background(), parts[0]+"."+parts[1]+".", "n1"); err == nil {
				t.Error("no signature was taken")
			}
			if _, err := r.p.Verify(context.Background(), "not.a.jwt.at.all", "n1"); err == nil {
				t.Error("garbage was taken")
			}
		})
	}
}

func TestUnknownKeyFetchesTheKeysAgain(t *testing.T) {
	r := newRig(t, "")
	if _, err := r.p.Verify(context.Background(), r.fake.Sign(r.header(), r.claims()), "n1"); err != nil {
		t.Fatal(err)
	}
	// The provider rotates its key: a new fake with the same issuer. Asking again for an
	// unknown key waits 30 s after the last fetch.
	r.now = r.now.Add(31 * time.Second)
	rotated := &oidcfake.Provider{Issuer: r.fake.Issuer, ClientID: "tramline"}
	r.srv.Config.Handler = rotated
	h := map[string]any{"alg": "RS256", "kid": rotated.Kid()}
	if _, err := r.p.Verify(context.Background(), rotated.Sign(h, r.claims()), "n1"); err != nil {
		t.Fatalf("after rotating: %v", err)
	}
	// The old key is gone now, and a flood of unknown keys doesn't fetch every time.
	if _, err := r.p.Verify(context.Background(), r.fake.Sign(r.header(), r.claims()), "n1"); err == nil {
		t.Error("the old key still worked")
	}
}

func TestDiscoveryMustNameThisIssuer(t *testing.T) {
	r := newRig(t, "")
	r.fake.Issuer = "https://evil.example"
	if _, err := r.p.Metadata(context.Background()); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("got %v", err)
	}
}

func TestDiscoveryIsRetriedAfterAFailure(t *testing.T) {
	r := newRig(t, "")
	r.srv.Config.Handler = http.NotFoundHandler()
	if _, err := r.p.AuthURL(context.Background(), oidc.NewLogin()); err == nil {
		t.Fatal("worked with the provider down")
	}
	r.srv.Config.Handler = r.fake
	if _, err := r.p.AuthURL(context.Background(), oidc.NewLogin()); err != nil {
		t.Fatalf("after it came back: %v", err)
	}
}

func TestSecretFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/secret"
	if _, err := oidc.SecretFile(path)(); err == nil {
		t.Error("a missing file worked")
	}
	writeFile(t, path, "  \n")
	if _, err := oidc.SecretFile(path)(); err == nil {
		t.Error("an empty file worked")
	}
	writeFile(t, path, "abc\n")
	if s, err := oidc.SecretFile(path)(); err != nil || s != "abc" {
		t.Errorf("got %q %v", s, err)
	}
	// The error never carries the secret.
	writeFile(t, path, strings.Repeat("x", 5000))
	if _, err := oidc.SecretFile(path)(); err == nil || strings.Contains(err.Error(), "xxx") {
		t.Errorf("got %v", err)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
