// Command linguine runs the central router or performs admin actions.
//
// Usage:
//
//	linguine [--config FILE] serve
//	linguine [--config FILE] admin create-key --name <label>
//	linguine [--config FILE] admin create-enrollment-token --node <label> [--ttl <duration>]
//	linguine [--config FILE] admin revoke-key --id <api-key-id>
//	linguine version
//
// Global flags (before the subcommand) are parsed by the top-level flag set.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	adminpkg "github.com/samgw/linguine/internal/admin"
	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/capability"
	"github.com/samgw/linguine/internal/config"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/router"
	"github.com/samgw/linguine/internal/store"
)

// version is stamped at build time via -ldflags "-X main.version=..." by CI
// (short SHA for main builds, tag name for v* releases); local builds report
// "dev".
var version = "dev"

func main() {
	fs := flag.NewFlagSet("linguine", flag.ExitOnError)
	configPath := fs.String("config", "", "path to TOML config file")
	_ = fs.Parse(os.Args[1:])
	args := fs.Args()

	if len(args) == 0 {
		exitOnErr(serve(*configPath))
		return
	}
	switch args[0] {
	case "serve":
		exitOnErr(serve(*configPath))
	case "admin":
		exitOnErr(admin(*configPath, args[1:]))
	case "version":
		printVersion(os.Stdout)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
		usage()
		os.Exit(2)
	}
}

// printVersion writes the build version as a single line.
func printVersion(w io.Writer) {
	fmt.Fprintln(w, version)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: linguine [--config FILE] <command> [flags]")
	fmt.Fprintln(os.Stderr, "commands:")
	fmt.Fprintln(os.Stderr, "  serve                          run the central router (default)")
	fmt.Fprintln(os.Stderr, "  admin create-key               create an ingress API key")
	fmt.Fprintln(os.Stderr, "  admin create-enrollment-token  create a worker enrollment token")
	fmt.Fprintln(os.Stderr, "  admin revoke-key               revoke an API key by id")
	fmt.Fprintln(os.Stderr, "  admin revoke-enrollment-token  revoke a worker enrollment token by id")
	fmt.Fprintf(os.Stderr, "  admin create-alias             alias a public model name to an advertised model")
	fmt.Fprintf(os.Stderr, "  admin remove-alias             remove a model alias")
	fmt.Fprintf(os.Stderr, "  admin list-aliases             list all model aliases")
	fmt.Fprintf(os.Stderr, "  admin create-profile           define a capability profile (requirements routing)")
	fmt.Fprintf(os.Stderr, "  admin remove-profile           remove a capability profile")
	fmt.Fprintf(os.Stderr, "  admin list-profiles            list all capability profiles")
	fmt.Fprintf(os.Stderr, "  version                        print the build version")
}

func exitOnErr(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func serve(configPath string) error {
	log.Printf("[linguine] version %s", version)
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	warnInsecureConfig(cfg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DB.Path)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	aliases, err := alias.NewRepo(st.DB())
	if err != nil {
		return fmt.Errorf("open alias repo: %w", err)
	}
	capabilities, err := capability.NewRepo(st.DB())
	if err != nil {
		return fmt.Errorf("open capability repo: %w", err)
	}

	signer, err := auth.LoadOrCreateSigner(cfg.Signer.KeyPath)
	if err != nil {
		return fmt.Errorf("load signer: %w", err)
	}

	auditRepo := audit.NewRepo(st.DB(), 256)
	defer auditRepo.Close()
	pruner := audit.NewPruner(st.DB(), time.Duration(cfg.Audit.RetentionDays)*24*time.Hour, cfg.Audit.PruneInterval.D())
	pruner.Start()
	defer pruner.Stop()

	nng, err := mesh.NewRouter()
	if err != nil {
		return fmt.Errorf("create mesh router: %w", err)
	}
	defer nng.Close()
	var nngTLS *tls.Config
	if strings.HasPrefix(cfg.NNG.Listen, "wss://") {
		nngTLS, err = buildMeshServerTLS(cfg.NNG.TLS)
		if err != nil {
			return fmt.Errorf("mesh tls: %w", err)
		}
	}
	if err := nng.Listen(cfg.NNG.Listen, nngTLS); err != nil {
		return fmt.Errorf("mesh listen: %w", err)
	}

	srv := router.New(router.Deps{
		NNG:                nng,
		Signer:             signer,
		Keys:               auth.NewAPIKeyRepo(st.DB()),
		Enrollments:        auth.NewEnrollmentRepo(st.DB(), signer),
		Audit:              auditRepo,
		DB:                 st.DB(),
		Aliases:            aliases,
		Capabilities:       capabilities,
		HTTPListen:         cfg.HTTP.Listen,
		TLS:                cfg.HTTP.TLS,
		CORSAllowedOrigins: cfg.HTTP.CORSAllowedOrigins,
		Scheduling:         &cfg.Scheduling,
	})
	ln, err := srv.Start(ctx)
	if err != nil {
		return fmt.Errorf("start router: %w", err)
	}
	log.Printf("[linguine] router HTTP on %s, mesh on %s", ln.Addr(), cfg.NNG.Listen)

	secret, err := adminpkg.LoadOrCreateSessionSecret(cfg.Admin.SessionSecretPath)
	if err != nil {
		return fmt.Errorf("load admin session secret: %w", err)
	}
	adminSrv := adminpkg.New(adminpkg.Deps{
		Keys:          auth.NewAPIKeyRepo(st.DB()),
		Enrollments:   auth.NewEnrollmentRepo(st.DB(), signer),
		Audit:         auditRepo,
		Aliases:       aliases,
		Metrics:       srv.MetricsText,
		Nodes:         srv.NodesSnapshot,
		Claims:        srv.ClaimsSnapshot,
		Listen:        cfg.Admin.Listen,
		SessionSecret: secret,
		TrustProxy:    cfg.Admin.TrustProxy,
	})
	adminLn, err := adminSrv.Start()
	if err != nil {
		return fmt.Errorf("start admin: %w", err)
	}
	log.Printf("[linguine] admin HTTP on %s", adminLn.Addr())

	<-ctx.Done()
	log.Printf("[linguine] shutting down...")
	return srv.Shutdown()
}

func admin(configPath string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("admin requires a subcommand: create-key | create-enrollment-token | revoke-key | revoke-enrollment-token | create-alias | remove-alias | list-aliases | create-profile | remove-profile | list-profiles")
	}
	switch args[0] {
	case "create-key":
		return adminCreateKey(configPath, args[1:])
	case "create-enrollment-token":
		return adminCreateEnrollment(configPath, args[1:])
	case "revoke-key":
		return adminRevokeKey(configPath, args[1:])
	case "revoke-enrollment-token":
		return adminRevokeEnrollment(configPath, args[1:])
	case "create-alias":
		return adminCreateAlias(configPath, args[1:])
	case "remove-alias":
		return adminRemoveAlias(configPath, args[1:])
	case "list-aliases":
		return adminListAliases(configPath)
	case "create-profile":
		return adminCreateProfile(configPath, args[1:])
	case "remove-profile":
		return adminRemoveProfile(configPath, args[1:])
	case "list-profiles":
		return adminListProfiles(configPath)
	default:
		return fmt.Errorf("unknown admin command %q", args[0])
	}
}

// openAliasRepo opens the store and the alias repo over it.
func openAliasRepo(configPath string) (*store.Store, *alias.Repo, error) {
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(context.Background(), cfg.DB.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	repo, err := alias.NewRepo(st.DB())
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return st, repo, nil
}

func adminCreateAlias(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin create-alias", flag.ExitOnError)
	aliasName := fs.String("alias", "", "public model name clients call (letters, digits, dots, underscores, dashes)")
	model := fs.String("model", "", "the advertised model name the alias resolves to (e.g. the engine-reported path)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *aliasName == "" || *model == "" {
		return fmt.Errorf("--alias and --model are required")
	}
	st, repo, err := openAliasRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := repo.Create(context.Background(), *aliasName, *model); err != nil {
		return err
	}
	fmt.Printf("Alias created: %s -> %s\n", *aliasName, *model)
	return nil
}

func adminRemoveAlias(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin remove-alias", flag.ExitOnError)
	aliasName := fs.String("alias", "", "the alias to remove")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *aliasName == "" {
		return fmt.Errorf("--alias is required")
	}
	st, repo, err := openAliasRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := repo.Remove(context.Background(), *aliasName); err != nil {
		return err
	}
	fmt.Printf("Alias %s removed.\n", *aliasName)
	return nil
}

// openCapabilityRepo opens the store and the profile registry over it.
func openCapabilityRepo(configPath string) (*store.Store, *capability.Repo, error) {
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(context.Background(), cfg.DB.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	repo, err := capability.NewRepo(st.DB())
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return st, repo, nil
}

func adminCreateProfile(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin create-profile", flag.ExitOnError)
	name := fs.String("profile", "", "profile name clients reference via requirements.profile")
	models := fs.String("models", "", "comma-separated candidate models in preference order (ties prefer the earlier)")
	capabilities := fs.String("capabilities", "", "JSON object of capability flags flag-shaped requirements match against (e.g. '{\"coding\": true, \"vision\": false}')")
	constraints := fs.String("constraints", "{}", "JSON object reserved for candidate-side filtering (e.g. min_context)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *models == "" {
		return fmt.Errorf("--profile and --models are required")
	}
	var cand []string
	for _, m := range strings.Split(*models, ",") {
		if m = strings.TrimSpace(m); m != "" {
			cand = append(cand, m)
		}
	}
	var caps map[string]any
	if err := json.Unmarshal([]byte(*capabilities), &caps); err != nil {
		return fmt.Errorf("--capabilities must be a JSON object: %w", err)
	}
	var cons map[string]any
	if err := json.Unmarshal([]byte(*constraints), &cons); err != nil {
		return fmt.Errorf("--constraints must be a JSON object: %w", err)
	}
	st, repo, err := openCapabilityRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := repo.Create(context.Background(), capability.Profile{
		Name: *name, Candidates: cand, Capabilities: caps, Constraints: cons,
	}); err != nil {
		return err
	}
	fmt.Printf("Profile created: %s -> [%s]\n", *name, strings.Join(cand, ", "))
	return nil
}

func adminRemoveProfile(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin remove-profile", flag.ExitOnError)
	name := fs.String("profile", "", "the profile to remove")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--profile is required")
	}
	st, repo, err := openCapabilityRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := repo.Remove(context.Background(), *name); err != nil {
		return err
	}
	fmt.Printf("Profile %s removed.\n", *name)
	return nil
}

func adminListProfiles(configPath string) error {
	st, repo, err := openCapabilityRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	profiles, err := repo.List(context.Background())
	if err != nil {
		return err
	}
	if len(profiles) == 0 {
		fmt.Println("No capability profiles defined.")
		return nil
	}
	for _, p := range profiles {
		caps, _ := json.Marshal(p.Capabilities)
		fmt.Printf("%s -> [%s] capabilities: %s\n", p.Name, strings.Join(p.Candidates, ", "), caps)
	}
	return nil
}

func adminListAliases(configPath string) error {
	st, repo, err := openAliasRepo(configPath)
	if err != nil {
		return err
	}
	defer st.Close()
	entries, err := repo.List(context.Background())
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("No model aliases defined.")
		return nil
	}
	for _, e := range entries {
		fmt.Printf("%s -> %s\n", e.Alias, e.Model)
	}
	return nil
}

func adminCreateKey(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin create-key", flag.ExitOnError)
	name := fs.String("name", "", "human-readable label for the API key")
	role := fs.String("role", "client", "key role: client or admin")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--name is required")
	}
	switch *role {
	case "client", "admin":
	default:
		return fmt.Errorf("--role must be client or admin, got %q", *role)
	}
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DB.Path)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	raw := auth.GenerateAPIKey()
	// The role is part of the INSERT: a crash can never leave an admin-key
	// request behind as a silently weaker client key.
	ak, err := auth.NewAPIKeyRepo(st.DB()).Create(ctx, *name, raw, *role)
	if err != nil {
		return fmt.Errorf("create api key: %w", err)
	}
	fmt.Printf("API key (shown once — store it securely):\n  %s\nid:    %s\nname:  %s\nrole:  %s\n", raw, ak.ID, ak.Name, ak.Role)
	return nil
}

func adminCreateEnrollment(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin create-enrollment-token", flag.ExitOnError)
	node := fs.String("node", "", "expected hostname/label for the worker")
	ttl := fs.Duration("ttl", 0, "token lifetime (0 = no expiry)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *node == "" {
		return fmt.Errorf("--node is required")
	}
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DB.Path)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	signer, err := auth.LoadOrCreateSigner(cfg.Signer.KeyPath)
	if err != nil {
		return fmt.Errorf("load signer: %w", err)
	}
	et, token, err := auth.NewEnrollmentRepo(st.DB(), signer).Create(ctx, *node, *ttl)
	if err != nil {
		return fmt.Errorf("create enrollment token: %w", err)
	}
	fmt.Printf("Enrollment token (shown once — pass it to the worker):\n  %s\nid:    %s\nnode:  %s\n", token, et.ID, et.NodeName)
	return nil
}

func adminRevokeKey(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin revoke-key", flag.ExitOnError)
	id := fs.String("id", "", "id of the API key to revoke (from create-key output)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" {
		return fmt.Errorf("--id is required")
	}
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DB.Path)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := auth.NewAPIKeyRepo(st.DB()).Revoke(ctx, *id); err != nil {
		return err
	}
	fmt.Printf("API key %s revoked. Existing /v1 calls with it now fail; admin sessions die on next dashboard request.\n", *id)
	return nil
}

func adminRevokeEnrollment(configPath string, args []string) error {
	fs := flag.NewFlagSet("admin revoke-enrollment-token", flag.ExitOnError)
	id := fs.String("id", "", "id of the enrollment token to revoke (from create-enrollment-token output)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" {
		return fmt.Errorf("--id is required")
	}
	cfg, err := config.LoadRouter(configPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DB.Path)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	// Revocation is a store-only operation, so the repo needs no signer.
	if err := auth.NewEnrollmentRepo(st.DB(), nil).Revoke(ctx, *id); err != nil {
		return err
	}
	fmt.Printf("Enrollment token %s revoked. A connected worker is dropped on its next heartbeat.\n", *id)
	return nil
}

// buildMeshServerTLS builds the in-process TLS config for a wss:// mesh
// listener. Configured cert/key files are loaded if present; otherwise a
// self-signed certificate is generated and persisted, and its fingerprint is
// logged for workers to pin in router.tls_fingerprint.
func buildMeshServerTLS(t config.TLSFiles) (*tls.Config, error) {
	certFile, keyFile := t.CertFile, t.KeyFile
	if certFile == "" {
		certFile = "linguine-mesh-cert.pem"
	}
	if keyFile == "" {
		keyFile = "linguine-mesh-key.pem"
	}
	cert, fp, generated, err := mesh.LoadOrCreateSelfSignedCert(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if generated {
		log.Printf("[linguine] generated self-signed mesh cert at %s/%s; fingerprint %s — pin this in each worker's router.tls_fingerprint", certFile, keyFile, fp)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// warnInsecureConfig logs warnings for deployment configurations that expose
// credentials or the admin plane in cleartext. It does not stop the serve.
func warnInsecureConfig(cfg *config.RouterConfig) {
	if !cfg.HTTP.TLS.Enabled && !isLoopbackHostPort(cfg.HTTP.Listen) {
		log.Printf("[linguine] WARNING: http.listen %s is non-loopback with TLS disabled; client API keys travel in cleartext. Enable http.tls or front /v1 with a TLS-terminating reverse proxy.", cfg.HTTP.Listen)
	}
	if !isLoopbackHostPort(cfg.Admin.Listen) {
		log.Printf("[linguine] WARNING: admin.listen %s is non-loopback; the admin dashboard is plaintext HTTP with no TLS of its own. Bind loopback and front with a reverse proxy.", cfg.Admin.Listen)
	}
	if isPlaintextMeshNonLoopback(cfg.NNG.Listen) {
		log.Printf("[linguine] WARNING: nng.listen %s is a non-loopback plaintext ws:// mesh; traffic is unencrypted. Use wss:// or front /mesh with a TLS reverse proxy.", cfg.NNG.Listen)
	}
}

// isLoopbackHostPort reports whether a "host:port" address binds only the
// loopback interface. An empty host (":port") binds all interfaces and is
// therefore treated as non-loopback.
func isLoopbackHostPort(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// isPlaintextMeshNonLoopback reports whether a mesh listen address is a
// plaintext ws:// bound to a non-loopback interface.
func isPlaintextMeshNonLoopback(addr string) bool {
	if !strings.HasPrefix(addr, "ws://") {
		return false
	}
	u, err := url.Parse(addr)
	if err != nil {
		return false
	}
	return !isLoopbackHostPort(u.Host)
}
