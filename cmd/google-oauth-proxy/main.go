// Command google-oauth-proxy runs a standalone OpenAI-compatible chat completions
// proxy backed by Google OAuth (PKCE + DPoP) and the Interactions per-user-quota API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/oauth"
	"google-oauth-proxy/internal/openai"
	"google-oauth-proxy/internal/server"
	"google-oauth-proxy/web"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	listenAddr := flag.String("listen", envOr("GOOGLE_OAUTH_PROXY_LISTEN", "127.0.0.1:8080"), "HTTP listen address for the WebUI and OpenAI-compatible API")
	dataDirFlag := flag.String("data-dir", "", "data directory (default: OS config dir/google-oauth-proxy; env GOOGLE_OAUTH_PROXY_DATA_DIR)")
	webDir := flag.String("web-dir", "", "serve WebUI from a local directory instead of the embedded build (development)")
	versionFlag := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *versionFlag {
		fmt.Println(version)
		return
	}

	logger := log.New(os.Stderr, "", log.LstdFlags)
	dataDir := config.ResolveDataDir(*dataDirFlag)
	mgr, err := config.Open(dataDir)
	if err != nil {
		logger.Fatalf("failed to open config: %v", err)
	}

	store := oauth.NewStore(dataDir, oauth.Options{Logger: logger})
	cfg := mgr.Get()
	store.Configure(oauth.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Scope:        cfg.Scope,
		LoopbackPort: cfg.LoopbackPort,
		Proxy:        cfg.Proxy,
	})

	var webFS fs.FS
	if *webDir != "" {
		webFS = os.DirFS(*webDir)
	} else {
		sub, subErr := fs.Sub(web.Dist, "dist")
		if subErr != nil {
			logger.Fatalf("failed to prepare embedded WebUI: %v", subErr)
		}
		webFS = sub
	}

	openaiHandler := openai.NewHandler(mgr, store, openai.HandlerOptions{Logger: logger})
	srv := server.New(server.Deps{
		Cfg:     mgr,
		OAuth:   store,
		OpenAI:  openaiHandler,
		WebFS:   webFS,
		Logger:  logger,
		Version: version,
	})

	listener, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		logger.Fatalf("failed to listen on %s: %v", *listenAddr, err)
	}
	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.Printf("google-oauth-proxy %s listening on http://%s (data dir: %s)", version, listener.Addr().String(), dataDir)
	logger.Printf("WebUI: http://%s/  |  OpenAI base URL: http://%s/v1", listener.Addr().String(), listener.Addr().String())

	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.Serve(listener) }()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Printf("received signal %s, shutting down", sig)
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Printf("server error: %v", serveErr)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	store.Shutdown()
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
