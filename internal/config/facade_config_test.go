package config

import (
	"strings"
	"testing"
)

func TestFacadeDefaults(t *testing.T) {
	cfg, err := LoadFacade("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:11434" {
		t.Errorf("listen default: got %q", cfg.Listen)
	}
	// The facade has no inbound auth, so defaults are not valid on their
	// own: a router and a key must be provided somewhere (file, env or
	// flags, which main merges before validating).
	if err := cfg.Validate(); err == nil {
		t.Error("expected validation error with no router_url and key configured")
	}
}

func TestFacadeTOMLOverridesDefaults(t *testing.T) {
	path := writeTOML(t, "facade.toml", `
listen = "127.0.0.1:11500"
router_url = "https://router.example.com"
api_key = "sk-mesh-toml"
[router]
tls_ca_file = "/etc/linguine/router-ca.pem"
[cors]
allowed_origins = ["http://localhost:3000"]
`)
	cfg, err := LoadFacade(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:11500" {
		t.Errorf("listen: got %q", cfg.Listen)
	}
	if cfg.RouterURL != "https://router.example.com" {
		t.Errorf("router_url: got %q", cfg.RouterURL)
	}
	if cfg.Router.TLSCAFile != "/etc/linguine/router-ca.pem" {
		t.Errorf("router.tls_ca_file: got %q", cfg.Router.TLSCAFile)
	}
	if len(cfg.CORS.AllowedOrigins) != 1 || cfg.CORS.AllowedOrigins[0] != "http://localhost:3000" {
		t.Errorf("cors.allowed_origins: got %v", cfg.CORS.AllowedOrigins)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("should validate: %v", err)
	}
}

func TestFacadeEnvOverridesTOML(t *testing.T) {
	path := writeTOML(t, "facade.toml", `
router_url = "https://toml.example.com"
api_key = "sk-mesh-toml"
`)
	t.Setenv("LINGUINE_FACADE_LISTEN", "127.0.0.1:11500")
	t.Setenv("LINGUINE_FACADE_ROUTER_URL", "https://env.example.com")
	t.Setenv("LINGUINE_FACADE_API_KEY", "sk-mesh-env")
	t.Setenv("LINGUINE_FACADE_CORS_ALLOWED_ORIGINS", "http://a.example,http://b.example")

	cfg, err := LoadFacade(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:11500" {
		t.Errorf("env listen should win: got %q", cfg.Listen)
	}
	if cfg.RouterURL != "https://env.example.com" {
		t.Errorf("env router_url should win: got %q", cfg.RouterURL)
	}
	if cfg.APIKey != "sk-mesh-env" {
		t.Errorf("env api_key should win: got %q", cfg.APIKey)
	}
	if len(cfg.CORS.AllowedOrigins) != 2 {
		t.Errorf("env cors origins: got %v", cfg.CORS.AllowedOrigins)
	}
}

func TestFacadeValidateRejectsBadSetup(t *testing.T) {
	cases := map[string]func(*FacadeConfig){
		"missing router_url":    func(c *FacadeConfig) { c.RouterURL = "" },
		"router_url no scheme":  func(c *FacadeConfig) { c.RouterURL = "router.example.com" },
		"router_url with path":  func(c *FacadeConfig) { c.RouterURL = "https://r.example.com/v1" },
		"router_url bad scheme": func(c *FacadeConfig) { c.RouterURL = "nng://r.example.com" },
		"no key":                func(c *FacadeConfig) { c.APIKey = "" },
		"both keys":             func(c *FacadeConfig) { c.APIKeyFile = "/tmp/k" },
	}
	for name, mutate := range cases {
		cfg := &FacadeConfig{
			Listen:    "127.0.0.1:11434",
			RouterURL: "https://router.example.com",
			APIKey:    "sk-mesh-ok",
		}
		mutate(cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestFacadeResolveAPIKeyFileTrims(t *testing.T) {
	path := writeKeyFile(t, "sk-mesh-from-file\n")
	cfg := &FacadeConfig{APIKeyFile: path}
	key, err := cfg.ResolveAPIKey()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if key != "sk-mesh-from-file" {
		t.Errorf("key: got %q, want the trimmed file contents", key)
	}
	if !strings.HasPrefix(key, "sk-mesh") {
		t.Errorf("sanity: unexpected key shape %q", key)
	}
}
