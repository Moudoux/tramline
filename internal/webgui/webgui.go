// Package webgui serves the full GUI from the server, behind an OpenID Connect sign-in,
// for a reverse proxy that terminates TLS at the public URL. It's gui.App, the same page
// and routes as tramline gui, with this package in front instead of the one-time link:
//
//   - Only the sign-in pages under /auth/ need no session. Everything else, the page,
//     its scripts, the 3D view, the API, the status streams and uploads, needs one.
//   - A session is a random 32-byte ID in a cookie, kept in this server's memory, with
//     an absolute lifetime and an idle timeout. Signing out or a restart ends it, and
//     ends any status stream it has open.
//   - Anything but GET and HEAD must come from the public URL's origin and carry the
//     session's CSRF token in a header, which only the page itself can read.
//   - Requests from other sites are refused, apart from following a link to the page.
//
// Addresses come from the public URL alone, never from Host or X-Forwarded-* headers.
package webgui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"tramline/internal/oidc"
	"tramline/internal/webui"
)

// The sign-in's paths. CallbackPath goes in the provider's client settings, after the
// public URL.
const (
	LoginPath     = "/auth/login"
	CallbackPath  = "/auth/callback"
	LogoutPath    = "/auth/logout"
	SignedOutPath = "/auth/signed-out"
)

// CSRFHeader carries the session's CSRF token on anything but GET and HEAD.
const CSRFHeader = "X-Tramline-CSRF"

const (
	// SessionLife is how long a sign-in lasts, however busy.
	SessionLife = 12 * time.Hour
	// IdleLife ends a session nothing has used for this long. The page asks for the
	// status every few seconds while it's showing.
	IdleLife = time.Hour
	// loginLife is how long a sign-in may take at the provider.
	loginLife = 10 * time.Minute
	// maxSessions and maxLogins bound what's kept in memory. The oldest go first.
	maxSessions = 64
	maxLogins   = 64
	// providerTimeout is for each step that talks to the provider.
	providerTimeout = 20 * time.Second
	sweepEvery      = time.Minute
	csp             = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// Options are what New needs.
type Options struct {
	// PublicURL is scheme://host of the proxy, with no path.
	PublicURL string
	Provider  *oidc.Provider
	// AllowedGroups, if any, must include one of the user's groups.
	AllowedGroups []string
	// App is the GUI, which only signed-in requests reach.
	App http.Handler
	// Now is the clock, replaced in tests.
	Now func() time.Time
}

// Gate is the sign-in in front of the GUI.
type Gate struct {
	publicURL     string
	secure        bool
	sessionCookie string
	loginCookie   string
	provider      *oidc.Provider
	groups        []string
	app           http.Handler
	now           func() time.Time
	pages         *template.Template
	static        http.Handler

	mu       sync.Mutex
	sessions map[string]*session
	logins   map[string]*pending
}

type session struct {
	user, subject, csrf string
	created, seen       time.Time
	done                chan struct{}
	once                sync.Once
}

func (s *session) end() { s.once.Do(func() { close(s.done) }) }

type pending struct {
	login   oidc.Login
	created time.Time
}

// Scopes are what to ask the provider for: groups only if they're checked.
func Scopes(groups []string) []string {
	s := []string{"openid", "profile"}
	if len(groups) > 0 {
		s = append(s, "groups")
	}
	return s
}

// New makes the gate. The provider's RedirectURL must be PublicURL + CallbackPath.
func New(o Options) *Gate {
	g := &Gate{
		publicURL: strings.TrimSuffix(o.PublicURL, "/"),
		provider:  o.Provider,
		groups:    o.AllowedGroups,
		app:       o.App,
		now:       o.Now,
		pages:     template.Must(template.New("page").Parse(pageTemplate)),
		static:    http.StripPrefix("/auth", http.FileServerFS(webui.Auth())),
		sessions:  map[string]*session{},
		logins:    map[string]*pending{},
	}
	if g.now == nil {
		g.now = time.Now
	}
	// A __Host- cookie must be Secure, which a browser only keeps from https. The
	// simulator's plain http on 127.0.0.1 gets names without the prefix.
	g.secure = strings.HasPrefix(g.publicURL, "https://")
	g.sessionCookie, g.loginCookie = "tramline-session", "tramline-login"
	if g.secure {
		g.sessionCookie, g.loginCookie = "__Host-"+g.sessionCookie, "__Host-"+g.loginCookie
	}
	return g
}

// RedirectURL is the callback's address for a public URL.
func RedirectURL(publicURL string) string {
	return strings.TrimSuffix(publicURL, "/") + CallbackPath
}

// Run ends sessions and sign-ins that have run out, until ctx ends.
func (g *Gate) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			g.mu.Lock()
			for key, s := range g.sessions {
				s.end()
				delete(g.sessions, key)
			}
			g.mu.Unlock()
			return
		case <-t.C:
			g.sweep()
		}
	}
}

func (g *Gate) sweep() {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, s := range g.sessions {
		if g.expired(s, now) {
			s.end()
			delete(g.sessions, key)
		}
	}
	for key, p := range g.logins {
		if now.Sub(p.created) > loginLife {
			delete(g.logins, key)
		}
	}
}

func (g *Gate) expired(s *session, now time.Time) bool {
	return now.Sub(s.created) >= SessionLife || now.Sub(s.seen) >= IdleLife
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// key is what a cookie's value is kept under, so the map holds no usable IDs.
func key(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

type ctxKey struct{}

// Info is what the page is told about its session through /gui/info: who's signed in,
// where to sign out, and the CSRF token.
func Info(r *http.Request) map[string]any {
	s, ok := r.Context().Value(ctxKey{}).(*session)
	if !ok {
		return nil
	}
	return map[string]any{
		"mode":       "web",
		"user":       s.user,
		"csrf":       s.csrf,
		"sign_out":   LogoutPath,
		"signed_out": SignedOutPath,
		"sign_in":    LoginPath,
	}
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")

	if r.URL.Path == "/auth" || strings.HasPrefix(r.URL.Path, "/auth/") {
		g.serveAuth(w, r)
		return
	}
	// Following a link to the page from another site is fine. Anything else from one,
	// even a GET, isn't: the cookie is SameSite=Lax, so a top-level GET would carry it.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" && !isPageVisit(r) {
		writeError(w, http.StatusForbidden, "requests from other sites aren't allowed")
		return
	}
	unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead
	if unsafe && !g.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "requests from other sites aren't allowed")
		return
	}
	s := g.session(r)
	if s == nil {
		if r.Method == http.MethodGet && isPage(r) {
			http.Redirect(w, r, LoginPath, http.StatusSeeOther)
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not signed in, or the sign-in has run out", "sign_in": LoginPath})
		return
	}
	if unsafe {
		if !same(r.Header.Get(CSRFHeader), s.csrf) {
			writeError(w, http.StatusForbidden, "this request has no valid CSRF token: reload the page")
			return
		}
		log.Printf("web gui: %q: %s %s", s.user, r.Method, r.URL.Path)
	}
	// Signing out or the session running out ends the request, including a stream.
	ctx, cancel := context.WithDeadline(context.WithValue(r.Context(), ctxKey{}, s), s.created.Add(SessionLife))
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	g.app.ServeHTTP(w, r.WithContext(ctx))
}

func isPage(r *http.Request) bool { return r.URL.Path == "/" || r.URL.Path == "/index.html" }

// isPageVisit is a browser going to the page itself, as from a link or a bookmark.
func isPageVisit(r *http.Request) bool {
	return r.Method == http.MethodGet && isPage(r) && r.Header.Get("Sec-Fetch-Mode") == "navigate"
}

// sameOrigin requires Origin to be the public URL's. Browsers send it with every
// request but GET and HEAD.
func (g *Gate) sameOrigin(r *http.Request) bool {
	return r.Header.Get("Origin") == g.publicURL
}

// session is the request's live session, if any, which it marks as used.
func (g *Gate) session(r *http.Request) *session {
	c, err := r.Cookie(g.sessionCookie)
	if err != nil || len(c.Value) != 64 {
		return nil
	}
	now := g.now()
	k := key(c.Value)
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[k]
	if s == nil {
		return nil
	}
	if g.expired(s, now) {
		s.end()
		delete(g.sessions, k)
		return nil
	}
	s.seen = now
	return s
}

func (g *Gate) serveAuth(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == LoginPath && r.Method == http.MethodGet:
		g.handleLogin(w, r)
	case r.URL.Path == CallbackPath && r.Method == http.MethodGet:
		g.handleCallback(w, r)
	case r.URL.Path == LogoutPath && r.Method == http.MethodPost:
		g.handleLogout(w, r)
	case r.URL.Path == SignedOutPath && r.Method == http.MethodGet:
		g.page(w, http.StatusOK, "Signed out", "You've signed out of Tramline on this browser.", "Sign in again")
	case r.Method == http.MethodGet && (r.URL.Path == "/auth/auth.css" || r.URL.Path == "/auth/icon.svg"):
		g.static.ServeHTTP(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/auth/theme.css":
		http.ServeFileFS(w, r, webui.Shared(), "theme.css")
	default:
		http.NotFound(w, r)
	}
}

func (g *Gate) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   g.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

// handleLogin sends the browser to the provider, with a cookie that ties the sign-in to
// this browser, so another can't finish it.
func (g *Gate) handleLogin(w http.ResponseWriter, r *http.Request) {
	if g.session(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	l := oidc.NewLogin()
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	where, err := g.provider.AuthURL(ctx, l)
	if err != nil {
		log.Printf("web gui: can't start a sign-in: %v", err)
		g.page(w, http.StatusServiceUnavailable, "Can't sign in right now", "The sign-in provider can't be reached. Try again in a moment.", "Try again")
		return
	}
	id := random()
	g.mu.Lock()
	if len(g.logins) >= maxLogins {
		g.dropOldestLogin()
	}
	g.logins[key(id)] = &pending{login: l, created: g.now()}
	g.mu.Unlock()
	http.SetCookie(w, g.cookie(g.loginCookie, id, int(loginLife.Seconds())))
	http.Redirect(w, r, where, http.StatusSeeOther)
}

func (g *Gate) dropOldestLogin() {
	var oldest string
	var at time.Time
	for k, p := range g.logins {
		if oldest == "" || p.created.Before(at) {
			oldest, at = k, p.created
		}
	}
	delete(g.logins, oldest)
}

func (g *Gate) dropOldestSession() {
	var oldest string
	var at time.Time
	for k, s := range g.sessions {
		if oldest == "" || s.seen.Before(at) {
			oldest, at = k, s.seen
		}
	}
	if s := g.sessions[oldest]; s != nil {
		s.end()
	}
	delete(g.sessions, oldest)
}

// takeLogin finds and forgets this browser's sign-in, so a callback works only once.
func (g *Gate) takeLogin(r *http.Request) *pending {
	c, err := r.Cookie(g.loginCookie)
	if err != nil || len(c.Value) != 64 {
		return nil
	}
	k := key(c.Value)
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.logins[k]
	delete(g.logins, k)
	if p == nil || g.now().Sub(p.created) > loginLife {
		return nil
	}
	return p
}

func (g *Gate) handleCallback(w http.ResponseWriter, r *http.Request) {
	// The sign-in cookie is used up whatever happens.
	http.SetCookie(w, g.cookie(g.loginCookie, "", -1))
	fail := func(code int, why, tell string) {
		log.Printf("web gui: sign-in failed: %s", why)
		g.page(w, code, "Sign-in failed", tell, "Try again")
	}
	q := r.URL.Query()
	p := g.takeLogin(r)
	if p == nil {
		fail(http.StatusBadRequest, "no sign-in in progress in this browser, or it took too long", "This sign-in wasn't started here, or it took more than 10 minutes.")
		return
	}
	if e := q.Get("error"); e != "" {
		fail(http.StatusForbidden, fmt.Sprintf("the provider said %q %q", clip(e), clip(q.Get("error_description"))), "The sign-in provider didn't sign you in for Tramline.")
		return
	}
	if !same(q.Get("state"), p.login.State) {
		fail(http.StatusBadRequest, "the state doesn't match this browser's sign-in", "This sign-in wasn't started here.")
		return
	}
	code := q.Get("code")
	if code == "" {
		fail(http.StatusBadRequest, "the provider gave no code", "The sign-in provider gave nothing to sign in with.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	claims, err := g.provider.Exchange(ctx, code, p.login)
	if err != nil {
		fail(http.StatusBadGateway, err.Error(), "The sign-in couldn't be checked.")
		return
	}
	if len(g.groups) > 0 && !slices.ContainsFunc(claims.Groups, func(group string) bool { return slices.Contains(g.groups, group) }) {
		fail(http.StatusForbidden, fmt.Sprintf("%q (subject %q) isn't in any of the allowed groups", claims.User(), claims.Subject), "Your account isn't allowed to use Tramline.")
		return
	}
	id := random()
	now := g.now()
	s := &session{user: claims.User(), subject: claims.Subject, csrf: random(), created: now, seen: now, done: make(chan struct{})}
	g.mu.Lock()
	if len(g.sessions) >= maxSessions {
		g.dropOldestSession()
	}
	g.sessions[key(id)] = s
	g.mu.Unlock()
	log.Printf("web gui: signed in %q (subject %q)", s.user, s.subject)
	http.SetCookie(w, g.cookie(g.sessionCookie, id, int(SessionLife.Seconds())))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleLogout ends the session. It's a POST from the page, so it's checked like the
// GUI's other commands, and another site can't sign anyone out.
func (g *Gate) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !g.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "requests from other sites aren't allowed")
		return
	}
	c, err := r.Cookie(g.sessionCookie)
	if err == nil {
		k := key(c.Value)
		g.mu.Lock()
		s := g.sessions[k]
		if s != nil && !same(r.Header.Get(CSRFHeader), s.csrf) {
			g.mu.Unlock()
			writeError(w, http.StatusForbidden, "this request has no valid CSRF token: reload the page")
			return
		}
		if s != nil {
			s.end()
			delete(g.sessions, k)
		}
		g.mu.Unlock()
		if s != nil {
			log.Printf("web gui: signed out %q", s.user)
		}
	}
	http.SetCookie(w, g.cookie(g.sessionCookie, "", -1))
	writeJSON(w, http.StatusOK, map[string]string{"signed_out": SignedOutPath})
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

const pageTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Tramline: {{.Title}}</title>
<link rel="icon" href="/auth/icon.svg" type="image/svg+xml">
<link rel="stylesheet" href="/auth/theme.css">
<link rel="stylesheet" href="/auth/auth.css">
</head>
<body>
<main>
<h1>{{.Title}}</h1>
<p>{{.Text}}</p>
<a class="btn" href="` + LoginPath + `">{{.Link}}</a>
</main>
</body>
</html>
`

// page is a sign-in page. Nothing in it comes from the request.
func (g *Gate) page(w http.ResponseWriter, code int, title, text, link string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	g.pages.Execute(w, map[string]string{"Title": title, "Text": text, "Link": link})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
