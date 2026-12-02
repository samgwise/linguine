package admin

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/store"
)

// newTrustProxyServer builds a dashboard on a fresh database with the given
// TrustProxy setting, started for real on a loopback listener so requests
// arrive over an actual TCP connection.
func newTrustProxyServer(t *testing.T, trustProxy bool) (*Server, *store.Store, net.Listener) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "trustproxy-test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Deps{
		Keys:          auth.NewAPIKeyRepo(st.DB()),
		Audit:         audit.NewRepo(st.DB(), 64),
		Listen:        "127.0.0.1:0",
		SessionSecret: []byte(testSecret),
		TrustProxy:    trustProxy,
	})
	ln, err := srv.Start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown() })
	return srv, st, ln
}

// postLogin attempts a login (which fails — no keys exist) while carrying an
// X-Forwarded-For header, so a login_failed audit event is recorded with
// whatever client address the dashboard resolved.
func postLogin(t *testing.T, ln net.Listener, forwardedFor string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+ln.Addr().String()+"/admin/login", strings.NewReader("password=wrong"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
}

// lastLoginRemoteIP returns the remote_ip of the most recent login_failed
// audit event.
func lastLoginRemoteIP(t *testing.T, st *store.Store) string {
	t.Helper()
	var ip string
	err := st.DB().QueryRow(
		`SELECT remote_ip FROM admin_audit_logs WHERE event = 'login_failed' ORDER BY id DESC LIMIT 1`).Scan(&ip)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	return ip
}

// TestTrustProxyHonoursForwardedFor checks that a loopback reverse proxy's
// X-Forwarded-For header drives c.IP() — and therefore login throttling and
// the audit log's remote_ip — when trust_proxy is enabled.
func TestTrustProxyHonoursForwardedFor(t *testing.T) {
	_, st, ln := newTrustProxyServer(t, true)
	postLogin(t, ln, "203.0.113.7")
	if got := lastLoginRemoteIP(t, st); got != "203.0.113.7" {
		t.Errorf("remote_ip with trust_proxy: got %q, want %q", got, "203.0.113.7")
	}
}

// TestWithoutTrustProxyIPIsDirectPeer checks the default: X-Forwarded-For is
// ignored and the audit sees the direct (loopback) peer address — a client
// cannot spoof its address while trust_proxy is off.
func TestWithoutTrustProxyIPIsDirectPeer(t *testing.T) {
	_, st, ln := newTrustProxyServer(t, false)
	postLogin(t, ln, "203.0.113.7")
	got := lastLoginRemoteIP(t, st)
	if got == "203.0.113.7" {
		t.Error("remote_ip must not come from X-Forwarded-For without trust_proxy")
	}
	if !strings.HasPrefix(got, "127.0.0.1") {
		t.Errorf("remote_ip without trust_proxy: got %q, want the loopback peer", got)
	}
}

// TestLoginLimiterEvictsExpiredBuckets checks that the limiter's per-IP map
// sheds expired windows instead of growing without bound.
func TestLoginLimiterEvictsExpiredBuckets(t *testing.T) {
	l := newLoginLimiter(3, 10*time.Millisecond)
	if !l.Allow("1.1.1.1") || !l.Allow("1.1.1.2") {
		t.Fatal("fresh IPs should be allowed")
	}
	time.Sleep(30 * time.Millisecond) // let the first window expire
	if !l.Allow("2.2.2.2") {
		t.Fatal("fresh IP after expiry should be allowed")
	}
	if n := len(l.hits); n != 1 {
		t.Errorf("buckets after expiry: got %d, want 1", n)
	}
	// A window restart resets an IP's count — the first Allow of a fresh
	// window is within the limit again.
	if !l.Allow("1.1.1.1") {
		t.Error("first attempt of a fresh window should be allowed")
	}
}
