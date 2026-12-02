package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"
)

const (
	keyLabel       = "sk-mesh-"
	keyRandomBytes = 24
	keyPrefixLen   = 16 // leading chars stored for prefix lookup
	defaultKeyRole = "client"

	argonTime    uint32 = 1
	argonMemory  uint32 = 64 * 1024 // 64 MiB
	argonThreads uint8  = 1
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16
)

// ErrInvalidAPIKey is returned when a bearer token does not match a valid,
// active, unexpired API key.
var ErrInvalidAPIKey = errors.New("auth: invalid api key")

// APIKey is a resolved ingress credential. The raw key is never stored.
type APIKey struct {
	ID        string
	Name      string
	Prefix    string
	Role      string
	Status    string
	ExpiresAt sql.NullTime
	CreatedAt time.Time
}

// GenerateAPIKey returns a fresh raw API key. It is shown once to the operator
// and never persisted.
func GenerateAPIKey() string {
	b := make([]byte, keyRandomBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic(fmt.Sprintf("auth: read random: %v", err))
	}
	return keyLabel + base64.RawURLEncoding.EncodeToString(b)
}

// PrefixOf returns the leading characters used for prefix lookup.
func PrefixOf(raw string) string {
	if len(raw) < keyPrefixLen {
		return raw
	}
	return raw[:keyPrefixLen]
}

// HashAPIKey returns a PHC-format argon2id hash of the raw key.
func HashAPIKey(raw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("auth: read salt: %w", err)
	}
	hash := argon2.IDKey([]byte(raw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return phcEncode(salt, hash), nil
}

// VerifyAPIKey reports whether raw matches the PHC-format hash, compared in
// constant time over the derived hash.
func VerifyAPIKey(raw, encoded string) (bool, error) {
	salt, hash, p, err := phcDecode(encoded)
	if err != nil {
		return false, err
	}
	other := argon2.IDKey([]byte(raw), salt, p.time, p.memory, p.threads, uint32(len(hash)))
	return subtle.ConstantTimeCompare(hash, other) == 1, nil
}

func phcEncode(salt, hash []byte) string {
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash))
}

type argonParams struct {
	memory  uint32
	time    uint32
	threads uint8
}

func phcDecode(encoded string) (salt, hash []byte, p argonParams, err error) {
	parts := strings.Split(encoded, "$")
	// Expect ["", "argon2id", "v=19", "m=..,t=..,p=..", "salt", "hash"].
	if len(parts) != 6 || parts[1] != "argon2id" {
		return nil, nil, p, errors.New("auth: not an argon2id hash")
	}
	for _, kv := range strings.Split(parts[3], ",") {
		eq := strings.SplitN(kv, "=", 2)
		if len(eq) != 2 {
			continue
		}
		switch eq[0] {
		case "m":
			v, _ := strconv.ParseUint(eq[1], 10, 32)
			p.memory = uint32(v)
		case "t":
			v, _ := strconv.ParseUint(eq[1], 10, 32)
			p.time = uint32(v)
		case "p":
			v, _ := strconv.ParseUint(eq[1], 10, 8)
			p.threads = uint8(v)
		}
	}
	if p.memory == 0 || p.time == 0 || p.threads == 0 {
		return nil, nil, p, errors.New("auth: invalid argon2id parameters")
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return nil, nil, p, fmt.Errorf("auth: decode salt: %w", err)
	}
	hash, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return nil, nil, p, fmt.Errorf("auth: decode hash: %w", err)
	}
	return salt, hash, p, nil
}

// APIKeyRepo maps ingress credentials to the api_keys table.
type APIKeyRepo struct {
	db *sql.DB
}

// NewAPIKeyRepo wraps a database connection for API key storage.
func NewAPIKeyRepo(db *sql.DB) *APIKeyRepo { return &APIKeyRepo{db: db} }

// Create hashes raw, stores a new api_keys row with the given role, and
// returns the record. The role is part of the single INSERT so a crash can
// never leave a key with its default role instead of the intended one.
func (r *APIKeyRepo) Create(ctx context.Context, name, raw, role string) (*APIKey, error) {
	if role == "" {
		role = defaultKeyRole
	}
	hash, err := HashAPIKey(raw)
	if err != nil {
		return nil, err
	}
	ak := &APIKey{
		ID:     uuid.NewString(),
		Name:   name,
		Prefix: PrefixOf(raw),
		Role:   role,
		Status: "active",
	}
	// Timestamps are written explicitly: SQLite's CURRENT_TIMESTAMP has
	// second granularity, which would make same-second creations tie on
	// created_at and scramble newest-first ordering (ids are random UUIDs).
	now := time.Now().UTC()
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO api_keys (id, name, token_hash, prefix, role, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ak.ID, ak.Name, hash, ak.Prefix, ak.Role, ak.Status, now, now)
	if err != nil {
		return nil, fmt.Errorf("auth: insert api key: %w", err)
	}
	return ak, nil
}

// List returns every API key, newest first, for the admin key-management
// page. It never exposes token hashes or raw keys.
func (r *APIKeyRepo) List(ctx context.Context) ([]APIKey, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, name, prefix, role, status, expires_at, created_at FROM api_keys ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("auth: list api keys: %w", err)
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var ak APIKey
		if err := rows.Scan(&ak.ID, &ak.Name, &ak.Prefix, &ak.Role, &ak.Status, &ak.ExpiresAt, &ak.CreatedAt); err != nil {
			return nil, fmt.Errorf("auth: scan api key: %w", err)
		}
		out = append(out, ak)
	}
	return out, rows.Err()
}

// Verify resolves a bearer token to a valid (active, unexpired) API key. It
// narrows candidates by prefix, then argon2-verifies each in constant time.
func (r *APIKeyRepo) Verify(ctx context.Context, bearer string) (*APIKey, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, name, prefix, role, status, expires_at, token_hash FROM api_keys WHERE prefix = ?`,
		PrefixOf(bearer))
	if err != nil {
		return nil, fmt.Errorf("auth: query api keys: %w", err)
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var ak APIKey
		var hash string
		if err := rows.Scan(&ak.ID, &ak.Name, &ak.Prefix, &ak.Role, &ak.Status, &ak.ExpiresAt, &hash); err != nil {
			return nil, fmt.Errorf("auth: scan api key: %w", err)
		}
		if ak.Status != "active" {
			continue
		}
		if ak.ExpiresAt.Valid && ak.ExpiresAt.Time.Before(now) {
			continue
		}
		ok, vErr := VerifyAPIKey(bearer, hash)
		if vErr != nil {
			return nil, vErr
		}
		if ok {
			return &ak, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("auth: iterate api keys: %w", err)
	}
	return nil, ErrInvalidAPIKey
}

// Revoke flips a key's status to 'revoked' so Verify and ActiveByID reject it
// immediately — /v1 bearer tokens fail on their next use, and admin dashboard
// sessions die on their next request (requireSession re-checks ActiveByID).
// Revoking is idempotent; it errors only when no key exists with the given id.
func (r *APIKeyRepo) Revoke(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET status = 'revoked', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("auth: revoke api key: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("auth: revoke api key: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("auth: no api key with id %s", id)
	}
	return nil
}

// ActiveByID reports whether the api key id is present, active and unexpired.
// It lets the admin dashboard re-verify a session's key on every request so
// that revoking or expiring an admin key kills its outstanding sessions
// immediately, rather than waiting for the signed cookie to expire.
func (r *APIKeyRepo) ActiveByID(ctx context.Context, id string) (bool, error) {
	var status string
	var expiresAt sql.NullTime
	err := r.db.QueryRowContext(ctx,
		`SELECT status, expires_at FROM api_keys WHERE id = ?`, id).Scan(&status, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auth: query api key by id: %w", err)
	}
	if status != "active" {
		return false, nil
	}
	if expiresAt.Valid && expiresAt.Time.Before(time.Now()) {
		return false, nil
	}
	return true, nil
}
