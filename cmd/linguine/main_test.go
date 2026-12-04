package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/store"
)

func TestAdminRevokeKeyRequiresID(t *testing.T) {
	err := adminRevokeKey("", nil)
	if err == nil || !strings.Contains(err.Error(), "--id is required") {
		t.Errorf("missing --id: got %v", err)
	}
}

func TestAdminRevokeEnrollmentRequiresID(t *testing.T) {
	err := adminRevokeEnrollment("", nil)
	if err == nil || !strings.Contains(err.Error(), "--id is required") {
		t.Errorf("missing --id: got %v", err)
	}
}

// The flag checks run before any store is opened, so these never touch a
// database.
func TestAdminCreateAliasRequiresFlags(t *testing.T) {
	if err := adminCreateAlias("", []string{}); err == nil {
		t.Error("create-alias without flags should error (--alias and --model are required)")
	}
	if err := adminCreateAlias("", []string{"--alias", "qwen"}); err == nil {
		t.Error("create-alias without --model should error")
	}
	if err := adminRemoveAlias("", []string{}); err == nil {
		t.Error("remove-alias without --alias should error")
	}
}

// tomlPath escapes a filesystem path for embedding in a TOML basic string:
// backslashes are escape characters there, so a Windows path (C:\Users\…)
// must have each doubled or the parser reads \U as a unicode escape.
func tomlPath(p string) string {
	return strings.ReplaceAll(p, `\`, `\\`)
}

// TestAdminAliasLifecycle drives create/list/remove against a temporary
// database and checks the mapping appears, round-trips, and disappears.
func TestAdminAliasLifecycle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cli-alias.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	configPath := filepath.Join(dir, "router.toml")
	if err := os.WriteFile(configPath, []byte("[db]\npath = \""+tomlPath(dbPath)+"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if err := adminCreateAlias(configPath, []string{"--alias", "qwen-flash", "--model", "/models/qwen"}); err != nil {
		t.Fatalf("create-alias: %v", err)
	}
	// A duplicate errors loudly...
	if err := adminCreateAlias(configPath, []string{"--alias", "qwen-flash", "--model", "/other"}); err == nil {
		t.Error("duplicate create-alias should error")
	}
	// ...an invalid alias charset too...
	if err := adminCreateAlias(configPath, []string{"--alias", "/models/qwen", "--model", "x"}); err == nil {
		t.Error("path-like alias should error")
	}
	// ...and list shows the mapping.
	if err := adminListAliases(configPath); err != nil {
		t.Fatalf("list-aliases: %v", err)
	}
	if err := adminRemoveAlias(configPath, []string{"--alias", "qwen-flash"}); err != nil {
		t.Fatalf("remove-alias: %v", err)
	}
	if err := adminRemoveAlias(configPath, []string{"--alias", "qwen-flash"}); err == nil {
		t.Error("removing a removed alias should error")
	}
}

// TestAdminRevokeEnrollmentRevokesToken drives the CLI against a temporary
// database and checks the token's row is flipped to revoked — and that an
// unknown id errors rather than pretending to succeed.
func TestAdminRevokeEnrollmentRevokesToken(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cli-test.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	repo := auth.NewEnrollmentRepo(st.DB(), auth.NewRandomSigner())
	et, _, err := repo.Create(context.Background(), "node-cli", 0)
	if err != nil {
		t.Fatalf("create enrollment: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	configPath := filepath.Join(dir, "router.toml")
	if err := os.WriteFile(configPath, []byte("[db]\npath = \""+tomlPath(dbPath)+"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if err := adminRevokeEnrollment(configPath, []string{"--id", et.ID}); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	st2, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	var status string
	if err := st2.DB().QueryRow(`SELECT status FROM node_enrollment_tokens WHERE id = ?`, et.ID).Scan(&status); err != nil {
		t.Fatalf("query token: %v", err)
	}
	if status != "revoked" {
		t.Errorf("token status: got %q, want revoked", status)
	}

	if err := adminRevokeEnrollment(configPath, []string{"--id", "no-such-token"}); err == nil {
		t.Error("revoking an unknown token should error")
	}
}

func TestPrintVersion(t *testing.T) {
	var buf strings.Builder
	printVersion(&buf)
	if got := strings.TrimSpace(buf.String()); got != version {
		t.Errorf("printVersion = %q, want %q", got, version)
	}
}
