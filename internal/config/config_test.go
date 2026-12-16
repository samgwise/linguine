package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeTOML(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	return path
}

func TestRouterDefaults(t *testing.T) {
	cfg, err := LoadRouter("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTP.Listen != "0.0.0.0:8443" {
		t.Errorf("http.listen default: got %q", cfg.HTTP.Listen)
	}
	if cfg.HTTP.TLS.Enabled {
		t.Error("http.tls.enabled default should be false")
	}
	if cfg.DB.Path != "linguine.db" {
		t.Errorf("db.path default: got %q", cfg.DB.Path)
	}
	if cfg.NNG.Listen != "ws://127.0.0.1:9000/mesh" {
		t.Errorf("nng.listen default: got %q", cfg.NNG.Listen)
	}
}

func TestRouterTOMLOverridesDefaults(t *testing.T) {
	path := writeTOML(t, "router.toml", `
http.listen = "127.0.0.1:9000"
http.tls.enabled = true
http.tls.cert_file = "/etc/cert.pem"
http.tls.key_file = "/etc/key.pem"
db.path = "/var/linguine.db"
nng.listen = "wss://0.0.0.0:9000/mesh"
nng.tls.cert_file = "/etc/nng-cert.pem"
nng.tls.key_file = "/etc/nng-key.pem"
`)
	cfg, err := LoadRouter(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTP.Listen != "127.0.0.1:9000" {
		t.Errorf("http.listen: got %q", cfg.HTTP.Listen)
	}
	if !cfg.HTTP.TLS.Enabled {
		t.Error("http.tls.enabled should be true")
	}
	if cfg.DB.Path != "/var/linguine.db" {
		t.Errorf("db.path: got %q", cfg.DB.Path)
	}
	if cfg.NNG.Listen != "wss://0.0.0.0:9000/mesh" {
		t.Errorf("nng.listen: got %q", cfg.NNG.Listen)
	}
	// Defaults not overridden must survive the unmarshal merge.
	if cfg.Signer.KeyPath != "linguine-signer.key" {
		t.Errorf("signer.key_path default lost: got %q", cfg.Signer.KeyPath)
	}
}

func TestRouterEnvOverridesTOML(t *testing.T) {
	path := writeTOML(t, "router.toml", `http.listen = "127.0.0.1:9000"`)
	t.Setenv("LINGUINE_ROUTER_HTTP_LISTEN", "0.0.0.0:7000")
	t.Setenv("LINGUINE_ROUTER_DB_PATH", "/env/linguine.db")

	cfg, err := LoadRouter(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTP.Listen != "0.0.0.0:7000" {
		t.Errorf("env http.listen should win: got %q", cfg.HTTP.Listen)
	}
	if cfg.DB.Path != "/env/linguine.db" {
		t.Errorf("env db.path should win: got %q", cfg.DB.Path)
	}
}

func TestRouterEnvBool(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_HTTP_TLS_ENABLED", "true")
	t.Setenv("LINGUINE_ROUTER_HTTP_TLS_CERT", "/c.pem")
	t.Setenv("LINGUINE_ROUTER_HTTP_TLS_KEY", "/k.pem")
	cfg, err := LoadRouter("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.HTTP.TLS.Enabled {
		t.Error("env should enable http.tls")
	}
}

func TestRouterValidateTLSRequiresCerts(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_HTTP_TLS_ENABLED", "true")
	// No cert/key set.
	if _, err := LoadRouter(""); err == nil {
		t.Error("expected validation error when TLS enabled without cert/key")
	}
}

func TestRouterValidateNNGWSSRequiresBothCertAndKey(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_NNG_LISTEN", "wss://0.0.0.0:9000/mesh")
	t.Setenv("LINGUINE_ROUTER_NNG_TLS_CERT", "/etc/nng-cert.pem")
	// key not set: wss:// with a cert but no key is a misconfiguration.
	if _, err := LoadRouter(""); err == nil {
		t.Error("expected validation error when nng wss:// has cert but no key")
	}
}

func TestRouterValidateNNGWSSAcceptsNoCerts(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_NNG_LISTEN", "wss://0.0.0.0:9000/mesh")
	// Neither cert nor key: valid — the router auto-generates a self-signed cert.
	if _, err := LoadRouter(""); err != nil {
		t.Errorf("wss:// with no cert/key should validate (auto-gen): %v", err)
	}
}

func TestRouterRejectsNonWSMeshScheme(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_NNG_LISTEN", "tls+tcp://0.0.0.0:9000")
	if _, err := LoadRouter(""); err == nil {
		t.Error("expected validation error for a non-ws/wss mesh scheme")
	}
}

func TestWorkerWarmResourceConfig(t *testing.T) {
	path := writeTOML(t, "worker.toml", `
node_id = "n"
enrollment_token = "t"
router.nng_addr = "ws://r:9000/mesh"
[[resources]]
name = "standby"
warm = true
[[resources.engines]]
url = "http://e:8080/v1/chat/completions"
serves = ["m"]
`)
	cfg, err := LoadWorker(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	res, err := cfg.EffectiveResources()
	if err != nil {
		t.Fatalf("resources: %v", err)
	}
	if len(res) != 1 || !res[0].Warm {
		t.Errorf("warm flag: got %+v", res)
	}
}

func TestRouterSchedulingConfig(t *testing.T) {
	// Defaults: a conservative assumed throughput and a modest VRAM term.
	cfg, err := LoadRouter("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Scheduling.DefaultTPS != 35.0 {
		t.Errorf("default_tps default: got %v want 35", cfg.Scheduling.DefaultTPS)
	}
	if cfg.Scheduling.VRAMPenalty != Duration(2*time.Second) {
		t.Errorf("vram_penalty default: got %v want 2s", cfg.Scheduling.VRAMPenalty)
	}
	// TOML overrides, and the env beats TOML.
	path := writeTOML(t, "router.toml", `
scheduling.default_tps = 80.5
scheduling.vram_penalty = "5s"
`)
	cfg, err = LoadRouter(path)
	if err != nil {
		t.Fatalf("load toml: %v", err)
	}
	if cfg.Scheduling.DefaultTPS != 80.5 || cfg.Scheduling.VRAMPenalty != Duration(5*time.Second) {
		t.Errorf("toml scheduling overrides: got tps=%v vram=%v", cfg.Scheduling.DefaultTPS, cfg.Scheduling.VRAMPenalty)
	}
	t.Setenv("LINGUINE_ROUTER_SCHEDULING_DEFAULT_TPS", "50")
	t.Setenv("LINGUINE_ROUTER_SCHEDULING_VRAM_PENALTY", "1s")
	cfg, err = LoadRouter(path)
	if err != nil {
		t.Fatalf("load env: %v", err)
	}
	if cfg.Scheduling.DefaultTPS != 50 || cfg.Scheduling.VRAMPenalty != Duration(time.Second) {
		t.Errorf("env scheduling should win: got tps=%v vram=%v", cfg.Scheduling.DefaultTPS, cfg.Scheduling.VRAMPenalty)
	}
}

func TestRouterSchedulingRejectsNegatives(t *testing.T) {
	// Negative assumptions are misconfigurations, not fast lanes.
	neg := writeTOML(t, "router.toml", `scheduling.default_tps = -1`)
	if _, err := LoadRouter(neg); err == nil {
		t.Error("expected validation error for a negative default_tps")
	}
	neg = writeTOML(t, "router.toml", `scheduling.vram_penalty = "-1s"`)
	if _, err := LoadRouter(neg); err == nil {
		t.Error("expected validation error for a negative vram_penalty")
	}
}

func TestRouterAuditDefaults(t *testing.T) {
	cfg, err := LoadRouter("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Audit.RetentionDays != 30 {
		t.Errorf("audit.retention_days default: got %d want 30", cfg.Audit.RetentionDays)
	}
	if cfg.Audit.PruneInterval != Duration(time.Hour) {
		t.Errorf("audit.prune_interval default: got %v want 1h", cfg.Audit.PruneInterval.D())
	}
}

func TestRouterAuditTOMLOverrides(t *testing.T) {
	path := writeTOML(t, "router.toml", `
audit.retention_days = 7
audit.prune_interval = "15m"
`)
	cfg, err := LoadRouter(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Audit.RetentionDays != 7 {
		t.Errorf("audit.retention_days: got %d want 7", cfg.Audit.RetentionDays)
	}
	if cfg.Audit.PruneInterval != Duration(15*time.Minute) {
		t.Errorf("audit.prune_interval: got %v want 15m", cfg.Audit.PruneInterval.D())
	}
}

func TestRouterAuditEnvOverrides(t *testing.T) {
	t.Setenv("LINGUINE_ROUTER_AUDIT_RETENTION_DAYS", "3")
	t.Setenv("LINGUINE_ROUTER_AUDIT_PRUNE_INTERVAL", "10m")
	cfg, err := LoadRouter("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Audit.RetentionDays != 3 {
		t.Errorf("env audit.retention_days should win: got %d", cfg.Audit.RetentionDays)
	}
	if cfg.Audit.PruneInterval != Duration(10*time.Minute) {
		t.Errorf("env audit.prune_interval should win: got %v", cfg.Audit.PruneInterval.D())
	}
}

func TestRouterAuditRejectsNegativeRetention(t *testing.T) {
	path := writeTOML(t, "router.toml", `audit.retention_days = -1`)
	if _, err := LoadRouter(path); err == nil {
		t.Error("expected validation error for a negative audit.retention_days")
	}
}

func TestWorkerDefaults(t *testing.T) {
	t.Setenv("LINGUINE_WORKER_NODE_ID", "node-1")
	t.Setenv("LINGUINE_WORKER_ENROLLMENT_TOKEN", "tok")
	t.Setenv("LINGUINE_WORKER_ENGINE_URL", "http://env:8080/v1/chat/completions")
	cfg, err := LoadWorker("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Router.NNGAddr != "wss://127.0.0.1:9000/mesh" {
		t.Errorf("router.nng_addr default: got %q", cfg.Router.NNGAddr)
	}
	if cfg.Engine.URL != "http://env:8080/v1/chat/completions" {
		t.Errorf("engine.url from env: got %q", cfg.Engine.URL)
	}
}

func TestWorkerLoadFailsWithoutEngine(t *testing.T) {
	// No engine shorthand or [[engines]] list: loading must fail even with
	// the identity fields present.
	t.Setenv("LINGUINE_WORKER_NODE_ID", "node-1")
	t.Setenv("LINGUINE_WORKER_ENROLLMENT_TOKEN", "tok")
	if _, err := LoadWorker(""); err == nil {
		t.Error("expected validation error when no engine is configured")
	}
}

func TestWorkerValidateRequiresFields(t *testing.T) {
	// No node_id set.
	if _, err := LoadWorker(""); err == nil {
		t.Error("expected validation error when worker node_id missing")
	}
}

func TestWorkerProxyAndFingerprintEnv(t *testing.T) {
	t.Setenv("LINGUINE_WORKER_NODE_ID", "node-1")
	t.Setenv("LINGUINE_WORKER_ENROLLMENT_TOKEN", "tok")
	t.Setenv("LINGUINE_WORKER_ENGINE_URL", "http://env:8080/v1/chat/completions")
	t.Setenv("LINGUINE_WORKER_ROUTER_HTTP_PROXY", "http://corp-proxy:3128")
	t.Setenv("LINGUINE_WORKER_ROUTER_TLS_FINGERPRINT", "sha256/abc=")
	cfg, err := LoadWorker("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Router.HTTPProxy != "http://corp-proxy:3128" {
		t.Errorf("http_proxy: got %q", cfg.Router.HTTPProxy)
	}
	if cfg.Router.TLSFingerprint != "sha256/abc=" {
		t.Errorf("tls_fingerprint: got %q", cfg.Router.TLSFingerprint)
	}
}

func TestWorkerRejectsBadProxyURL(t *testing.T) {
	t.Setenv("LINGUINE_WORKER_NODE_ID", "node-1")
	t.Setenv("LINGUINE_WORKER_ENROLLMENT_TOKEN", "tok")
	t.Setenv("LINGUINE_WORKER_ROUTER_HTTP_PROXY", "http://corp proxy:3128") // space in host is invalid
	if _, err := LoadWorker(""); err == nil {
		t.Error("expected validation error for an unparseable http_proxy")
	}
}

func TestWorkerEnvOverrides(t *testing.T) {
	path := writeTOML(t, "worker.toml", `
node_id = "from-file"
enrollment_token = "from-file-token"
router.nng_addr = "wss://file:9000/mesh"
engine.url = "http://file:8080/v1/chat/completions"
`)
	t.Setenv("LINGUINE_WORKER_NODE_ID", "from-env")
	t.Setenv("LINGUINE_WORKER_ENGINE_URL", "http://env:9000/v1/chat/completions")

	cfg, err := LoadWorker(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.NodeID != "from-env" {
		t.Errorf("env node_id should win: got %q", cfg.NodeID)
	}
	if cfg.EnrollmentToken != "from-file-token" {
		t.Errorf("file enrollment_token should remain: got %q", cfg.EnrollmentToken)
	}
	if cfg.Engine.URL != "http://env:9000/v1/chat/completions" {
		t.Errorf("env engine.url should win: got %q", cfg.Engine.URL)
	}
}

func TestWorkerEffectiveEnginesSugarOnly(t *testing.T) {
	cfg := &WorkerConfig{Engine: WorkerEngineConfig{URL: "http://a:8080/v1/chat/completions"}}
	got, err := cfg.EffectiveEngines()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 1 || got[0].Name != "default" || got[0].URL != "http://a:8080/v1/chat/completions" {
		t.Errorf("sugar engine: got %+v", got)
	}
}

func TestWorkerEffectiveEnginesListOnly(t *testing.T) {
	cfg := &WorkerConfig{Engines: []WorkerEngineConfig{
		{URL: "http://a:8080/v1/chat/completions"},
		{Name: "whisper", URL: "http://b:8080/v1/chat/completions"},
	}}
	got, err := cfg.EffectiveEngines()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 2 || got[0].Name != "engine-1" || got[1].Name != "whisper" {
		t.Errorf("engine list: got %+v", got)
	}
}

func TestWorkerEffectiveEnginesMergesSugarAndList(t *testing.T) {
	// The sugar engine is the default; [[engines]] entries are additive.
	cfg := &WorkerConfig{
		Engine:  WorkerEngineConfig{URL: "http://default:8080/v1/chat/completions"},
		Engines: []WorkerEngineConfig{{Name: "whisper", URL: "http://whisper:8080/v1/chat/completions"}},
	}
	got, err := cfg.EffectiveEngines()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 2 || got[0].Name != "default" || got[1].Name != "whisper" {
		t.Errorf("merged engines: got %+v", got)
	}
}

func TestWorkerEffectiveEnginesRejectsDuplicateNames(t *testing.T) {
	cfg := &WorkerConfig{
		Engine:  WorkerEngineConfig{Name: "x", URL: "http://a"},
		Engines: []WorkerEngineConfig{{Name: "x", URL: "http://b"}},
	}
	if _, err := cfg.EffectiveEngines(); err == nil {
		t.Error("expected duplicate engine name to be rejected")
	}
}

func TestWorkerEffectiveEnginesRequiresURLs(t *testing.T) {
	cfg := &WorkerConfig{Engines: []WorkerEngineConfig{{Name: "no-url"}}}
	if _, err := cfg.EffectiveEngines(); err == nil {
		t.Error("expected an [[engines]] entry without a url to be rejected")
	}
}

func TestWorkerValidateRequiresAnEngine(t *testing.T) {
	cfg := &WorkerConfig{
		NodeID:          "node-1",
		EnrollmentToken: "tok",
		Router:          WorkerRouterConfig{NNGAddr: "wss://r:9000/mesh"},
	}
	if err := cfg.Validate(); err == nil {
		t.Error("expected validation error with no engine configured")
	}
}

// resourceOnlyConfig is a valid worker configuration whose engines all live
// under [[resources]] — the [[resources]]-only deployment shape.
func resourceOnlyConfig() *WorkerConfig {
	return &WorkerConfig{
		NodeID:          "node-1",
		EnrollmentToken: "tok",
		Router:          WorkerRouterConfig{NNGAddr: "wss://r:9000/mesh"},
		Resources: []WorkerResourceConfig{
			{
				Name: "ollama",
				Engines: []WorkerEngineConfig{
					{URL: "http://127.0.0.1:11434/v1/chat/completions"},
				},
			},
		},
	}
}

func TestWorkerResourcesSatisfyTheEngineRequirement(t *testing.T) {
	cfg := resourceOnlyConfig()
	if err := cfg.Validate(); err != nil {
		t.Errorf("a resource-only worker should validate: %v", err)
	}
}

func TestWorkerEffectiveResourcesDefaultsAndNaming(t *testing.T) {
	cfg := resourceOnlyConfig()
	got, err := cfg.EffectiveResources()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("resources: got %d want 1", len(got))
	}
	r := got[0]
	if r.Driver != ResourceDriverUnmanaged {
		t.Errorf("driver default: got %q want unmanaged", r.Driver)
	}
	if r.Engines[0].Name != "ollama-1" {
		t.Errorf("engine name default: got %q want ollama-1", r.Engines[0].Name)
	}
	if r.StartupTimeout != defaultResourceStartupTimeout || r.ReadyTimeout != defaultResourceReadyTimeout || r.ShutdownTimeout != defaultResourceShutdownTimeout {
		t.Errorf("timeout defaults not applied: %+v", r)
	}
	if r.BackoffInitial != defaultResourceBackoffInitial || r.BackoffMax != defaultResourceBackoffMax {
		t.Errorf("backoff defaults not applied: %+v", r)
	}
}

func TestWorkerEffectiveResourcesExecDefaultsReadinessToFirstEngine(t *testing.T) {
	cfg := resourceOnlyConfig()
	cfg.Resources[0].Driver = ResourceDriverExec
	cfg.Resources[0].Start = []string{"systemctl", "--user", "start", "ollama"}
	got, err := cfg.EffectiveResources()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := "http://127.0.0.1:11434/v1/models"
	if got[0].ReadyURL != want {
		t.Errorf("derived ready_url: got %q want %q", got[0].ReadyURL, want)
	}
}

func TestWorkerEffectiveResourcesRejectsInvalidSetups(t *testing.T) {
	cases := map[string]func(*WorkerConfig){
		"missing name": func(c *WorkerConfig) { c.Resources[0].Name = "" },
		"unknown driver": func(c *WorkerConfig) {
			c.Resources[0].Driver = "kubernetes"
		},
		"exec without start": func(c *WorkerConfig) {
			c.Resources[0].Driver = ResourceDriverExec
		},
		"exec with empty argument": func(c *WorkerConfig) {
			c.Resources[0].Driver = ResourceDriverExec
			c.Resources[0].Start = []string{"systemctl", ""}
		},
		"no engines": func(c *WorkerConfig) {
			c.Resources[0].Engines = nil
		},
		"engine without url": func(c *WorkerConfig) {
			c.Resources[0].Engines[0].URL = ""
		},
		"engine name collides with top-level engine": func(c *WorkerConfig) {
			c.Engine = WorkerEngineConfig{Name: "clash", URL: "http://a:8080/v1/chat/completions"}
			c.Resources[0].Engines[0].Name = "clash"
		},
		"unknown conflict target": func(c *WorkerConfig) {
			c.Resources[0].ConflictsWith = []string{"ghost"}
		},
		"duplicate resource names": func(c *WorkerConfig) {
			c.Resources = append(c.Resources, c.Resources[0])
		},
		"negative swap penalty override": func(c *WorkerConfig) {
			c.Resources[0].SwapPenaltyOverride = Duration(-time.Second)
		},
	}
	for name, mutate := range cases {
		cfg := resourceOnlyConfig()
		mutate(cfg)
		if _, err := cfg.EffectiveResources(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestWorkerEffectiveResourcesAcceptsMutualConflicts(t *testing.T) {
	cfg := resourceOnlyConfig()
	cfg.Resources[0].ConflictsWith = []string{"big-moe"}
	cfg.Resources = append(cfg.Resources, WorkerResourceConfig{
		Name:          "big-moe",
		ConflictsWith: []string{"ollama"},
		Engines: []WorkerEngineConfig{
			{URL: "http://127.0.0.1:8082/v1/chat/completions"},
		},
	})
	got, err := cfg.EffectiveResources()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("resources: got %d want 2", len(got))
	}
}

func TestWorkerResourcesTOMLParses(t *testing.T) {
	path := writeTOML(t, "worker.toml", `
node_id = "node-1"
enrollment_token = "tok"
router.nng_addr = "wss://r:9000/mesh"

[[resources]]
name = "whisper"
driver = "exec"
start = ["systemctl", "--user", "start", "whisper-server"]
stop = ["systemctl", "--user", "stop", "whisper-server"]
startup_timeout = "60s"
idle_evict_after = "30m"
min_residency = "5m"
conflicts_with = ["big-moe"]
exclusive = false
swap_penalty_override = "45s"
vram_mb = 8192
gpus = [1]

[[resources.engines]]
name = "whisper"
url = "http://127.0.0.1:8081/v1/chat/completions"
serves = ["whisper-large-v3-turbo"]

[[resources]]
name = "big-moe"
driver = "unmanaged"

[[resources.engines]]
url = "http://127.0.0.1:8082/v1/chat/completions"
`)
	cfg, err := LoadWorker(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got, err := cfg.EffectiveResources()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	whisper := got[0]
	if whisper.Name != "whisper" || whisper.Driver != ResourceDriverExec {
		t.Errorf("whisper header: got %+v", whisper)
	}
	if whisper.Start[0] != "systemctl" || len(whisper.Stop) != 4 {
		t.Errorf("exec commands: start=%v stop=%v", whisper.Start, whisper.Stop)
	}
	if whisper.StartupTimeout.D() != 60*time.Second {
		t.Errorf("startup_timeout: got %v want 60s", whisper.StartupTimeout)
	}
	if whisper.IdleEvictAfter.D() != 30*time.Minute || whisper.MinResidency.D() != 5*time.Minute {
		t.Errorf("eviction policy: got %v/%v", whisper.IdleEvictAfter, whisper.MinResidency)
	}
	if !slices.Equal(whisper.ConflictsWith, []string{"big-moe"}) {
		t.Errorf("conflicts_with: got %v", whisper.ConflictsWith)
	}
	if whisper.SwapPenaltyOverride.D() != 45*time.Second {
		t.Errorf("swap_penalty_override: got %v want 45s", whisper.SwapPenaltyOverride)
	}
	if whisper.VRAMMB != 8192 || !slices.Equal(whisper.GPUs, []int{1}) {
		t.Errorf("hardware: vram=%d gpus=%v", whisper.VRAMMB, whisper.GPUs)
	}
	if whisper.Engines[0].Serves[0] != "whisper-large-v3-turbo" {
		t.Errorf("serves: got %v", whisper.Engines[0].Serves)
	}
	if got[1].Driver != ResourceDriverUnmanaged {
		t.Errorf("big-moe driver: got %q", got[1].Driver)
	}
}
