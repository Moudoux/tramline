package webgui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"tramline/internal/oidc"
	"tramline/internal/oidc/oidcfake"
)

// fakeApp stands in for the GUI and records what reaches it.
type fakeApp struct {
	mu   sync.Mutex
	seen []string
	// streamEnded is closed when a request to /v1/events ends.
	streamEnded chan struct{}
}

func (a *fakeApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.seen = append(a.seen, r.Method+" "+r.URL.Path)
	a.mu.Unlock()
	switch r.URL.Path {
	case "/gui/info":
		writeJSON(w, http.StatusOK, Info(r))
	case "/v1/events":
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(a.streamEnded)
	default:
		io.WriteString(w, "app")
	}
}

func (a *fakeApp) got() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

type rig struct {
	t      *testing.T
	fake   *oidcfake.Provider
	idp    *httptest.Server
	gate   *Gate
	site   *httptest.Server
	app    *fakeApp
	mu     sync.Mutex
	now    time.Time
	public string
}

func (r *rig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *rig) advance(d time.Duration) {
	r.mu.Lock()
	r.now = r.now.Add(d)
	r.mu.Unlock()
}

func newRig(t *testing.T, groups []string) *rig {
	t.Helper()
	r := &rig{t: t, now: time.Unix(1_800_000_000, 0), app: &fakeApp{streamEnded: make(chan struct{})}}
	r.fake = &oidcfake.Provider{ClientID: "tramline", ClientSecret: "s3cret", Subject: "user-1", Username: "alex", Now: r.clock}
	r.idp = httptest.NewTLSServer(r.fake)
	t.Cleanup(r.idp.Close)
	r.fake.Issuer = r.idp.URL

	// The site's address is only known once it listens, so the gate is put in after.
	var gate http.Handler
	r.site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { gate.ServeHTTP(w, req) }))
	t.Cleanup(r.site.Close)
	r.public = r.site.URL
	r.fake.RedirectURL = RedirectURL(r.public)
	r.gate = New(Options{
		PublicURL: r.public,
		Provider: &oidc.Provider{
			Issuer: r.idp.URL, ClientID: "tramline", RedirectURL: RedirectURL(r.public),
			Secret: func() (string, error) { return "s3cret", nil },
			Scopes: Scopes(groups), HTTP: r.idp.Client(), Now: r.clock,
		},
		AllowedGroups: groups,
		App:           r.app,
		Now:           r.clock,
	})
	gate = r.gate
	return r
}

// browser is a cookie jar that trusts the fake provider.
func (r *rig) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	c := r.idp.Client()
	c.Jar = jar
	return c
}

// noFollow is the same browser, stopping at each redirect.
func noFollow(c *http.Client) *http.Client {
	out := *c
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}

func get(t *testing.T, c *http.Client, where string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(where)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// signIn goes to the page and follows the sign-in through, as a browser does.
func (r *rig) signIn(c *http.Client) {
	r.t.Helper()
	resp, body := get(r.t, c, r.public+"/")
	if resp.StatusCode != http.StatusOK || body != "app" {
		r.t.Fatalf("signing in ended at %s: %d %s", resp.Request.URL, resp.StatusCode, body)
	}
}

func (r *rig) info(c *http.Client) (int, map[string]any) {
	r.t.Helper()
	resp, body := get(r.t, c, r.public+"/gui/info")
	var out map[string]any
	json.Unmarshal([]byte(body), &out)
	return resp.StatusCode, out
}

// send makes a request as the page does, with the session's token unless changed.
func (r *rig) send(c *http.Client, method, path string, change func(*http.Request)) int {
	r.t.Helper()
	_, info := r.info(c)
	req, _ := http.NewRequest(method, r.public+path, strings.NewReader("{}"))
	req.Header.Set("Origin", r.public)
	if tok, ok := info["csrf"].(string); ok {
		req.Header.Set(CSRFHeader, tok)
	}
	if change != nil {
		change(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestSignInAndInfo(t *testing.T) {
	r := newRig(t, nil)
	c := r.browser()
	r.signIn(c)
	code, info := r.info(c)
	if code != http.StatusOK || info["user"] != "alex" || info["mode"] != "web" || len(info["csrf"].(string)) != 64 {
		t.Fatalf("info: %d %v", code, info)
	}
	if r.fake.Tokens != 1 {
		t.Errorf("swapped %d codes", r.fake.Tokens)
	}
	// Signed in already, so the sign-in page goes straight to the GUI.
	if resp, _ := get(t, noFollow(c), r.public+LoginPath); resp.Header.Get("Location") != "/" {
		t.Errorf("sign-in when signed in went to %q", resp.Header.Get("Location"))
	}
}

func TestEverythingButSignInNeedsASession(t *testing.T) {
	r := newRig(t, nil)
	c := noFollow(r.browser())
	if resp, _ := get(t, c, r.public+"/"); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != LoginPath {
		t.Errorf("the page: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, path := range []string{"/gui.js", "/gui.css", "/shared/view.js", "/v1/status", "/v1/events", "/pi/events", "/pi/status", "/pi/model/1", "/gui/info", "/gui/upload"} {
		resp, body := get(t, c, r.public+path)
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, LoginPath) {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	for _, path := range []string{"/v1/estop", "/gui/upload?name=a.gcode", "/v1/print"} {
		if code := r.send(c, http.MethodPost, path, nil); code != http.StatusUnauthorized {
			t.Errorf("POST %s: %d", path, code)
		}
	}
	if got := r.app.got(); len(got) != 0 {
		t.Errorf("reached the GUI: %v", got)
	}
	for _, path := range []string{"/auth/auth.css", "/auth/theme.css", "/auth/icon.svg", SignedOutPath} {
		if resp, _ := get(t, c, r.public+path); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	if resp, _ := get(t, c, r.public+"/auth/other"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown sign-in path: %d", resp.StatusCode)
	}
}

// startLogin goes to the sign-in page and the provider, and gives the callback's address.
func (r *rig) startLogin(c *http.Client) *url.URL {
	r.t.Helper()
	resp, _ := get(r.t, c, r.public+LoginPath)
	if resp.StatusCode != http.StatusSeeOther {
		r.t.Fatalf("sign-in: %d", resp.StatusCode)
	}
	resp, _ = get(r.t, c, resp.Header.Get("Location"))
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || resp.StatusCode != http.StatusFound {
		r.t.Fatalf("provider: %d %v", resp.StatusCode, err)
	}
	return back
}

func signedIn(t *testing.T, r *rig, c *http.Client) bool {
	t.Helper()
	code, _ := r.info(c)
	return code == http.StatusOK
}

func TestCallbackRefuses(t *testing.T) {
	t.Run("wrong state", func(t *testing.T) {
		r := newRig(t, nil)
		c := noFollow(r.browser())
		back := r.startLogin(c)
		q := back.Query()
		q.Set("state", oidc.NewLogin().State)
		back.RawQuery = q.Encode()
		if resp, _ := get(t, c, back.String()); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("got %d", resp.StatusCode)
		}
		if signedIn(t, r, c) || r.fake.Tokens != 0 {
			t.Error("signed in, or swapped the code")
		}
	})
	t.Run("another browser's callback", func(t *testing.T) {
		r := newRig(t, nil)
		back := r.startLogin(noFollow(r.browser()))
		other := noFollow(r.browser())
		if resp, _ := get(t, other, back.String()); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("got %d", resp.StatusCode)
		}
		if signedIn(t, r, other) {
			t.Error("the other browser signed in")
		}
	})
	t.Run("used twice", func(t *testing.T) {
		r := newRig(t, nil)
		c := noFollow(r.browser())
		back := r.startLogin(c)
		if resp, _ := get(t, c, back.String()); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("first: %d", resp.StatusCode)
		}
		fresh := noFollow(r.browser())
		r.startLogin(fresh) // a login cookie of its own, which doesn't match
		if resp, _ := get(t, c, back.String()); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("second: %d", resp.StatusCode)
		}
	})
	t.Run("took too long", func(t *testing.T) {
		r := newRig(t, nil)
		c := noFollow(r.browser())
		back := r.startLogin(c)
		r.advance(loginLife + time.Second)
		if resp, _ := get(t, c, back.String()); resp.StatusCode != http.StatusBadRequest || signedIn(t, r, c) {
			t.Errorf("got %d", resp.StatusCode)
		}
	})
	t.Run("provider refused", func(t *testing.T) {
		r := newRig(t, nil)
		c := noFollow(r.browser())
		back := r.startLogin(c)
		q := back.Query()
		q.Del("code")
		q.Set("error", "access_denied")
		q.Set("error_description", "<script>alert(1)</script>")
		back.RawQuery = q.Encode()
		resp, body := get(t, c, back.String())
		if resp.StatusCode != http.StatusForbidden || strings.Contains(body, "<script>") {
			t.Errorf("got %d %s", resp.StatusCode, body)
		}
	})
	t.Run("wrong nonce", func(t *testing.T) {
		r := newRig(t, nil)
		r.fake.Tamper = func(h, c map[string]any) { c["nonce"] = "someone-elses" }
		c := noFollow(r.browser())
		if resp, _ := get(t, c, r.startLogin(c).String()); resp.StatusCode != http.StatusBadGateway || signedIn(t, r, c) {
			t.Errorf("got %d", resp.StatusCode)
		}
	})
	t.Run("alg none", func(t *testing.T) {
		r := newRig(t, nil)
		r.fake.Tamper = func(h, c map[string]any) { h["alg"] = "none" }
		c := noFollow(r.browser())
		if resp, _ := get(t, c, r.startLogin(c).String()); resp.StatusCode != http.StatusBadGateway || signedIn(t, r, c) {
			t.Errorf("got %d", resp.StatusCode)
		}
	})
}

func TestAllowedGroups(t *testing.T) {
	r := newRig(t, []string{"printing"})
	r.fake.Groups = []string{"family"}
	c := noFollow(r.browser())
	where, _ := url.Parse(func() string {
		resp, _ := get(t, c, r.public+LoginPath)
		return resp.Header.Get("Location")
	}())
	if !strings.Contains(where.Query().Get("scope"), "groups") {
		t.Errorf("scope %q has no groups", where.Query().Get("scope"))
	}
	if resp, _ := get(t, c, r.startLogin(c).String()); resp.StatusCode != http.StatusForbidden || signedIn(t, r, c) {
		t.Errorf("not in the group: %d", resp.StatusCode)
	}
	r.fake.Groups = []string{"family", "printing"}
	r.signIn(r.browser())

	// With none set, groups aren't asked for, and anyone the provider signs in is let in.
	open := newRig(t, nil)
	resp, _ := get(t, noFollow(open.browser()), open.public+LoginPath)
	where, _ = url.Parse(resp.Header.Get("Location"))
	if strings.Contains(where.Query().Get("scope"), "groups") {
		t.Errorf("asked for groups: %q", where.Query().Get("scope"))
	}
}

func TestSessionsRunOut(t *testing.T) {
	r := newRig(t, nil)
	c := r.browser()
	r.signIn(c)
	r.advance(IdleLife - time.Minute)
	if !signedIn(t, r, c) {
		t.Fatal("ran out before the idle timeout")
	}
	r.advance(IdleLife - time.Minute)
	if !signedIn(t, r, c) {
		t.Fatal("being used didn't keep it")
	}
	r.advance(IdleLife)
	if signedIn(t, r, c) {
		t.Fatal("still signed in after an idle hour")
	}

	// In use all along, it still ends after SessionLife.
	c = r.browser()
	r.signIn(c)
	for elapsed := time.Duration(0); elapsed < SessionLife-30*time.Minute; elapsed += 30 * time.Minute {
		r.advance(30 * time.Minute)
		if !signedIn(t, r, c) {
			t.Fatalf("ran out after %s", elapsed)
		}
	}
	r.advance(30 * time.Minute)
	if signedIn(t, r, c) {
		t.Fatal("still signed in after its lifetime")
	}
}

func TestCSRF(t *testing.T) {
	r := newRig(t, nil)
	c := r.browser()
	r.signIn(c)
	for name, change := range map[string]func(*http.Request){
		"no origin":        func(req *http.Request) { req.Header.Del("Origin") },
		"other origin":     func(req *http.Request) { req.Header.Set("Origin", "https://evil.example") },
		"null origin":      func(req *http.Request) { req.Header.Set("Origin", "null") },
		"no token":         func(req *http.Request) { req.Header.Del(CSRFHeader) },
		"wrong token":      func(req *http.Request) { req.Header.Set(CSRFHeader, strings.Repeat("0", 64)) },
		"cross-site fetch": func(req *http.Request) { req.Header.Set("Sec-Fetch-Site", "cross-site") },
		"same-site fetch":  func(req *http.Request) { req.Header.Set("Sec-Fetch-Site", "same-site") },
	} {
		if code := r.send(c, http.MethodPost, "/v1/estop", change); code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}
	for _, s := range r.app.got() {
		if s == "POST /v1/estop" {
			t.Fatal("a forged request got through")
		}
	}
	if code := r.send(c, http.MethodPost, "/v1/estop", nil); code != http.StatusOK {
		t.Errorf("the page's own request: %d", code)
	}

	// Another site can't read anything, but may link to the page.
	req, _ := http.NewRequest(http.MethodGet, r.public+"/v1/status", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err := c.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site GET: %v %v", resp.StatusCode, err)
	}
	req, _ = http.NewRequest(http.MethodGet, r.public+"/", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	if resp, err := c.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("a link to the page: %v %v", resp.StatusCode, err)
	}
}

func TestSignOutEndsTheSessionAndItsStreams(t *testing.T) {
	r := newRig(t, nil)
	c := r.browser()
	r.signIn(c)
	stream, err := c.Get(r.public + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()

	if code := r.send(c, http.MethodPost, LogoutPath, func(req *http.Request) { req.Header.Del(CSRFHeader) }); code != http.StatusForbidden {
		t.Errorf("sign-out with no token: %d", code)
	}
	if code := r.send(c, http.MethodPost, LogoutPath, func(req *http.Request) { req.Header.Set("Origin", "https://evil.example") }); code != http.StatusForbidden {
		t.Errorf("sign-out from another site: %d", code)
	}
	if !signedIn(t, r, c) {
		t.Fatal("signed out by a forged request")
	}
	if code := r.send(c, http.MethodPost, LogoutPath, nil); code != http.StatusOK {
		t.Fatalf("sign-out: %d", code)
	}
	select {
	case <-r.app.streamEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream carried on after signing out")
	}
	if signedIn(t, r, c) {
		t.Fatal("still signed in")
	}
}

func TestCookiesAndRedirectFromThePublicURLOnly(t *testing.T) {
	r := newRig(t, nil)
	g := New(Options{
		PublicURL: "https://print.example.lan",
		Provider: &oidc.Provider{
			Issuer: r.idp.URL, ClientID: "tramline", RedirectURL: RedirectURL("https://print.example.lan"),
			Secret: func() (string, error) { return "s3cret", nil }, Scopes: Scopes(nil), HTTP: r.idp.Client(), Now: r.clock,
		},
		App: r.app,
		Now: r.clock,
	})
	req := httptest.NewRequest(http.MethodGet, "http://172.17.0.1:8727"+LoginPath, nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "http")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	where, err := url.Parse(w.Header().Get("Location"))
	if err != nil || where.Query().Get("redirect_uri") != "https://print.example.lan"+CallbackPath {
		t.Fatalf("redirect: %q", w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies: %v", cookies)
	}
	k := cookies[0]
	if k.Name != "__Host-tramline-login" || !k.Secure || !k.HttpOnly || k.SameSite != http.SameSiteLaxMode || k.Path != "/" || k.Domain != "" {
		t.Errorf("sign-in cookie: %+v", k)
	}

	// The provider sends the browser back with a code.
	c := noFollow(r.idp.Client())
	r.fake.RedirectURL = RedirectURL("https://print.example.lan")
	resp, _ := get(t, c, where.String())
	back := resp.Header.Get("Location")
	req = httptest.NewRequest(http.MethodGet, back, nil)
	req.AddCookie(k)
	w = httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}
	var session *http.Cookie
	for _, k := range w.Result().Cookies() {
		if k.Name == "__Host-tramline-session" {
			session = k
		}
	}
	if session == nil || !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode || session.Path != "/" || session.MaxAge != int(SessionLife.Seconds()) {
		t.Errorf("session cookie: %+v", session)
	}

	// Signed in, behind the proxy: the origin is the public URL's, whatever Host says.
	g.mu.Lock()
	var csrf string
	for _, s := range g.sessions {
		csrf = s.csrf
	}
	g.mu.Unlock()
	for origin, want := range map[string]int{"https://print.example.lan": http.StatusOK, "http://172.17.0.1:8727": http.StatusForbidden} {
		req = httptest.NewRequest(http.MethodPost, "http://172.17.0.1:8727/v1/cool", strings.NewReader("{}"))
		req.Header.Set("Origin", origin)
		req.Header.Set(CSRFHeader, csrf)
		req.AddCookie(session)
		w = httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("origin %s: %d", origin, w.Code)
		}
	}
}

func TestProviderDownGivesAPageNotAFailure(t *testing.T) {
	r := newRig(t, nil)
	r.idp.Config.Handler = http.NotFoundHandler()
	resp, body := get(t, noFollow(r.browser()), r.public+LoginPath)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Try again") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	r.idp.Config.Handler = r.fake
	r.signIn(r.browser())
}

func TestRunEndsSessionsThatRanOut(t *testing.T) {
	r := newRig(t, nil)
	c := r.browser()
	r.signIn(c)
	r.advance(IdleLife)
	r.gate.sweep()
	r.gate.mu.Lock()
	n := len(r.gate.sessions)
	r.gate.mu.Unlock()
	if n != 0 {
		t.Errorf("%d sessions left", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.gate.Run(ctx); close(done) }()
	cancel()
	<-done
}
