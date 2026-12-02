package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/store"
)

func newAuthTestDB(t *testing.T) *sql.DB {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "auth-test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.DB()
}

func TestGenerateAPIKeyUniqueWithPrefix(t *testing.T) {
	a := GenerateAPIKey()
	b := GenerateAPIKey()
	if a == b {
		t.Error("generated keys are not unique")
	}
	if got := PrefixOf(a); got == "" || len(got) > keyPrefixLen {
		t.Errorf("prefix: got %q", got)
	}
	if a[:len(PrefixOf(a))] != PrefixOf(a) {
		t.Error("prefix is not a leading slice of the raw key")
	}
}

func TestHashAndVerifyAPIKey(t *testing.T) {
	raw := GenerateAPIKey()
	hash, err := HashAPIKey(raw)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	ok, err := VerifyAPIKey(raw, hash)
	if err != nil || !ok {
		t.Errorf("verify correct key: ok=%v err=%v", ok, err)
	}
	ok, err = VerifyAPIKey("sk-mesh-wrongvalue", hash)
	if err != nil {
		t.Fatalf("verify wrong key: %v", err)
	}
	if ok {
		t.Error("wrong key should not verify")
	}
}

func TestVerifyAPIKeyMalformed(t *testing.T) {
	ok, err := VerifyAPIKey("whatever", "not-a-hash")
	if ok {
		t.Error("malformed hash should not verify")
	}
	if err == nil {
		t.Error("malformed hash should return an error")
	}
}

func TestAPIKeyRepoRoundTrip(t *testing.T) {
	repo := NewAPIKeyRepo(newAuthTestDB(t))
	raw := GenerateAPIKey()
	ak, err := repo.Create(context.Background(), "test-key", raw, "client")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if ak.ID == "" || ak.Prefix == "" {
		t.Fatalf("missing id/prefix: %+v", ak)
	}
	got, err := repo.Verify(context.Background(), raw)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.ID != ak.ID {
		t.Errorf("id: got %q want %q", got.ID, ak.ID)
	}
}

func TestAPIKeyRepoRejectsUnknown(t *testing.T) {
	repo := NewAPIKeyRepo(newAuthTestDB(t))
	if _, err := repo.Verify(context.Background(), GenerateAPIKey()); !errors.Is(err, ErrInvalidAPIKey) {
		t.Errorf("unknown key: got %v, want ErrInvalidAPIKey", err)
	}
}

func TestAPIKeyRepoRevoked(t *testing.T) {
	db := newAuthTestDB(t)
	repo := NewAPIKeyRepo(db)
	raw := GenerateAPIKey()
	ak, _ := repo.Create(context.Background(), "k", raw, "client")
	if _, err := db.Exec(`UPDATE api_keys SET status = 'revoked' WHERE id = ?`, ak.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := repo.Verify(context.Background(), raw); err == nil {
		t.Error("revoked key should not verify")
	}
}

func TestAPIKeyRepoRevoke(t *testing.T) {
	repo := NewAPIKeyRepo(newAuthTestDB(t))
	raw := GenerateAPIKey()
	ak, err := repo.Create(context.Background(), "k", raw, "client")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := repo.Revoke(context.Background(), ak.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := repo.Verify(context.Background(), raw); err == nil {
		t.Error("revoked key should not verify")
	}
	if ok, err := repo.ActiveByID(context.Background(), ak.ID); err != nil || ok {
		t.Errorf("ActiveByID after revoke: ok=%v err=%v", ok, err)
	}
}

func TestAPIKeyRepoListNewestFirst(t *testing.T) {
	repo := NewAPIKeyRepo(newAuthTestDB(t))
	ctx := context.Background()
	a, err := repo.Create(ctx, "first", GenerateAPIKey(), "client")
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	b, err := repo.Create(ctx, "second", GenerateAPIKey(), "client")
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	keys, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("list: got %d keys, want 2", len(keys))
	}
	if keys[0].ID != b.ID || keys[1].ID != a.ID {
		t.Errorf("list order: got %q, %q; want newest (%q) first", keys[0].ID, keys[1].ID, b.ID)
	}
	byID := map[string]APIKey{keys[0].ID: keys[0], keys[1].ID: keys[1]}
	for _, id := range []string{a.ID, b.ID} {
		k := byID[id]
		if k.Status != "active" || k.Role != "client" || k.Prefix == "" || k.Name == "" {
			t.Errorf("key %s: unexpected fields: %+v", id, k)
		}
		if k.CreatedAt.IsZero() {
			t.Errorf("key %s: CreatedAt not populated", id)
		}
	}
}

func TestAPIKeyRepoRevokeUnknownID(t *testing.T) {
	repo := NewAPIKeyRepo(newAuthTestDB(t))
	if err := repo.Revoke(context.Background(), "00000000-0000-0000-0000-000000000000"); err == nil {
		t.Error("revoking an unknown key id should error")
	}
}

func TestAPIKeyRepoExpired(t *testing.T) {
	db := newAuthTestDB(t)
	repo := NewAPIKeyRepo(db)
	raw := GenerateAPIKey()
	ak, _ := repo.Create(context.Background(), "k", raw, "client")
	if _, err := db.Exec(`UPDATE api_keys SET expires_at = ? WHERE id = ?`,
		time.Now().Add(-time.Hour).UTC(), ak.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := repo.Verify(context.Background(), raw); err == nil {
		t.Error("expired key should not verify")
	}
}
