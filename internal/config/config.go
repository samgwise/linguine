package config

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// TLSFiles holds optional TLS material for a listener.
type TLSFiles struct {
	Enabled  bool   `toml:"enabled"`
	CertFile string `toml:"cert_file"`
	KeyFile  string `toml:"key_file"`
	CAFile   string `toml:"ca_file"`
}

// HTTPConfig is the public OpenAI-compatible ingress.
type HTTPConfig struct {
	Listen string   `toml:"listen"`
	TLS    TLSFiles `toml:"tls"`
	// BodyLimit caps the request body size in bytes. Audio transcription
	// uploads are multipart forms carrying whole audio files, so the default
	// leaves headroom over OpenAI's 25 MB client-side limit.
	BodyLimit int `toml:"body_limit"`
	// StreamIdleTimeout bounds how long a proxied response may go without
	// producing a mesh frame before the router gives up on it. This is an
	// inactivity timeout, not a total-duration cap: a healthy stream resets
	// it on every chunk, however long the generation runs.
	StreamIdleTimeout Duration `toml:"stream_idle_timeout"`
	// CORSAllowedOrigins lists the origins whose browsers may call /v1
	// cross-origin (Access-Control-Allow-Origin). Empty means all origins
	// ("*"), the convention for OpenAI-compatible APIs: the ingress is
	// key-gated, so CORS grants browsers the ability to read responses — it
	// is not an access control. List specific origins (e.g.
	// "https://app.example") to restrict which sites' browsers can call it.
	CORSAllowedOrigins []string `toml:"cors_allowed_origins"`
}

// DBConfig is the embedded SQLite control-plane database.
type DBConfig struct {
	Path string `toml:"path"`
}

// SignerConfig is the persisted Ed25519 key used for PASETO enrollment tokens.
type SignerConfig struct {
	KeyPath string `toml:"key_path"`
}

// NNGConfig is the worker-mesh listener.
type NNGConfig struct {
	Listen string   `toml:"listen"`
	TLS    TLSFiles `toml:"tls"`
}

// AdminConfig is the admin dashboard's configuration. The dashboard
// runs on a separate localhost-only listener for a reverse proxy to
// terminate TLS in front of.
type AdminConfig struct {
	Listen            string `toml:"listen"`
	SessionSecretPath string `toml:"session_secret_path"`
	// TrustProxy makes the dashboard honour X-Forwarded-For from loopback
	// proxies so per-IP login throttling and admin audit remote_ip values
	// reflect real client addresses. Leave false when not behind a proxy.
	TrustProxy bool `toml:"trust_proxy"`
}

// AuditConfig controls the request audit log's retention. The same window
// applies to both audit tables (request history and admin auth events).
type AuditConfig struct {
	// RetentionDays is how long audit rows are kept before the background
	// pruner deletes them. 0 keeps history forever (the table grows
	// unbounded — operators should only disable pruning deliberately).
	RetentionDays int `toml:"retention_days"`
	// PruneInterval is how often the pruner runs.
	PruneInterval Duration `toml:"prune_interval"`
}

// RouterConfig is the central router's configuration.
type RouterConfig struct {
	HTTP       HTTPConfig       `toml:"http"`
	DB         DBConfig         `toml:"db"`
	Signer     SignerConfig     `toml:"signer"`
	NNG        NNGConfig        `toml:"nng"`
	Admin      AdminConfig      `toml:"admin"`
	Audit      AuditConfig      `toml:"audit"`
	Scheduling SchedulingConfig `toml:"scheduling"`
}

func defaultRouterConfig() *RouterConfig {
	return &RouterConfig{
		HTTP: HTTPConfig{
			Listen: "0.0.0.0:8443",
			// TLS disabled by default: serve plain HTTP for local/reverse-proxy
			// use. Operators enable TLS and provide cert/key for production.
			TLS:               TLSFiles{Enabled: false},
			BodyLimit:         32 * 1024 * 1024,
			StreamIdleTimeout: Duration(2 * time.Minute),
		},
		DB:     DBConfig{Path: "linguine.db"},
		Signer: SignerConfig{KeyPath: "linguine-signer.key"},
		NNG: NNGConfig{
			// Plaintext ws:// on loopback by default; a TLS-terminating reverse
			// proxy (nginx/Caddy) fronts it in production so the mesh, /v1 and
			// /admin share one public 443. Set wss:// + nng.tls to terminate
			// TLS in-process instead.
			Listen: "ws://127.0.0.1:9000/mesh",
		},
		Admin: AdminConfig{
			// Localhost-only, plain HTTP; a reverse proxy terminates TLS.
			Listen:            "127.0.0.1:8444",
			SessionSecretPath: "linguine-admin.key",
		},
		Audit: AuditConfig{
			// Keep a month of usage history by default, pruning hourly.
			RetentionDays: 30,
			PruneInterval: Duration(1 * time.Hour),
		},
		Scheduling: SchedulingConfig{
			DefaultTPS:  35.0,
			VRAMPenalty: Duration(2 * time.Second),
			SessionTTL:  Duration(30 * time.Minute),
			ReplayCost:  Duration(1 * time.Second),
		},
	}
}

// LoadRouter reads a TOML config at path (optional), applies defaults and then
// environment overrides, and validates the result. A missing path yields the
// defaulted, env-overridden config.
func LoadRouter(path string) (*RouterConfig, error) {
	cfg := defaultRouterConfig()
	if err := readTOML(path, cfg); err != nil {
		return nil, err
	}
	applyRouterEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks required fields and TLS material consistency.
func (c *RouterConfig) Validate() error {
	if c.Audit.RetentionDays < 0 {
		return errors.New("config: audit.retention_days must not be negative (0 keeps history forever)")
	}
	if c.Audit.PruneInterval < 0 {
		return errors.New("config: audit.prune_interval must not be negative")
	}
	if c.Scheduling.DefaultTPS < 0 {
		return errors.New("config: scheduling.default_tps must not be negative")
	}
	if c.Scheduling.VRAMPenalty < 0 {
		return errors.New("config: scheduling.vram_penalty must not be negative")
	}
	if c.Scheduling.SessionTTL < 0 {
		return errors.New("config: scheduling.session_ttl must not be negative")
	}
	if c.Scheduling.ReplayCost < 0 {
		return errors.New("config: scheduling.replay_cost must not be negative")
	}
	for m, v := range c.Scheduling.ReplayCosts {
		if v < 0 {
			return fmt.Errorf("config: scheduling.replay_costs[%q] must not be negative", m)
		}
		if m == "" {
			return errors.New("config: scheduling.replay_costs entries need a model name")
		}
	}
	if c.HTTP.TLS.Enabled {
		if c.HTTP.TLS.CertFile == "" || c.HTTP.TLS.KeyFile == "" {
			return errors.New("config: http.tls.enabled requires cert_file and key_file")
		}
	}
	for _, o := range c.HTTP.CORSAllowedOrigins {
		if o == "*" {
			continue
		}
		u, err := url.Parse(o)
		// Origins carry scheme and host only: a path, query, fragment or
		// userinfo can never match a browser's Origin header and only
		// confuses the configuration.
		if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fmt.Errorf("config: http.cors_allowed_origins: %q must be \"*\" or an origin of the form scheme://host[:port]", o)
		}
	}
	switch {
	case strings.HasPrefix(c.NNG.Listen, "wss://"):
		// wss:// terminates TLS in-process. cert/key are optional: when both
		// are absent the router auto-generates a self-signed cert and logs
		// its fingerprint for workers to pin. If one is set, both must be.
		if (c.NNG.TLS.CertFile == "") != (c.NNG.TLS.KeyFile == "") {
			return errors.New("config: nng wss:// requires both nng.tls.cert_file and key_file, or neither")
		}
	case strings.HasPrefix(c.NNG.Listen, "ws://"):
		// Plaintext ws:// — front with a TLS-terminating reverse proxy in
		// production; the mesh is unencrypted on the wire as presented.
	default:
		return fmt.Errorf("config: nng.listen must use ws:// or wss://, got %q", c.NNG.Listen)
	}
	return nil
}

func applyRouterEnv(c *RouterConfig) {
	envStr("LINGUINE_ROUTER_HTTP_LISTEN", &c.HTTP.Listen)
	envBool("LINGUINE_ROUTER_HTTP_TLS_ENABLED", &c.HTTP.TLS.Enabled)
	envInt("LINGUINE_ROUTER_HTTP_BODY_LIMIT", &c.HTTP.BodyLimit)
	envDuration("LINGUINE_ROUTER_HTTP_STREAM_IDLE_TIMEOUT", &c.HTTP.StreamIdleTimeout)
	envStr("LINGUINE_ROUTER_HTTP_TLS_CERT", &c.HTTP.TLS.CertFile)
	envStr("LINGUINE_ROUTER_HTTP_TLS_KEY", &c.HTTP.TLS.KeyFile)
	envStr("LINGUINE_ROUTER_HTTP_TLS_CA", &c.HTTP.TLS.CAFile)
	envStrList("LINGUINE_ROUTER_HTTP_CORS_ALLOWED_ORIGINS", &c.HTTP.CORSAllowedOrigins)
	envStr("LINGUINE_ROUTER_DB_PATH", &c.DB.Path)
	envStr("LINGUINE_ROUTER_SIGNER_KEY_PATH", &c.Signer.KeyPath)
	envStr("LINGUINE_ROUTER_NNG_LISTEN", &c.NNG.Listen)
	envStr("LINGUINE_ROUTER_NNG_TLS_CERT", &c.NNG.TLS.CertFile)
	envStr("LINGUINE_ROUTER_NNG_TLS_KEY", &c.NNG.TLS.KeyFile)
	envStr("LINGUINE_ROUTER_NNG_TLS_CA", &c.NNG.TLS.CAFile)
	envStr("LINGUINE_ROUTER_ADMIN_LISTEN", &c.Admin.Listen)
	envStr("LINGUINE_ROUTER_ADMIN_SESSION_SECRET_PATH", &c.Admin.SessionSecretPath)
	envBool("LINGUINE_ROUTER_ADMIN_TRUST_PROXY", &c.Admin.TrustProxy)
	envInt("LINGUINE_ROUTER_AUDIT_RETENTION_DAYS", &c.Audit.RetentionDays)
	envDuration("LINGUINE_ROUTER_AUDIT_PRUNE_INTERVAL", &c.Audit.PruneInterval)
	envFloat("LINGUINE_ROUTER_SCHEDULING_DEFAULT_TPS", &c.Scheduling.DefaultTPS)
	envDuration("LINGUINE_ROUTER_SCHEDULING_VRAM_PENALTY", &c.Scheduling.VRAMPenalty)
	envDuration("LINGUINE_ROUTER_SCHEDULING_SESSION_TTL", &c.Scheduling.SessionTTL)
	envDuration("LINGUINE_ROUTER_SCHEDULING_REPLAY_COST", &c.Scheduling.ReplayCost)
}

// WorkerRouterConfig is the worker's view of the central router.
type WorkerRouterConfig struct {
	NNGAddr        string `toml:"nng_addr"`
	TLSCAFile      string `toml:"tls_ca_file"`
	TLSFingerprint string `toml:"tls_fingerprint"` // sha256/base64 pin for a self-signed router cert
	HTTPProxy      string `toml:"http_proxy"`      // CONNECT proxy URL; empty -> env vars
}

// WorkerEngineConfig describes one local OpenAI-compatible endpoint the
// worker proxies to. Several can be listed under [[engines]]; the single
// `engine` table remains the intuitive shorthand for the one-engine setup.
type WorkerEngineConfig struct {
	Name   string   `toml:"name"`
	URL    string   `toml:"url"`
	Serves []string `toml:"serves"` // exact model names; empty = serve whatever the probe reports
	// APIKey authenticates the worker to this engine: it is sent as
	// Authorization: Bearer on every proxied request (llama-server
	// --api-key, LM Studio, etc.). The client's mesh key is never forwarded
	// to the engine.
	APIKey string `toml:"api_key"`
	// APIKeyFile names a file holding the key (trimmed of surrounding
	// whitespace), for engines whose key is managed out of band. Mutually
	// exclusive with APIKey.
	APIKeyFile string `toml:"api_key_file"`
}

// ResolveAPIKey returns the engine's upstream key: the inline api_key when
// set, otherwise the trimmed contents of api_key_file. An engine with
// neither resolves to "" and its proxied requests carry no Authorization
// header.
func (e WorkerEngineConfig) ResolveAPIKey() (string, error) {
	return resolveKeyPair("engine "+e.Name, e.APIKey, e.APIKeyFile)
}

// resolveKeyPair resolves an inline key / key-file pair: the inline value
// when set, otherwise the trimmed contents of the file. scope names the
// component in error messages (e.g. `engine "llama"`, `facade`).
func resolveKeyPair(scope, key, keyFile string) (string, error) {
	if key != "" && keyFile != "" {
		return "", fmt.Errorf("config: %s: api_key and api_key_file are mutually exclusive", scope)
	}
	if key != "" {
		return key, nil
	}
	if keyFile != "" {
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return "", fmt.Errorf("config: read %s api key file %s: %w", scope, keyFile, err)
		}
		key = strings.TrimSpace(string(raw))
		if key == "" {
			return "", fmt.Errorf("config: %s api key file %s is empty", scope, keyFile)
		}
	}
	return key, nil
}

// Duration wraps time.Duration so TOML values can be written as strings
// ("90s", "5m"): TOML has no native duration type and go-toml decodes only
// integers (nanoseconds), which no operator should have to write.
type Duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("config: duration %q: %w", string(text), err)
	}
	*d = Duration(v)
	return nil
}

// D returns the wrapped time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Worker resource lifecycle drivers. "unmanaged" resources are always
// running and outside the worker's control (today's plain-engine behaviour);
// "exec" resources run operator-configured argv commands to start and stop
// the service locally.
const (
	ResourceDriverUnmanaged = "unmanaged"
	ResourceDriverExec      = "exec"
)

// Defaults for a managed resource's lifecycle timeouts.
const (
	defaultResourceStartupTimeout  = Duration(120 * time.Second)
	defaultResourceReadyTimeout    = Duration(90 * time.Second)
	defaultResourceShutdownTimeout = Duration(30 * time.Second)
	defaultResourceBackoffInitial  = Duration(10 * time.Second)
	defaultResourceBackoffMax      = Duration(5 * time.Minute)
)

// WorkerResourceConfig describes one managed inference resource: a named
// service with a lifecycle driver and the engines it exposes while ready.
// Resources listed under [[resources]] let a worker advertise capabilities
// that are not currently running and activate them on demand.
type WorkerResourceConfig struct {
	Name   string `toml:"name"`
	Driver string `toml:"driver"` // unmanaged (default) or exec
	// Exec driver operations: fixed argv arrays, run without a shell.
	// Start is required for exec; Stop is optional (a resource without a
	// stop command can never be deactivated); Status optionally probes
	// whether the service is running independently of readiness.
	Start  []string `toml:"start"`
	Stop   []string `toml:"stop"`
	Status []string `toml:"status"`
	// Readiness probe: GET ready_url until 200, or run ready_cmd until it
	// exits 0. When both are empty for an exec resource, ready_url derives
	// from the first engine's URL (its /v1/models endpoint).
	ReadyURL string   `toml:"ready_url"`
	ReadyCmd []string `toml:"ready_cmd"`
	// Lifecycle timeouts. StartupTimeout bounds activation; ReadyTimeout
	// bounds how long a dispatched request waits for readiness;
	// ShutdownTimeout bounds drain-then-stop.
	StartupTimeout  Duration `toml:"startup_timeout"`
	ReadyTimeout    Duration `toml:"ready_timeout"`
	ShutdownTimeout Duration `toml:"shutdown_timeout"`
	// Anti-thrash policy: a ready resource is only evicted after it has been
	// idle for IdleEvictAfter (0 = never evict) and has been resident at
	// least MinResidency. Failed activations back off exponentially from
	// BackoffInitial, capped at BackoffMax.
	IdleEvictAfter Duration `toml:"idle_evict_after"`
	MinResidency   Duration `toml:"min_residency"`
	BackoffInitial Duration `toml:"backoff_initial"`
	BackoffMax     Duration `toml:"backoff_max"`
	// Conflict policy: ConflictsWith names resources that must not be active
	// at the same time as this one; Exclusive marks this resource as
	// conflicting with every other resource on the worker. Two conflicting
	// warm standbys resolve by registration order: the first registered
	// warms up, the second waits cold until the first is gone.
	ConflictsWith []string `toml:"conflicts_with"`
	Exclusive     bool     `toml:"exclusive"`
	// Warm keeps the resource as a hot standby: the worker activates it at
	// start and whenever the worker is idle, so the next request skips the
	// cold-start. A warm resource is never idle-evicted, and a demand
	// activation that conflicts with it preempts it (it re-warms on the
	// next idle pass). A no-op for unmanaged resources (always ready).
	Warm bool `toml:"warm"`
	// SwapPenaltyOverride is the operator's fixed estimate of this
	// resource's cold-start cost for the router's cost-aware scheduler.
	// When set it beats the activation average the worker measures; leave
	// it unset to let the scheduler learn the cost from real activations.
	SwapPenaltyOverride Duration `toml:"swap_penalty_override"`
	// Declared hardware requirements. Advisory in the first implementation:
	// advertised in heartbeats for scheduling, not enforced against the host.
	VRAMMB uint64 `toml:"vram_mb"`
	RAMMB  uint64 `toml:"ram_mb"`
	GPUs   []int  `toml:"gpus"`
	// Engines are the endpoints this resource exposes while ready. They are
	// gated by the resource's lifecycle state: a cold resource's engines are
	// not dialled and their models are not advertised as hot.
	Engines []WorkerEngineConfig `toml:"engines"`
}

// SchedulingConfig tunes the router's cost-aware request scheduling.
type SchedulingConfig struct {
	// DefaultTPS is the generation throughput (tokens per second) assumed
	// for a node+model pair with no measured history. Measured averages
	// take over as requests complete; the conservative default makes an
	// unproven node look slow rather than fast when it has queued work.
	DefaultTPS float64 `toml:"default_tps"`
	// VRAMPenalty is the score penalty a node pays, at full shortfall, when
	// its free VRAM does not fit a model's declared vram_mb — scaled by the
	// shortfall ratio, so a node with headroom pays nothing and the term
	// only separates otherwise-close candidates. Zero disables the term.
	VRAMPenalty Duration `toml:"vram_penalty"`
	// SessionTTL is how long a conversation's affinity (its pinned node)
	// holds after its last request. Zero applies the default.
	SessionTTL Duration `toml:"session_ttl"`
	// ReplayCost is the CacheAffinity estimate: how much score credit a
	// session's pinned node earns because its prompt cache likely still
	// holds the conversation's KV (re-prefilling it elsewhere costs this).
	// A pinned node whose queue wait exceeds the credit loses the session —
	// affinity breaks under load. Zero applies the default.
	ReplayCost Duration `toml:"replay_cost"`
	// ReplayCosts are per-model ReplayCost overrides, for models whose
	// prompt-replay cost is known to differ (e.g. very long system prompts).
	ReplayCosts map[string]Duration `toml:"replay_costs"`
}

// WorkerConfig is the worker daemon's configuration.
type WorkerConfig struct {
	NodeID          string                 `toml:"node_id"`
	EnrollmentToken string                 `toml:"enrollment_token"`
	Router          WorkerRouterConfig     `toml:"router"`
	Engine          WorkerEngineConfig     `toml:"engine"`
	Engines         []WorkerEngineConfig   `toml:"engines"`
	Resources       []WorkerResourceConfig `toml:"resources"`
}

// EffectiveEngines resolves the configured engine set: the `engine`
// shorthand (when set) comes first as the default engine, followed by any
// [[engines]] entries. Unnamed engines get deterministic default names,
// which must end up unique so heartbeat attribution stays unambiguous.
func (c *WorkerConfig) EffectiveEngines() ([]WorkerEngineConfig, error) {
	var out []WorkerEngineConfig
	if c.Engine.URL != "" {
		e := c.Engine
		if e.Name == "" {
			e.Name = "default"
		}
		out = append(out, e)
	}
	out = append(out, c.Engines...)
	for i := range out {
		if out[i].Name == "" {
			out[i].Name = fmt.Sprintf("engine-%d", i+1)
		}
	}
	seen := make(map[string]bool, len(out))
	for _, e := range out {
		if e.URL == "" {
			return nil, errors.New("config: every [[engines]] entry needs a url")
		}
		if e.APIKey != "" && e.APIKeyFile != "" {
			return nil, fmt.Errorf("config: engine %q: api_key and api_key_file are mutually exclusive", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("config: duplicate engine name %q", e.Name)
		}
		seen[e.Name] = true
	}
	return out, nil
}

// EffectiveResources returns the configured managed resources with defaults
// applied and cross-references validated: unique resource names, known
// conflict targets, a usable driver setup, and engine names that stay unique
// across the whole worker (top-level engines and resource engines share the
// heartbeat's provider attribution, so a collision would be ambiguous).
func (c *WorkerConfig) EffectiveResources() ([]WorkerResourceConfig, error) {
	topLevel, err := c.EffectiveEngines()
	if err != nil {
		return nil, err
	}
	engineNames := make(map[string]bool, len(topLevel))
	for _, e := range topLevel {
		engineNames[e.Name] = true
	}
	byName := make(map[string]bool, len(c.Resources))
	out := make([]WorkerResourceConfig, 0, len(c.Resources))
	for i := range c.Resources {
		r := c.Resources[i]
		if r.Name == "" {
			return nil, fmt.Errorf("config: [[resources]] entry %d needs a name", i+1)
		}
		if byName[r.Name] {
			return nil, fmt.Errorf("config: duplicate resource name %q", r.Name)
		}
		if r.Driver == "" {
			r.Driver = ResourceDriverUnmanaged
		}
		switch r.Driver {
		case ResourceDriverUnmanaged:
		case ResourceDriverExec:
			if len(r.Start) == 0 {
				return nil, fmt.Errorf("config: resource %q: exec driver needs a start command", r.Name)
			}
			for _, argv := range [][]string{r.Start, r.Stop, r.Status, r.ReadyCmd} {
				for _, arg := range argv {
					if arg == "" {
						return nil, fmt.Errorf("config: resource %q: exec commands must not contain empty arguments", r.Name)
					}
				}
			}
		default:
			return nil, fmt.Errorf("config: resource %q: unknown driver %q (want %q or %q)", r.Name, r.Driver, ResourceDriverUnmanaged, ResourceDriverExec)
		}
		if r.SwapPenaltyOverride < 0 {
			return nil, fmt.Errorf("config: resource %q: swap_penalty_override must not be negative", r.Name)
		}
		if len(r.Engines) == 0 {
			return nil, fmt.Errorf("config: resource %q needs at least one [[resources.engines]] entry", r.Name)
		}
		for j := range r.Engines {
			if r.Engines[j].URL == "" {
				return nil, fmt.Errorf("config: resource %q: every [[resources.engines]] entry needs a url", r.Name)
			}
			if r.Engines[j].APIKey != "" && r.Engines[j].APIKeyFile != "" {
				return nil, fmt.Errorf("config: resource %q: engine %q: api_key and api_key_file are mutually exclusive", r.Name, r.Engines[j].Name)
			}
			if r.Engines[j].Name == "" {
				r.Engines[j].Name = fmt.Sprintf("%s-%d", r.Name, j+1)
			}
			if engineNames[r.Engines[j].Name] {
				return nil, fmt.Errorf("config: resource %q: duplicate engine name %q (engine names must be unique across the whole worker)", r.Name, r.Engines[j].Name)
			}
			engineNames[r.Engines[j].Name] = true
		}
		// Derive the readiness probe from the first engine when the exec
		// driver has no explicit one: its /v1/models endpoint is exactly what
		// the catalog probe would watch once the service is up.
		if r.Driver == ResourceDriverExec && r.ReadyURL == "" && len(r.ReadyCmd) == 0 {
			r.ReadyURL = strings.TrimSuffix(r.Engines[0].URL, "/v1/chat/completions") + "/v1/models"
		}
		if r.StartupTimeout <= 0 {
			r.StartupTimeout = defaultResourceStartupTimeout
		}
		if r.ReadyTimeout <= 0 {
			r.ReadyTimeout = defaultResourceReadyTimeout
		}
		if r.ShutdownTimeout <= 0 {
			r.ShutdownTimeout = defaultResourceShutdownTimeout
		}
		if r.BackoffInitial <= 0 {
			r.BackoffInitial = defaultResourceBackoffInitial
		}
		if r.BackoffMax <= 0 {
			r.BackoffMax = defaultResourceBackoffMax
		}
		byName[r.Name] = true
		out = append(out, r)
	}
	for i := range out {
		for _, c := range out[i].ConflictsWith {
			if !byName[c] {
				return nil, fmt.Errorf("config: resource %q: conflicts_with references unknown resource %q", out[i].Name, c)
			}
		}
	}
	return out, nil
}

func defaultWorkerConfig() *WorkerConfig {
	return &WorkerConfig{
		Router: WorkerRouterConfig{
			NNGAddr: "wss://127.0.0.1:9000/mesh",
		},
		// No built-in engine: the effective engine set comes from the
		// operator's `engine` shorthand or [[engines]] list, and validation
		// requires at least one.
	}
}

// LoadWorker reads a TOML config at path (optional), applies defaults and then
// environment overrides, and validates the result.
func LoadWorker(path string) (*WorkerConfig, error) {
	cfg := defaultWorkerConfig()
	if err := readTOML(path, cfg); err != nil {
		return nil, err
	}
	applyWorkerEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks the required worker fields.
func (c *WorkerConfig) Validate() error {
	if c.NodeID == "" {
		return errors.New("config: worker node_id is required")
	}
	if c.EnrollmentToken == "" {
		return errors.New("config: worker enrollment_token is required")
	}
	if c.Router.NNGAddr == "" {
		return errors.New("config: worker router.nng_addr is required")
	}
	engines, err := c.EffectiveEngines()
	if err != nil {
		return err
	}
	resources, err := c.EffectiveResources()
	if err != nil {
		return err
	}
	if len(engines) == 0 && len(resources) == 0 {
		return errors.New("config: worker engine.url, [[engines]] or [[resources]] is required")
	}
	if c.Router.HTTPProxy != "" {
		if _, err := url.Parse(c.Router.HTTPProxy); err != nil {
			return fmt.Errorf("config: worker router.http_proxy: %w", err)
		}
	}
	return nil
}

func applyWorkerEnv(c *WorkerConfig) {
	envStr("LINGUINE_WORKER_NODE_ID", &c.NodeID)
	envStr("LINGUINE_WORKER_ENROLLMENT_TOKEN", &c.EnrollmentToken)
	envStr("LINGUINE_WORKER_ROUTER_NNG_ADDR", &c.Router.NNGAddr)
	envStr("LINGUINE_WORKER_ROUTER_TLS_CA", &c.Router.TLSCAFile)
	envStr("LINGUINE_WORKER_ROUTER_TLS_FINGERPRINT", &c.Router.TLSFingerprint)
	envStr("LINGUINE_WORKER_ROUTER_HTTP_PROXY", &c.Router.HTTPProxy)
	envStr("LINGUINE_WORKER_ENGINE_URL", &c.Engine.URL)
	envStr("LINGUINE_WORKER_ENGINE_API_KEY", &c.Engine.APIKey)
}

// FacadeRouterConfig is the facade's view of the central router.
type FacadeRouterConfig struct {
	// TLSCAFile names a CA bundle for the router's certificate. Empty uses
	// the system pool: a router with a publicly trusted certificate needs
	// nothing here.
	TLSCAFile string `toml:"tls_ca_file"`
}

// FacadeCORSConfig controls which browser origins may call the facade
// cross-origin.
type FacadeCORSConfig struct {
	// AllowedOrigins lists browser origins allowed cross-origin access
	// (e.g. "http://localhost:3000"), for browser tools pointed at the
	// local listener. Unlike the router's key-gated ingress, the facade has
	// no inbound authentication — it forwards a held key — so an empty list
	// deliberately sends no CORS headers at all: browsers are denied by the
	// same-origin policy unless the operator lists origins. "*" means
	// every origin.
	AllowedOrigins []string `toml:"allowed_origins"`
}

// FacadeConfig is the local client-side endpoint's configuration: it serves
// Ollama's native API and the OpenAI /v1 API on one listener and forwards
// everything to the router with a client key attached.
type FacadeConfig struct {
	Listen     string             `toml:"listen"`
	RouterURL  string             `toml:"router_url"`
	APIKey     string             `toml:"api_key"`
	APIKeyFile string             `toml:"api_key_file"`
	Router     FacadeRouterConfig `toml:"router"`
	CORS       FacadeCORSConfig   `toml:"cors"`
}

func defaultFacadeConfig() *FacadeConfig {
	return &FacadeConfig{
		// Ollama's own default port, so Ollama-native clients work unchanged
		// beyond the host. A real Ollama on the same machine must move one of
		// the two.
		Listen: "127.0.0.1:11434",
	}
}

// LoadFacade reads a TOML config at path (optional), applies defaults and
// then environment overrides. Validation is a separate exported step: the
// facade's CLI flags override the loaded values, so main validates after
// merging them.
func LoadFacade(path string) (*FacadeConfig, error) {
	cfg := defaultFacadeConfig()
	if err := readTOML(path, cfg); err != nil {
		return nil, err
	}
	applyFacadeEnv(cfg)
	return cfg, nil
}

// Validate checks the facade's required fields.
func (c *FacadeConfig) Validate() error {
	if c.RouterURL == "" {
		return errors.New("config: facade router_url is required")
	}
	u, err := url.Parse(c.RouterURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("config: facade router_url %q must be an http(s):// base URL without a path", c.RouterURL)
	}
	if c.APIKey != "" && c.APIKeyFile != "" {
		return errors.New("config: facade api_key and api_key_file are mutually exclusive")
	}
	if c.APIKey == "" && c.APIKeyFile == "" {
		return errors.New("config: facade api_key or api_key_file is required")
	}
	return nil
}

// ResolveAPIKey returns the facade's client key: the inline api_key when
// set, otherwise the trimmed contents of api_key_file.
func (c *FacadeConfig) ResolveAPIKey() (string, error) {
	return resolveKeyPair("facade", c.APIKey, c.APIKeyFile)
}

func applyFacadeEnv(c *FacadeConfig) {
	envStr("LINGUINE_FACADE_LISTEN", &c.Listen)
	envStr("LINGUINE_FACADE_ROUTER_URL", &c.RouterURL)
	envStr("LINGUINE_FACADE_API_KEY", &c.APIKey)
	envStr("LINGUINE_FACADE_API_KEY_FILE", &c.APIKeyFile)
	envStr("LINGUINE_FACADE_ROUTER_TLS_CA", &c.Router.TLSCAFile)
	envStrList("LINGUINE_FACADE_CORS_ALLOWED_ORIGINS", &c.CORS.AllowedOrigins)
}

// readTOML decodes path into dst when it exists; a missing path is not an error.
func readTOML(path string, dst interface{}) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("config: read %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("config: parse %s: %w", path, err)
	}
	return nil
}

func envStr(key string, dst *string) {
	if v, ok := os.LookupEnv(key); ok {
		*dst = v
	}
}

// envStrList overrides a string list from a comma-separated env var. An
// unset variable keeps the configured default; an empty value clears the
// list (the consumer then applies its own wildcard default).
func envStrList(key string, dst *[]string) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return
	}
	var out []string
	for _, part := range strings.Split(v, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	*dst = out
}

func envBool(key string, dst *bool) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return
	}
	b, parsed := parseBoolEnv(v)
	if !parsed {
		log.Printf("config: WARNING: %s=%q is not a valid boolean (want true/false/1/0/yes/no/on/off); ignoring", key, v)
		return
	}
	*dst = b
}

func envFloat(key string, dst *float64) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		log.Printf("config: WARNING: %s=%q is not a valid number; ignoring", key, v)
		return
	}
	*dst = f
}

func envInt(key string, dst *int) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("config: WARNING: %s=%q is not a valid integer; ignoring", key, v)
		return
	}
	*dst = n
}

func envDuration(key string, dst *Duration) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("config: WARNING: %s=%q is not a valid duration (e.g. \"90s\", \"5m\"); ignoring", key, v)
		return
	}
	*dst = Duration(d)
}

func parseBoolEnv(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	}
	return false, false
}
