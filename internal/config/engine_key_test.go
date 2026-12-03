package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeKeyFile stages an upstream key file, as an operator would manage one
// out of band.
func writeKeyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "engine.key")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return path
}

func TestResolveAPIKeyInline(t *testing.T) {
	e := WorkerEngineConfig{Name: "llama", APIKey: "sk-engine-secret"}
	key, err := e.ResolveAPIKey()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if key != "sk-engine-secret" {
		t.Errorf("key: got %q want %q", key, "sk-engine-secret")
	}
}

func TestResolveAPIKeyFileTrimsWhitespace(t *testing.T) {
	path := writeKeyFile(t, "sk-from-file\n")
	e := WorkerEngineConfig{Name: "llama", APIKeyFile: path}
	key, err := e.ResolveAPIKey()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if key != "sk-from-file" {
		t.Errorf("key: got %q, want the trimmed file contents", key)
	}
}

func TestResolveAPIKeyNone(t *testing.T) {
	e := WorkerEngineConfig{Name: "ollama"}
	key, err := e.ResolveAPIKey()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if key != "" {
		t.Errorf("key: got %q, want an empty key (no Authorization header)", key)
	}
}

func TestResolveAPIKeyFileErrors(t *testing.T) {
	// A missing file is an error: a typo'd path must fail at startup, not
	// on the first request.
	e := WorkerEngineConfig{Name: "llama", APIKeyFile: filepath.Join(t.TempDir(), "missing.key")}
	if _, err := e.ResolveAPIKey(); err == nil {
		t.Error("missing key file should error")
	}
	// So is an empty (or whitespace-only) one.
	empty := writeKeyFile(t, "  \n")
	e2 := WorkerEngineConfig{Name: "llama", APIKeyFile: empty}
	if _, err := e2.ResolveAPIKey(); err == nil {
		t.Error("empty key file should error")
	}
}

func TestResolveAPIKeyBothSetIsMutuallyExclusive(t *testing.T) {
	path := writeKeyFile(t, "sk-from-file\n")
	e := WorkerEngineConfig{Name: "llama", APIKey: "sk-inline", APIKeyFile: path}
	if _, err := e.ResolveAPIKey(); err == nil {
		t.Error("api_key and api_key_file together should error")
	}
	// The same rule is enforced at load time through the effective engine
	// set, which covers the [[engines]] list and the [engine] shorthand.
	cfg := &WorkerConfig{
		NodeID:          "n",
		EnrollmentToken: "t",
		Router:          WorkerRouterConfig{NNGAddr: "wss://r/mesh"},
		Engines:         []WorkerEngineConfig{{Name: "llama", URL: "http://x", APIKey: "a", APIKeyFile: path}},
	}
	if _, err := cfg.EffectiveEngines(); err == nil {
		t.Error("EffectiveEngines should reject api_key + api_key_file")
	}
}

func TestEffectiveResourcesRejectsEngineKeyCollision(t *testing.T) {
	path := writeKeyFile(t, "sk-from-file\n")
	cfg := &WorkerConfig{
		NodeID:          "n",
		EnrollmentToken: "t",
		Router:          WorkerRouterConfig{NNGAddr: "wss://r/mesh"},
		Resources: []WorkerResourceConfig{{
			Name:   "whisper",
			Driver: ResourceDriverUnmanaged,
			Engines: []WorkerEngineConfig{
				{Name: "whisper", URL: "http://x", APIKey: "a", APIKeyFile: path},
			},
		}},
	}
	if _, err := cfg.EffectiveResources(); err == nil {
		t.Error("EffectiveResources should reject api_key + api_key_file on a resource engine")
	}
}
