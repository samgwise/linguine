package router

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/google/uuid"
	"go.nanomsg.org/mangos/v3"

	"github.com/samgw/linguine/internal/affinity"
	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/capability"
	"github.com/samgw/linguine/internal/config"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
)

const (
	sessionBufferSize = 256
	nodeStaleAfter    = 15 * time.Second
	// defaultBodyLimit is the ingress request-body cap when the config does
	// not set one: headroom over OpenAI's 25 MB audio-upload limit.
	defaultBodyLimit = 32 * 1024 * 1024
	// defaultStreamIdleTimeout bounds how long a proxied response may go
	// without a mesh frame before the router fails it and aborts the
	// worker-side dispatch. An inactivity bound, not a total-duration cap:
	// every arriving frame re-arms it.
	defaultStreamIdleTimeout = 2 * time.Minute
)

// Deps holds the router's external dependencies.
type Deps struct {
	NNG         *mesh.Router
	Signer      *auth.Signer
	Keys        *auth.APIKeyRepo
	Enrollments *auth.EnrollmentRepo
	Audit       *audit.Repo
	DB          *sql.DB
	Aliases     *alias.Repo // nil disables alias resolution (tests)
	// Capabilities is the profile registry behind requirements-based
	// routing (vision.md §5); nil disables requirements resolution.
	Capabilities *capability.Repo
	HTTPListen   string
	TLS          config.TLSFiles
	StaleAfter   time.Duration // 0 uses the default (nodeStaleAfter)
	// BodyLimit caps ingress request bodies in bytes; 0 uses the default.
	BodyLimit int
	// StreamIdleTimeout fails a proxied response that has gone silent; 0
	// uses the default (defaultStreamIdleTimeout).
	StreamIdleTimeout time.Duration
	// CORSAllowedOrigins lists the browser origins allowed to call /v1
	// cross-origin; empty allows all origins ("*"). See config.HTTPConfig.
	CORSAllowedOrigins []string
	// Scheduling carries the cost-aware scorer's configured knobs (default
	// throughput, VRAM penalty, session affinity TTL and replay costs).
	// nil applies the defaults.
	Scheduling *config.SchedulingConfig
	// Clock drives the node registry's staleness and claim expiry. Tests
	// inject a clockwork.FakeClock and advance it; nil uses the real clock.
	Clock clockwork.Clock
}

// Server is the central control plane: a Fiber OpenAI-compatible ingress
// that authenticates clients, selects a worker, and proxies streamed
// completions over the NNG mesh.
type Server struct {
	nng          *mesh.Router
	signer       *auth.Signer
	keys         *auth.APIKeyRepo
	enrollments  *auth.EnrollmentRepo
	audit        *audit.Repo
	db           *sql.DB
	aliases      *alias.Repo
	affinity     *affinity.Repo
	capabilities *capability.Repo
	nodes        *nodeRegistry
	corsOrigins  []string
	sessions     sync.Map // reqID -> proxySession
	metrics      balancerMetrics
	app          *fiber.App
	httpListen   string
	tls          config.TLSFiles
	ln           net.Listener
	// streamIdleTimeout bounds a proxied response's frame silence.
	streamIdleTimeout time.Duration
	// heartbeatQueue decouples heartbeat handling (SQLite persistence) from
	// the shared mesh receive loop, so a slow write cannot stall token
	// delivery to every active stream.
	heartbeatQueue chan heartbeatMsg
}

// proxySession is one in-flight dispatch's frame channel, tagged with the
// node serving it so a node_lost goodbye can fail exactly that node's
// sessions.
type proxySession struct {
	frames chan *protocol.Frame
	nodeID string
}

// heartbeatMsg is a queued worker heartbeat awaiting verification and
// persistence.
type heartbeatMsg struct {
	pipe mesh.PipeID
	env  *protocol.Envelope
}

// New constructs a router from its dependencies.
func New(deps Deps) *Server {
	stale := deps.StaleAfter
	if stale == 0 {
		stale = nodeStaleAfter
	}
	clk := deps.Clock
	if clk == nil {
		clk = clockwork.NewRealClock()
	}
	idle := deps.StreamIdleTimeout
	if idle == 0 {
		idle = defaultStreamIdleTimeout
	}
	bodyLimit := deps.BodyLimit
	if bodyLimit == 0 {
		bodyLimit = defaultBodyLimit
	}
	var sched schedulingSettings
	if deps.Scheduling != nil {
		sched = schedulingSettings{
			defaultTps:  deps.Scheduling.DefaultTPS,
			vramPenalty: deps.Scheduling.VRAMPenalty.D(),
			replayCost:  deps.Scheduling.ReplayCost.D(),
			sessionTTL:  deps.Scheduling.SessionTTL.D(),
		}
		if len(deps.Scheduling.ReplayCosts) > 0 {
			sched.replayCosts = make(map[string]time.Duration, len(deps.Scheduling.ReplayCosts))
			for m, v := range deps.Scheduling.ReplayCosts {
				sched.replayCosts[m] = v.D()
			}
		}
	}
	app := fiber.New(fiber.Config{BodyLimit: bodyLimit})
	s := &Server{
		metrics:           newBalancerMetrics(),
		nng:               deps.NNG,
		signer:            deps.Signer,
		keys:              deps.Keys,
		enrollments:       deps.Enrollments,
		audit:             deps.Audit,
		db:                deps.DB,
		aliases:           deps.Aliases,
		affinity:          affinity.NewRepo(clk, deps.DB, sched.sessionTTL),
		capabilities:      deps.Capabilities,
		corsOrigins:       deps.CORSAllowedOrigins,
		nodes:             newNodeRegistryWithClock(clk, stale, deps.DB, sched),
		app:               app,
		httpListen:        deps.HTTPListen,
		tls:               deps.TLS,
		streamIdleTimeout: idle,
		heartbeatQueue:    make(chan heartbeatMsg, 128),
	}
	s.registerRoutes()
	return s
}

// App returns the underlying Fiber app (for in-process testing).
func (s *Server) App() *fiber.App { return s.app }

// DB returns the control-plane database handle (for admin/audit wiring).
func (s *Server) DB() *sql.DB { return s.db }

// AuditRepo returns the async audit log repo (for the admin dashboard).
func (s *Server) AuditRepo() *audit.Repo { return s.audit }

func (s *Server) registerRoutes() {
	// CORS for browser callers: preflight OPTIONS is answered here (204)
	// before the route table's 405, and cross-origin responses carry
	// Access-Control-Allow-Origin. Requests without an Origin header (curl,
	// server-to-server) pass through untouched. /v1 only — the admin
	// dashboard is cookie-authenticated and must never be wildcard-CORS'd.
	s.app.Use("/v1", corsMiddleware(s.corsOrigins))
	s.app.Post(protocol.IngressChatCompletions, s.handleIngress(protocol.IngressChatCompletions))
	s.app.Post(protocol.IngressAudioTranscriptions, s.handleIngress(protocol.IngressAudioTranscriptions))
	s.app.Post(protocol.IngressEmbeddings, s.handleIngress(protocol.IngressEmbeddings))
	s.app.Post(protocol.IngressSystemOne, s.handleIngress(protocol.IngressSystemOne))
	s.app.Get(protocol.IngressModels, s.handleModels)
}

// modelEntry mirrors the OpenAI-standard model object: clients listing
// models via GET /v1/models expect exactly this shape.
type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// modelsList is the OpenAI-standard list envelope for /v1/models.
type modelsList struct {
	Object string       `json:"object"`
	Data   []modelEntry `json:"data"`
}

// handleModels answers GET /v1/models with the fleet's advertised catalog,
// so OpenAI-compatible clients can discover what is served. The list is the
// union over non-stale nodes: hot catalog claims first, then
// demand-activatable capabilities a request would cold-start. Models are
// deduplicated by name with the first claim winning, matching the dispatch
// collision rule; owned_by is the claiming engine (or its resource).
func (s *Server) handleModels(c fiber.Ctx) error {
	if _, err := s.authenticate(c); err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": fiber.Map{"message": err.Error()}})
	}
	data := make([]modelEntry, 0)
	seen := make(map[string]bool)
	now := s.nodes.clk.Now()
	for _, e := range s.nodes.snapshot() {
		if now.Sub(e.lastSeen) > s.nodes.staleAfter {
			continue
		}
		for _, m := range e.catalog {
			s.addPublicModel(&data, &seen, m.Name, m.Provider, e.lastSeen)
		}
		for _, r := range e.resources {
			owner := r.Provider
			if owner == "" {
				owner = r.Name
			}
			for _, m := range r.Models {
				s.addPublicModel(&data, &seen, m, owner, e.lastSeen)
			}
		}
	}
	return c.JSON(modelsList{Object: "list", Data: data})
}

// corsMiddleware builds the /v1 CORS layer: browsers may call the
// OpenAI-compatible ingress cross-origin with a Bearer key, exactly as they
// call any OpenAI-compatible API. The ingress is key-gated — CORS grants
// browsers the ability to read responses, it is not an access control — so
// an empty origin list defaults to the wildcard. Only what the ingress
// serves is allowed; the middleware echoes the client's requested headers
// on preflights. The modest max-age keeps preflight chatter out of per-IP
// request budgets (WAF rate limits count every request).
func corsMiddleware(allowedOrigins []string) fiber.Handler {
	cfg := cors.Config{
		AllowMethods: []string{fiber.MethodGet, fiber.MethodPost, fiber.MethodHead},
		MaxAge:       300,
	}
	if len(allowedOrigins) > 0 {
		cfg.AllowOrigins = allowedOrigins
	} // else: the middleware's wildcard default — every origin allowed
	return cors.New(cfg)
}

// addPublicModel appends one model to the /v1/models response under its
// public name: an alias when the model is aliased (the raw target — e.g. a
// filesystem path — stays internal), otherwise the name as advertised. A
// raw worker claim of an alias name itself is suppressed: alias names are
// operator-reserved, and such a claim must not appear public or shadow the
// mapping.
func (s *Server) addPublicModel(data *[]modelEntry, seen *map[string]bool, name, owner string, learned time.Time) {
	if name == "" || (*seen)[name] {
		return
	}
	public := name
	if s.aliases != nil {
		if s.aliases.IsReserved(name) {
			return // reserved public name; the target lists under the alias
		}
		if aliased, ok := s.aliases.PublicName(name); ok {
			public = aliased
		}
	}
	if (*seen)[public] {
		return
	}
	(*seen)[name] = true
	(*seen)[public] = true
	*data = append(*data, modelEntry{
		ID:      public,
		Object:  "model",
		Created: learned.Unix(),
		OwnedBy: owner,
	})
}

// Start runs the NNG receive loop, the heartbeat consumer, the offline
// sweeper and the HTTP server on a new listener, returning the listener so
// the caller can dial it. It is non-blocking.
func (s *Server) Start(ctx context.Context) (net.Listener, error) {
	go s.recvLoop(ctx)
	go s.heartbeatLoop(ctx)
	go s.offlineSweeper(ctx)
	ln, err := net.Listen("tcp", s.httpListen)
	if err != nil {
		return nil, fmt.Errorf("router: listen: %w", err)
	}
	s.ln = ln
	go func() {
		var serveErr error
		if s.tls.Enabled {
			cfg, cerr := tlsConfig(s.tls)
			if cerr != nil {
				log.Printf("[router] tls config: %v", cerr)
				return
			}
			serveErr = s.app.Listener(tls.NewListener(ln, cfg))
		} else {
			serveErr = s.app.Listener(ln)
		}
		if serveErr != nil {
			log.Printf("[router] http serve: %v", serveErr)
		}
	}()
	return ln, nil
}

// Shutdown stops the HTTP server and closes the mesh socket.
func (s *Server) Shutdown() error {
	if err := s.app.Shutdown(); err != nil {
		return fmt.Errorf("router: http shutdown: %w", err)
	}
	return s.nng.Close()
}

func (s *Server) recvLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		msg, err := s.nng.Recv()
		if err != nil {
			if errors.Is(err, mangos.ErrClosed) {
				return
			}
			if errors.Is(err, mangos.ErrRecvTimeout) {
				continue
			}
			log.Printf("[router] recv: %v", err)
			continue
		}
		s.handleMeshMessage(msg)
		msg.Free()
	}
}

func (s *Server) handleMeshMessage(msg *mangos.Message) {
	env, err := protocol.DecodeEnvelope(msg.Body)
	if err != nil {
		return
	}
	pipe, err := mesh.PipeFromHeader(msg.Header)
	if err != nil {
		return
	}
	if env.ReqID == protocol.HeartbeatReqID {
		// Heartbeats do their verification and SQLite persistence off the
		// shared receive loop: a slow write must never stall frame delivery
		// to active streams. Arrival order is preserved (single consumer);
		// a full queue drops the heartbeat — the next one supersedes it.
		select {
		case s.heartbeatQueue <- heartbeatMsg{pipe: pipe, env: env}:
		default:
			log.Printf("[router] heartbeat queue full; dropped heartbeat from pipe %d", pipe)
		}
		return
	}
	if env.ReqID == protocol.NodeLostReqID {
		// A graceful goodbye is rare and cheap (one enrollment lookup); the
		// promptness is the point — the node must leave the scorer now.
		s.handleNodeLost(env)
		return
	}
	f, err := protocol.DecodeFrame(env.Payload)
	if err != nil {
		return
	}
	if v, ok := s.sessions.Load(env.ReqID); ok {
		sess := v.(proxySession)
		select {
		case sess.frames <- f:
		default:
			// Backpressure: a slow client's session buffer is full. Dropping
			// a frame corrupts that one stream; proper flow control is a
			// later-phase concern. Avoid blocking the shared recv loop.
			log.Printf("[router] drop frame for %s (session backpressure)", env.ReqID)
		}
	}
}

// handleNodeLost processes a worker's graceful-shutdown goodbye: verify it
// like a heartbeat (same enrollment token), then drop the node from the
// fleet — immediately ineligible for selection instead of stale after the
// window — and fail its in-flight streams with a node_lost error event so
// clients terminate cleanly rather than idling into the watchdog.
func (s *Server) handleNodeLost(env *protocol.Envelope) {
	var hb protocol.Heartbeat
	if err := json.Unmarshal(env.Payload, &hb); err != nil || hb.NodeID == "" {
		log.Printf("[router] malformed node_lost frame")
		return
	}
	enr, err := s.signer.Parse(hb.EnrollmentToken)
	if err != nil {
		log.Printf("[router] node_lost auth failed for %q: %v", hb.NodeID, err)
		return
	}
	if enr.NodeName != hb.NodeID {
		return // a goodbye may only speak for its own node
	}
	if active, err := s.enrollments.IsActive(context.Background(), enr.ID); err != nil || !active {
		return
	}
	s.nodes.dropNode(enr.NodeName)
	s.failNodeSessions(enr.NodeName)
	if s.db != nil {
		if _, err := s.db.Exec(`UPDATE nodes SET status = 'offline' WHERE id = ? AND status != 'offline'`, enr.NodeName); err != nil {
			log.Printf("[router] mark node %s offline: %v", enr.NodeName, err)
		}
	}
}

// failNodeSessions terminates every in-flight dispatch of a lost node:
// an error frame (the scorer's failed-node signal, in the wire error shape
// so it forwards verbatim) followed by EOF — the streamed error event plus
// data: [DONE] termination of §7.
func (s *Server) failNodeSessions(nodeID string) {
	payload := []byte(`{"error":{"code":"node_lost","message":"node lost mid-stream"}}`)
	s.sessions.Range(func(_, v any) bool {
		sess := v.(proxySession)
		if sess.nodeID != nodeID {
			return true
		}
		for _, f := range []*protocol.Frame{
			{Type: protocol.FrameTypeError, Payload: payload},
			{Type: protocol.FrameTypeEOF},
		} {
			select {
			case sess.frames <- f:
			default: // a full buffer means the client is long gone anyway
			}
		}
		return true
	})
}

// heartbeatLoop consumes queued heartbeats in arrival order, one at a time,
// so heartbeat state applies last-write-wins without reordering.
func (s *Server) heartbeatLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case hb := <-s.heartbeatQueue:
			s.handleHeartbeat(hb.pipe, hb.env)
		}
	}
}

// offlineSweeper flips the persisted status of stale nodes to 'offline' so
// the database reflects what the dashboard's in-memory staleness already
// shows; the next heartbeat flips the row back to 'online'.
func (s *Server) offlineSweeper(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, id := range s.nodes.staleIDs() {
				if _, err := s.db.Exec(`UPDATE nodes SET status = 'offline' WHERE id = ? AND status != 'offline'`, id); err != nil {
					log.Printf("[router] mark node %s offline: %v", id, err)
				}
			}
		}
	}
}

// nextFrame receives the next frame from ch, bounding the inactivity wait by
// s.streamIdleTimeout. timedOut reports that no frame arrived within the
// budget: the caller should fail the request cleanly instead of blocking on
// a dead worker. The timer is re-armed after each frame; a value that races
// a just-fired timer is preferred over the timeout.
func (s *Server) nextFrame(idle *time.Timer, ch chan *protocol.Frame) (f *protocol.Frame, timedOut bool) {
	select {
	case f = <-ch:
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(s.streamIdleTimeout)
		return f, false
	case <-idle.C:
		// A frame may have raced the firing timer; prefer it over a spurious
		// timeout at the exact boundary.
		select {
		case f = <-ch:
			idle.Reset(s.streamIdleTimeout)
			return f, false
		default:
			return nil, true
		}
	}
}

// abortDispatch best-effort notifies the worker that a dispatch's client is
// gone (disconnect or watchdog timeout) so it can stop proxying the upstream
// response. Delivery is advisory: losing the frame only wastes the worker's
// remaining upstream tokens, it cannot corrupt other requests.
func (s *Server) abortDispatch(node *nodeEntry, reqID, why string) {
	if node == nil {
		return
	}
	env := &protocol.Envelope{ReqID: protocol.AbortReqID, Payload: []byte(reqID)}
	if err := s.nng.SendTo(node.pipe, env.Encode()); err != nil {
		log.Printf("[router] abort %s (%s) to node %s: %v", reqID, why, node.id, err)
	}
}

// handleHeartbeat verifies an inbound heartbeat and replies to the sending
// pipe with a HeartbeatAck on every path — success or rejection — so a worker
// can tell the difference between "registered" and "silently ignored".
// Rejected claims are recorded (in memory only) so the dashboard can surface
// workers that are trying to connect but failing auth.
func (s *Server) handleHeartbeat(pipe mesh.PipeID, env *protocol.Envelope) {
	var hb protocol.Heartbeat
	if err := json.Unmarshal(env.Payload, &hb); err != nil {
		// A malformed heartbeat has no trustworthy node name to claim under.
		log.Printf("[router] malformed heartbeat from pipe %d: %v", pipe, err)
		s.sendAck(pipe, &protocol.HeartbeatAck{Reason: protocol.AckReasonAuthFailed, Detail: "malformed heartbeat"})
		return
	}
	enr, err := s.signer.Parse(hb.EnrollmentToken)
	if err != nil {
		log.Printf("[router] heartbeat auth failed from pipe %d: %v", pipe, err)
		s.nodes.recordClaim(hb.NodeID, protocol.AckReasonAuthFailed, err.Error(), pipe)
		s.sendAck(pipe, &protocol.HeartbeatAck{Reason: protocol.AckReasonAuthFailed, Detail: err.Error()})
		return
	}
	active, err := s.enrollments.IsActive(context.Background(), enr.ID)
	if err != nil {
		log.Printf("[router] enrollment check: %v", err)
		s.nodes.recordClaim(enr.NodeName, protocol.AckReasonInternal, err.Error(), pipe)
		s.sendAck(pipe, &protocol.HeartbeatAck{Reason: protocol.AckReasonInternal, Detail: "enrollment lookup failed"})
		return
	}
	if !active {
		log.Printf("[router] enrollment %s (%s) not active", enr.ID, enr.NodeName)
		s.nodes.recordClaim(enr.NodeName, protocol.AckReasonInactive, "enrollment revoked or expired", pipe)
		s.sendAck(pipe, &protocol.HeartbeatAck{Reason: protocol.AckReasonInactive, Detail: "enrollment revoked or expired"})
		return
	}
	s.nodes.upsert(&nodeEntry{
		id:              enr.NodeName,
		tokenID:         enr.ID,
		pipe:            pipe,
		connectionState: hb.ConnectionState,
		activeModel:     hb.ActiveModel,
		catalog:         hb.Catalog,
		resources:       hb.Resources,
		vramTotalMB:     hb.VRAMTotalMB,
		vramFreeMB:      hb.VRAMFreeMB,
		activeRequests:  hb.ActiveRequests,
		queuedTokens:    hb.QueuedTokens,
		lastSeen:        s.nodes.clk.Now(),
	})
	s.sendAck(pipe, &protocol.HeartbeatAck{OK: true, NodeID: enr.NodeName})
}

// sendAck replies to a heartbeat on the pipe it arrived on. Delivery is
// best-effort: the worker's own ack-timeout path handles a lost reply.
func (s *Server) sendAck(pipe mesh.PipeID, ack *protocol.HeartbeatAck) {
	payload, err := json.Marshal(ack)
	if err != nil {
		return
	}
	env := &protocol.Envelope{ReqID: protocol.HeartbeatAckReqID, Payload: payload}
	if err := s.nng.SendTo(pipe, env.Encode()); err != nil {
		log.Printf("[router] send heartbeat ack to pipe %d: %v", pipe, err)
	}
}

// handleIngress builds the shared handler for the OpenAI-compatible ingress
// paths: authenticate, select a node that serves the requested model, and
// proxy the request (JSON chat bodies or multipart audio forms) over the
// mesh with the ingress path attached so the worker proxies upstream
// correctly.
func (s *Server) handleIngress(path string) func(fiber.Ctx) error {
	return func(c fiber.Ctx) error {
		ak, err := s.authenticate(c)
		if err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": fiber.Map{"message": err.Error()}})
		}
		body := c.Body()
		contentType := c.Get(fiber.HeaderContentType)
		model := protocol.RequestModel(path, contentType, body)
		// Alias resolution happens before node selection: the client names
		// the public alias, the engine sees the real model. JSON bodies are
		// rewritten (the worker's engine selection then also sees the real
		// name); multipart forms route by the target but forward unchanged.
		// Because the body now names the target, alias requests can only ever
		// route to nodes claiming the target — a worker claiming the public
		// alias name itself cannot shadow the mapping.
		modelRequested := model
		if target, aliased := s.aliases.Lookup(model); aliased {
			model = target
			body = protocol.RewriteModel(body, target)
		}
		// Capability resolution (vision.md §5): a chat request may carry
		// `requirements` instead of naming a model — the profile registry
		// turns them into an ordered candidate model set, and the balancer
		// below picks the cheapest node across the union of nodes claiming
		// any candidate. Model stays first-class: an exact `model` bypasses
		// the registry. A request with neither model nor requirements is
		// untargeted (least-connections).
		var candidates []string
		profileName := ""
		if path == protocol.IngressChatCompletions && model == "" && s.capabilities != nil {
			reqs, hasReqs := protocol.ParseRequirements(body)
			if hasReqs {
				resolved, matchedProfile, resolvedOk := s.capabilities.Resolve(reqs)
				if !resolvedOk {
					message := fmt.Sprintf("no capability profile matching requirements %v", reqs.Flags)
					if reqs.Profile != "" {
						message = fmt.Sprintf("no capability profile %q", reqs.Profile)
					}
					s.recordAudit(auditContext{
						apiKeyID: ak.ID, keyName: ak.Name,
						modelReq: modelRequested, modelServed: model,
						start: time.Now(),
					}, fiber.StatusServiceUnavailable, message)
					return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": fiber.Map{"message": message}})
				}
				candidates = resolved
				profileName = matchedProfile
				modelRequested = profileName // the audit row names the profile that resolved the candidates
			}
		}
		if model != "" {
			// Model stays first-class: an exact request is a one-candidate
			// set (candidates nil would mean untargeted below).
			candidates = []string{model}
		}
		// Session affinity (chat bodies with messages only): a conversation's
		// follow-up turns hint their previous node, whose prompt cache likely
		// still holds the KV — the scorer subtracts the replay cost there, so
		// the session stays pinned until the node's queue wait outgrows it.
		// For requirements requests the profile anchors the session: every
		// turn resolving to the same profile shares it.
		anchor := model
		if anchor == "" {
			anchor = profileName
		}
		sid := ""
		var pinnedNode string
		if path == protocol.IngressChatCompletions && anchor != "" && s.affinity != nil {
			sid = affinity.SessionID(ak.ID, anchor, body)
			if sid != "" {
				if row, ok := s.affinity.Lookup(sid); ok {
					pinnedNode = row.NodeID
				}
			}
		}
		hintFor := func(cand string) *sessionHint {
			if pinnedNode == "" {
				return nil
			}
			return &sessionHint{
				nodeID:   pinnedNode,
				replayMs: float64(s.nodes.replayFor(cand).Milliseconds()),
			}
		}
		// Union scoring: the cheapest (node, candidate) pair wins, candidate
		// order breaking ties (an earlier candidate is the operator's
		// preference).
		var best dispatchDecision
		bestModel := ""
		if candidates == nil {
			// Untargeted: plain least-connections fallback.
			best, _ = s.nodes.selectNodeForModel("", nil)
		} else {
			for _, cand := range candidates {
				d, ok := s.nodes.selectNodeForModel(cand, hintFor(cand))
				if ok && (best.node == nil || d.scoreMs < best.scoreMs) {
					best, bestModel = d, cand
				}
			}
		}
		if best.node == nil {
			// A targeted request that no node claims gets a specific message so
			// clients can tell a missing model apart from an empty fleet.
			message := "no worker available"
			switch {
			case profileName != "":
				message = fmt.Sprintf("no worker serving any candidate of profile %q", profileName)
			case model != "":
				message = fmt.Sprintf("no worker serving model %q", model)
			}
			s.recordAudit(auditContext{
				apiKeyID:    ak.ID,
				keyName:     ak.Name,
				modelReq:    modelRequested,
				modelServed: bestModel,
				start:       time.Now(),
			}, fiber.StatusServiceUnavailable, message)
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": fiber.Map{"message": message}})
		}
		node := best.node
		if bestModel != model {
			// The balancer picked a candidate model on the client's behalf:
			// rewrite the body so the worker's engine selection and the engine
			// itself see the model that will actually serve it.
			model = bestModel
			body = protocol.RewriteModel(body, model)
		}
		if sid != "" {
			// Pin (or move) the session to the node actually chosen — the
			// pinned node when the replay credit kept it competitive, else
			// the winner (affinity broke under load, or the node died).
			s.affinity.Pin(sid, node.id, model)
		}
		reqID := uuid.NewString()
		ch := make(chan *protocol.Frame, sessionBufferSize)
		s.sessions.Store(reqID, proxySession{frames: ch, nodeID: node.id})
		streamed := isStream(body)
		// Streaming requests ask the engine for its final usage chunk so the
		// audit captures token counts. When the router injects the request,
		// the resulting usage-only event is harvested and withheld from the
		// client — they never asked to see it.
		dropUsageChunk := false
		if streamed {
			body, dropUsageChunk = protocol.InjectStreamUsage(body)
		}
		env := &protocol.Envelope{ReqID: reqID, Path: path, ContentType: contentType, Payload: body}
		if err := s.nng.SendTo(node.pipe, env.Encode()); err != nil {
			s.sessions.Delete(reqID)
			s.recordAudit(auditContext{
				apiKeyID: ak.ID, keyName: ak.Name, nodeID: node.id,
				modelReq: modelRequested, modelServed: model,
				start: time.Now(),
			}, fiber.StatusBadGateway, "dispatch failed")
			return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": fiber.Map{"message": "dispatch failed"}})
		}
		ac := auditContext{
			apiKeyID: ak.ID,
			keyName:  ak.Name,
			nodeID:   node.id,
			modelReq: modelRequested,
			// Attribute per request, not per heartbeat: the dispatch target is
			// what the engine was asked to serve (correct for multi-engine
			// nodes), and the response's echoed model — applied later — is the
			// ground truth. The node's advertised active model is a heartbeat
			// label: stale and meaningless for nodes serving several models.
			modelServed:     model,
			start:           time.Now(),
			streamed:        streamed,
			dropUsageChunk:  dropUsageChunk,
			wasModelSwapped: best.needsSwap,
		}
		if ac.streamed {
			return s.streamResponse(c, reqID, node, ch, ac)
		}
		return s.bufferedResponse(c, reqID, node, ch, ac)
	}
}

func (s *Server) authenticate(c fiber.Ctx) (*auth.APIKey, error) {
	token := extractBearer(c.Get(fiber.HeaderAuthorization))
	if token == "" {
		return nil, errors.New("missing api key")
	}
	return s.keys.Verify(c.Context(), token)
}

func (s *Server) streamResponse(c fiber.Ctx, reqID string, node *nodeEntry, ch chan *protocol.Frame, ac auditContext) error {
	c.Set(fiber.HeaderContentType, fiber.MIMETextEventStream)
	c.Set(fiber.HeaderCacheControl, "no-cache")
	c.Set(fiber.HeaderConnection, "keep-alive")
	c.Abandon() // keep the ctx alive for the async stream writer
	return c.SendStreamWriter(func(w *bufio.Writer) {
		defer s.sessions.Delete(reqID)
		idle := time.NewTimer(s.streamIdleTimeout)
		defer idle.Stop()
		for {
			f, timedOut := s.nextFrame(idle, ch)
			if timedOut {
				// The worker went silent mid-stream. Fail the request cleanly
				// (§7: a node_lost error event plus data: [DONE], so no client
				// ever hangs) rather than holding the goroutine, session and
				// client connection forever, and tell the worker to stop
				// generating.
				fmt.Fprintf(w, "data: {\"error\":{\"code\":\"node_lost\",\"message\":\"upstream idle timeout\"}}\n\n")
				fmt.Fprintf(w, "data: [DONE]\n\n")
				_ = w.Flush()
				s.recordAudit(ac, fiber.StatusGatewayTimeout, "upstream idle timeout")
				s.abortDispatch(node, reqID, "upstream idle timeout")
				return
			}
			switch f.Type {
			case protocol.FrameTypeChunk:
				ac.observeTTFT()
				payload := f.Payload
				if fwd, meta, foundUsage := protocol.HarvestSSE(payload, ac.dropUsageChunk); foundUsage || meta.Model != "" {
					if meta.HasUsage {
						ac.promptTokens = meta.Usage.PromptTokens
						ac.completionTokens = meta.Usage.CompletionTokens
					}
					if meta.Model != "" {
						ac.modelServed = meta.Model
					}
					payload = fwd
				}
				_, _ = w.Write(payload)
				if err := w.Flush(); err != nil {
					// Client disconnected mid-stream; record the audit as 502,
					// stop, and let the worker cancel the upstream request.
					s.recordAudit(ac, fiber.StatusBadGateway, "client disconnected")
					s.abortDispatch(node, reqID, "client disconnected")
					return
				}
			case protocol.FrameTypeEOF:
				s.recordAudit(ac, fiber.StatusOK, "")
				return
			case protocol.FrameTypeError:
				// A payload that is already an error object (e.g. the
				// node_lost goodbye) forwards verbatim; anything else is
				// wrapped as the message. Either way the stream ends with
				// data: [DONE] — a clean SSE termination per §7.
				if strings.HasPrefix(strings.TrimSpace(string(f.Payload)), `{"error"`) {
					fmt.Fprintf(w, "data: %s\n\n", string(f.Payload))
				} else {
					fmt.Fprintf(w, "data: {\"error\":{\"message\":%q}}\n\n", string(f.Payload))
				}
				fmt.Fprintf(w, "data: [DONE]\n\n")
				_ = w.Flush()
				s.recordAudit(ac, fiber.StatusBadGateway, string(f.Payload))
				return
			}
		}
	})
}

func (s *Server) bufferedResponse(c fiber.Ctx, reqID string, node *nodeEntry, ch chan *protocol.Frame, ac auditContext) error {
	defer s.sessions.Delete(reqID)
	var buf bytes.Buffer
	idle := time.NewTimer(s.streamIdleTimeout)
	defer idle.Stop()
	for {
		f, timedOut := s.nextFrame(idle, ch)
		if timedOut {
			s.recordAudit(ac, fiber.StatusGatewayTimeout, "upstream idle timeout")
			s.abortDispatch(node, reqID, "upstream idle timeout")
			return c.Status(fiber.StatusGatewayTimeout).JSON(fiber.Map{"error": fiber.Map{"message": "upstream idle timeout"}})
		}
		switch f.Type {
		case protocol.FrameTypeChunk:
			ac.observeTTFT()
			buf.Write(f.Payload)
		case protocol.FrameTypeEOF:
			c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			if meta := protocol.ParseResponseMeta(buf.Bytes()); meta.HasUsage || meta.Model != "" {
				if meta.HasUsage {
					ac.promptTokens = meta.Usage.PromptTokens
					ac.completionTokens = meta.Usage.CompletionTokens
				}
				if meta.Model != "" {
					ac.modelServed = meta.Model
				}
			}
			s.recordAudit(ac, fiber.StatusOK, "")
			return c.Status(fiber.StatusOK).Send(buf.Bytes())
		case protocol.FrameTypeError:
			s.recordAudit(ac, fiber.StatusBadGateway, string(f.Payload))
			return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": fiber.Map{"message": string(f.Payload)}})
		}
	}
}

func extractBearer(authz string) string {
	const prefix = "Bearer "
	if len(authz) > len(prefix) && strings.EqualFold(authz[:len(prefix)], prefix) {
		return authz[len(prefix):]
	}
	return ""
}

func isStream(body []byte) bool {
	var v struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return false
	}
	return v.Stream
}

// auditContext carries the data needed to record a request_audit_logs row,
// captured at dispatch and finalised on stream/buffer completion. Token
// counts and TTFT are harvested from the response as it crosses the router:
// from the engine's usage object (buffered) or the usage-only SSE chunk
// (streamed). modelServed starts as the dispatch target and is upgraded to
// the model the engine echoed back when the response carries one — the
// per-request ground truth. Endpoints whose engines report no usage (some
// audio forms) record zeros — best-effort by design.
type auditContext struct {
	apiKeyID string
	// keyName is the authenticated key's human-readable name, stamped at
	// dispatch so the dashboard reads "sciwand", not an 8-char id.
	keyName     string
	nodeID      string
	modelReq    string
	modelServed string
	start       time.Time
	streamed    bool
	// dropUsageChunk suppresses the engine's usage-only SSE event from the
	// client stream when the router injected the include_usage request the
	// client never made. When the client asked for usage itself, the chunk
	// passes through and is still harvested for the audit.
	dropUsageChunk bool
	// wasModelSwapped records the scorer's decision at dispatch: the chosen
	// node did not have the model resident and would need to activate it.
	wasModelSwapped  bool
	promptTokens     int
	completionTokens int
	ttftMs           int
}

// recordAudit writes the request's audit row. errorMessage is empty for
// successful requests and otherwise the exact reason the client received,
// so the dashboard's audit row always explains its own status. Successful
// completions also feed the scorer's measured per-node throughput — the
// WaitTime term's divisor.
func (s *Server) recordAudit(ac auditContext, status int, errorMessage string) {
	served := ac.modelServed
	if served == "" {
		served = ac.modelReq
	}
	// Metrics: every completion funnels through here, so the scrape shows
	// the fleet's real traffic — and the scheduler's evidence loop sees the
	// same rows the audit does.
	s.metrics.requests.add(served, 1)
	if status >= 400 {
		s.metrics.failures.add(served, 1)
	}
	if ac.wasModelSwapped {
		s.metrics.swaps.add(served, 1)
	}
	if status >= 200 && status < 300 && ac.completionTokens > 0 {
		s.metrics.tokens.add(served, int64(ac.completionTokens))
	}
	durationMs := int(time.Since(ac.start).Milliseconds())
	// Generation-active time ≈ total duration minus time to first token
	// (which covers queueing and prompt processing); completion tokens over
	// it is the node's generation rate for this model.
	if status >= 200 && status < 300 && ac.ttftMs > 0 {
		s.metrics.ttft.observe(float64(ac.ttftMs) / 1000)
		if ac.completionTokens > 0 {
			if genMs := durationMs - ac.ttftMs; genMs > 0 {
				s.nodes.stats.observeTPS(ac.nodeID, served, float64(ac.completionTokens)/float64(genMs)*1000)
			}
		}
	}
	if s.audit == nil {
		return
	}
	s.audit.Record(audit.Entry{
		APIKeyID:         ac.apiKeyID,
		KeyName:          ac.keyName,
		NodeID:           ac.nodeID,
		ModelRequested:   ac.modelReq,
		ModelServed:      served,
		ErrorMessage:     errorMessage,
		PromptTokens:     ac.promptTokens,
		CompletionTokens: ac.completionTokens,
		TTFTMs:           ac.ttftMs,
		TotalDurationMs:  durationMs,
		WasStreamed:      ac.streamed,
		WasModelSwapped:  ac.wasModelSwapped,
		StatusCode:       status,
	})
}

// observeTTFT stamps the time to first response byte, once per request;
// later calls are no-ops. ttftMs doubles as the seen-first-chunk flag: an
// observation always stamps at least 1 (Milliseconds() truncates a
// sub-millisecond first token to 0, which must stay distinguishable from
// "not observed yet").
func (ac *auditContext) observeTTFT() {
	if ac.ttftMs == 0 {
		ac.ttftMs = max(1, int(time.Since(ac.start).Milliseconds()))
	}
}

func tlsConfig(t config.TLSFiles) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("router: load server keypair: %w", err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	if t.CAFile != "" {
		caPEM, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, fmt.Errorf("router: load ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("router: no certs in ca file")
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}
