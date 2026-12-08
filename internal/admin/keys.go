package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// KeyPrefix marks admin keys ("sga_"), next to the agents' "sgk_".
const KeyPrefix = "sga_"

// Key is a row of admin_keys.
type Key struct {
	ID        uuid.UUID
	Name      string
	CreatedAt time.Time
	RevokedAt *time.Time
}

// Errors.
var (
	ErrKeyNotFound  = errors.New("admin: key not found")
	ErrKeyDuplicate = errors.New("admin: an unrevoked key with this name already exists")
)

// HashKey hashes an admin key for storage and lookup (keys are 256-bit
// random, so SHA-256 suffices, as for agent keys).
func HashKey(key string) [32]byte { return sha256.Sum256([]byte(key)) }

// CreateKey registers an operator key and returns it; only its hash is
// stored. The name must not belong to another unrevoked key.
func CreateKey(ctx context.Context, q store.DBTX, name string) (Key, string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Key{}, "", fmt.Errorf("admin: generate key: %w", err)
	}
	secret := KeyPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	hash := HashKey(secret)
	k := Key{Name: name}
	err := q.QueryRow(ctx, `
		INSERT INTO admin_keys (name, key_hash) VALUES ($1, $2) RETURNING id, created_at`,
		name, hash[:]).Scan(&k.ID, &k.CreatedAt)
	if store.IsConstraint(err, store.CodeUniqueViolation, "") {
		return Key{}, "", ErrKeyDuplicate
	}
	if err != nil {
		return Key{}, "", fmt.Errorf("admin: create key: %w", err)
	}
	return k, secret, nil
}

// KeyByHash returns the unrevoked key with this hash.
func KeyByHash(ctx context.Context, q store.DBTX, hash [32]byte) (Key, error) {
	var k Key
	err := q.QueryRow(ctx, `
		SELECT id, name, created_at, revoked_at FROM admin_keys
		WHERE key_hash = $1 AND revoked_at IS NULL`, hash[:]).Scan(&k.ID, &k.Name, &k.CreatedAt, &k.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrKeyNotFound
	}
	if err != nil {
		return Key{}, fmt.Errorf("admin: key: %w", err)
	}
	return k, nil
}

// RevokeKey revokes the unrevoked key with this name (ErrKeyNotFound if
// there is none). It stops working at once; the row stays for the audit
// trail (decided_by and created_by name it), and the name can be given to a
// new key.
func RevokeKey(ctx context.Context, q store.DBTX, name string) error {
	tag, err := q.Exec(ctx, `UPDATE admin_keys SET revoked_at = now() WHERE name = $1 AND revoked_at IS NULL`, name)
	if err != nil {
		return fmt.Errorf("admin: revoke key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// ListKeys returns every admin key, revoked ones included, oldest first.
func ListKeys(ctx context.Context, q store.DBTX) ([]Key, error) {
	rows, err := q.Query(ctx, `SELECT id, name, created_at, revoked_at FROM admin_keys ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("admin: list keys: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Key, error) {
		var k Key
		err := row.Scan(&k.ID, &k.Name, &k.CreatedAt, &k.RevokedAt)
		return k, err
	})
}
