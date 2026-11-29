package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tramline/internal/config"
	"tramline/internal/gui"
	"tramline/internal/oidc"
	"tramline/internal/oidc/oidcfake"
	"tramline/internal/server"
	"tramline/internal/webgui"
)

// setUpWebGUI makes the web GUI: gui's page and routes, calling the server's own handlers
// in this process, behind webgui's sign-in, on a listener of its own. Nothing here talks
// to the provider, so it being down doesn't stop the server starting.
func setUpWebGUI(ctx context.Context, s *server.Server, cfg *config.Config, simOIDC bool) error {
	w := cfg.WebGUI
	redirect := webgui.RedirectURL(w.PublicURL)
	if simOIDC {
		if err := startSimOIDC(ctx, w, redirect); err != nil {
			return err
		}
	}
	secret := oidc.SecretFile(w.OIDC.ClientSecretFile)
	// It's read again for each sign-in, so this only says early if it can't be.
	if _, err := secret(); err != nil {
		log.Printf("web gui: %v, so signing in won't work until it can be read", err)
	} else if info, err := os.Stat(w.OIDC.ClientSecretFile); err == nil && info.Mode().Perm()&0o004 != 0 {
		log.Printf("web gui: %s can be read by anyone on this machine, it should be mode 640 or tighter", w.OIDC.ClientSecretFile)
	}
	provider := &oidc.Provider{
		Issuer:      w.OIDC.Issuer,
		ClientID:    w.OIDC.ClientID,
		Secret:      secret,
		RedirectURL: redirect,
		Scopes:      webgui.Scopes(w.OIDC.AllowedGroups),
	}

	// Uploads are spooled here while they're hashed, which needs to be somewhere the
	// service may write: under ProtectSystem=strict, that's only the data folder.
	tmp := filepath.Join(cfg.DataDir, "web-gui-uploads")
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	public, err := url.Parse(w.PublicURL)
	if err != nil {
		return err
	}
	api := s.InProcessAPI()
	app := gui.NewApp(gui.AppOptions{
		Pi: gui.Pi{
			API:     api,
			Page:    s.WebHandler(),
			Files:   gui.HandlerFiles(api),
			Address: public.Host,
		},
		Version: version,
		TmpDir:  tmp,
		Info:    webgui.Info,
	})
	gate := webgui.New(webgui.Options{
		PublicURL:     w.PublicURL,
		Provider:      provider,
		AllowedGroups: w.OIDC.AllowedGroups,
		App:           app,
	})
	go gate.Run(ctx)
	go func() {
		check, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if _, err := provider.Metadata(check); err != nil {
			log.Printf("web gui: %v, tried again at the next sign-in", err)
		}
	}()

	var ln net.Listener
	if w.Listen != "" {
		if ln, err = net.Listen("tcp", w.Listen); err != nil {
			return fmt.Errorf("web gui: %w", err)
		}
		log.Printf("web gui on http://%s for %s, signing in with %s", w.Listen, w.PublicURL, w.OIDC.Issuer)
	} else {
		ln = server.ListenInterfaces(w.ListenInterfaces, w.Port, server.InterfaceIPs, server.DefaultInterfaceCheck)
		log.Printf("web gui on port %d of %s for %s, signing in with %s", w.Port, strings.Join(w.ListenInterfaces, ", "), w.PublicURL, w.OIDC.Issuer)
	}
	s.WebGUI, s.WebGUIListener = gate, ln
	return nil
}

// startSimOIDC runs the made-up provider at the config's issuer, for the simulator only.
// It signs in whoever asks, as "sim", in the allowed groups if there are any.
func startSimOIDC(ctx context.Context, w *config.WebGUI, redirect string) error {
	issuer, err := url.Parse(w.OIDC.Issuer)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(issuer.Hostname()); issuer.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return errors.New("--sim-oidc needs oidc.issuer to be http:// on 127.0.0.1")
	}
	secret, err := oidc.SecretFile(w.OIDC.ClientSecretFile)()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", issuer.Host)
	if err != nil {
		return fmt.Errorf("--sim-oidc: %w", err)
	}
	fake := &oidcfake.Provider{
		Issuer: w.OIDC.Issuer, ClientID: w.OIDC.ClientID, ClientSecret: secret, RedirectURL: redirect,
		Subject: "sim-user", Username: "sim", Groups: w.OIDC.AllowedGroups,
	}
	srv := &http.Server{Handler: fake, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })
	log.Printf("simulator: a made-up sign-in provider at %s signs anyone in as sim", w.OIDC.Issuer)
	return nil
}
