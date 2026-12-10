// Command linguine-facade runs a local client-side endpoint for a linguine
// fleet: one listener that speaks Ollama's native API and the OpenAI /v1
// API, forwarding to the router with a client key attached. Tools
// hard-wired to either dialect point at localhost and reach the fleet.
//
// Usage:
//
//	linguine-facade [-config FILE] [-listen ADDR] [-router URL]
//	                [-api-key KEY | -api-key-file FILE] [-version]
//
// Precedence is flags > environment > config file > defaults.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/samgw/linguine/internal/config"
	"github.com/samgw/linguine/internal/facade"
)

// version is stamped at build time via -ldflags "-X main.version=..." by CI
// (short SHA for main builds, tag name for v* releases); local builds report
// "dev".
var version = "dev"

func main() {
	fs := flag.NewFlagSet("linguine-facade", flag.ExitOnError)
	configPath := fs.String("config", "", "path to TOML config file")
	listen := fs.String("listen", "", "listen address (default 127.0.0.1:11434)")
	routerURL := fs.String("router", "", "router base URL, e.g. https://router.example.com")
	apiKey := fs.String("api-key", "", "client API key presented to the router (sk-mesh-…)")
	apiKeyFile := fs.String("api-key-file", "", "file holding the client API key (trimmed)")
	showVersion := fs.Bool("version", false, "print the build version and exit")
	_ = fs.Parse(os.Args[1:])
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := config.LoadFacade(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	// Flags override the loaded (file + env) values; validation happens
	// after the merge, so a flag-only deployment is valid.
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *routerURL != "" {
		cfg.RouterURL = *routerURL
	}
	if *apiKey != "" {
		cfg.APIKey = *apiKey
	}
	if *apiKeyFile != "" {
		cfg.APIKeyFile = *apiKeyFile
	}
	if err := cfg.Validate(); err != nil {
		log.Fatalf("validate config: %v", err)
	}
	key, err := cfg.ResolveAPIKey()
	if err != nil {
		log.Fatalf("resolve api key: %v", err)
	}
	srv, err := facade.New(facade.Deps{
		Version:     version,
		RouterURL:   cfg.RouterURL,
		APIKey:      key,
		TLSCAFile:   cfg.Router.TLSCAFile,
		CORSOrigins: cfg.CORS.AllowedOrigins,
	})
	if err != nil {
		log.Fatalf("create facade: %v", err)
	}
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Printf("[facade] shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("[facade] version %s listening on %s, forwarding to %s", version, cfg.Listen, cfg.RouterURL)
	if !isLoopbackListen(cfg.Listen) {
		log.Printf("[facade] WARNING: the facade has no inbound authentication (it forwards a held key); "+
			"binding beyond loopback exposes it to anything that can reach %s", cfg.Listen)
	}
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[facade] server failed: %v", err)
	}
}

// isLoopbackListen reports whether a listen address binds only to a
// loopback interface. An empty host means all interfaces — not loopback.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return host == "localhost"
}
