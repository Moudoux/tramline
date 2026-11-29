package webgui_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"tramline/internal/gui"
	"tramline/internal/marlin"
	"tramline/internal/oidc"
	"tramline/internal/oidc/oidcfake"
	"tramline/internal/secure"
	"tramline/internal/server"
	"tramline/internal/webgui"
)

// A real server with the web GUI on its own listener, signed in through the fake
// provider, reaching the server's own handlers in its process.
type site struct {
	public  string
	apiAddr string
	browser *http.Client
	csrf    string
}

func startServer(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	if _, err := secure.Init(dir, net.IPv4(127, 0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := secure.ServerTLS(dir)
	if err != nil {
		t.Fatal(err)
	}
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	guiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	public := "http://" + guiLn.Addr().String()

	fake := &oidcfake.Provider{ClientID: "tramline", ClientSecret: "s3cret", RedirectURL: webgui.RedirectURL(public), Subject: "u1", Username: "alex"}
	idp := httptest.NewTLSServer(fake)
	t.Cleanup(idp.Close)
	fake.Issuer = idp.URL

	s := &server.Server{
		Version: "test",
		Printer: func() marlin.Status { return marlin.Status{Connected: true, Temps: &marlin.Temps{Bed: 21}} },
		DataDir: dir,
		Allowed: func(fp string) bool { return secure.Allowed(dir, fp) },
	}
	api := s.InProcessAPI()
	app := gui.NewApp(gui.AppOptions{
		Pi:      gui.Pi{API: api, Page: s.WebHandler(), Files: gui.HandlerFiles(api), Address: "print.example.lan"},
		Version: "test",
		TmpDir:  t.TempDir(),
		Info:    webgui.Info,
	})
	s.WebGUI = webgui.New(webgui.Options{
		PublicURL: public,
		Provider: &oidc.Provider{
			Issuer: idp.URL, ClientID: "tramline", RedirectURL: webgui.RedirectURL(public),
			Secret: func() (string, error) { return "s3cret", nil }, Scopes: webgui.Scopes(nil), HTTP: idp.Client(),
		},
		App: app,
	})
	s.WebGUIListener = guiLn
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, apiLn, tlsCfg) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	jar, _ := cookiejar.New(nil)
	browser := idp.Client()
	browser.Jar = jar
	out := &site{public: public, apiAddr: apiLn.Addr().String(), browser: browser}
	var info map[string]any
	if code := out.getJSON(t, "/gui/info", &info); code != http.StatusOK {
		t.Fatalf("signing in: %d", code)
	}
	out.csrf, _ = info["csrf"].(string)
	return out
}

func (s *site) getJSON(t *testing.T, path string, v any) int {
	t.Helper()
	resp, err := s.browser.Get(s.public + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = s.browser.Get(s.public + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(v)
	return resp.StatusCode
}

func (s *site) send(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, s.public+path, strings.NewReader(body))
	req.Header.Set("Origin", s.public)
	req.Header.Set(webgui.CSRFHeader, s.csrf)
	resp, err := s.browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestWebGUIReachesTheServerInProcess(t *testing.T) {
	s := startServer(t)
	var st server.StatusResponse
	if code := s.getJSON(t, "/v1/status", &st); code != http.StatusOK || st.Version != "test" || !st.Printer.Connected {
		t.Fatalf("status: %d %+v", code, st)
	}
	var page server.WebStatus
	if code := s.getJSON(t, "/pi/status", &page); code != http.StatusOK || page.Temps == nil || page.Temps.Bed != 21 {
		t.Fatalf("page status: %d %+v", code, page)
	}
	var info map[string]any
	s.getJSON(t, "/gui/info", &info)
	if info["user"] != "alex" || info["server"] != "print.example.lan" {
		t.Errorf("info: %v", info)
	}

	// An upload goes through the API's own checks and is kept.
	const body = "G28\nG1 X10 Y10\n"
	code, out := s.send(t, http.MethodPost, "/gui/upload?name=part.gcode", body)
	if code != http.StatusOK {
		t.Fatalf("upload: %d %s", code, out)
	}
	var rec server.FileRecord
	if code := s.getJSON(t, "/v1/files/part.gcode", &rec); code != http.StatusOK {
		t.Fatalf("the file: %d", code)
	}
	sum := sha256.Sum256([]byte(body))
	if rec.SHA256 != hex.EncodeToString(sum[:]) || rec.Size != int64(len(body)) {
		t.Errorf("record: %+v", rec)
	}
	code, out = s.send(t, http.MethodPost, "/gui/upload?name=part.gcode", body)
	if code != http.StatusOK || !strings.Contains(out, `"already":true`) {
		t.Errorf("same again: %d %s", code, out)
	}
	if code, _ := s.send(t, http.MethodPost, "/gui/upload?name=bad.stl", body); code != http.StatusBadRequest {
		t.Errorf("bad name: %d", code)
	}

	// Routes the GUI doesn't list aren't reachable, even signed in.
	for _, route := range []string{"PUT /v1/files/x.gcode", "PUT /v1/update", "POST /v1/status"} {
		method, path, _ := strings.Cut(route, " ")
		if code, _ := s.send(t, method, path, "G28\n"); code == http.StatusOK {
			t.Errorf("%s was reached", route)
		}
	}
}

func TestTheAPIPortIsUnchanged(t *testing.T) {
	s := startServer(t)
	// No client certificate: the API refuses, as ever.
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if resp, err := c.Get("https://" + s.apiAddr + "/v1/status"); err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("API with no certificate: %d", resp.StatusCode)
		}
	}
	// Plain HTTP there is still only the read-only page, with no GUI or sign-in.
	for _, path := range []string{"/gui/info", "/auth/login", "/v1/status", "/gui.js"} {
		resp, err := http.Get("http://" + s.apiAddr + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s on the API's port: %d", path, resp.StatusCode)
		}
	}
}
