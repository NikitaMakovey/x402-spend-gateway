// Package agents stores the agents that pay through the gateway: their API key
// hash and the wallet they sign from.
package agents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// Status of an agent.
type Status string

// Agent statuses.
const (
	StatusActive   Status = "active"
	StatusDisabled Status = "disabled"
)

// Agent is a row of the agents table.
type Agent struct {
	ID     uuid.UUID
	Name   string
	Wallet common.Address
	Status Status
	// APIKeyHash is the stored SHA-256 of the agent's API key.
	APIKeyHash [32]byte
	CreatedAt  time.Time
}

// Errors.
var (
	ErrNotFound  = errors.New("agents: not found")
	ErrDuplicate = errors.New("agents: API key or wallet already registered")
)

// APIKeyPrefix marks gateway agent keys so they are easy to spot in logs and
// secret scanners.
const APIKeyPrefix = "sgk_"

// NewAPIKey returns a random API key (256 bits of entropy) and its hash. Only
// the hash is stored.
func NewAPIKey() (key string, hash [32]byte, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", hash, fmt.Errorf("agents: generate key: %w", err)
	}
	key = APIKeyPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	return key, HashAPIKey(key), nil
}

// HashAPIKey hashes an API key for storage and lookup. Keys are random, so
// SHA-256 is sufficient; a password KDF would only slow every request down.
func HashAPIKey(key string) [32]byte {
	return sha256.Sum256([]byte(key))
}

// Create registers an active agent.
func Create(ctx context.Context, q store.DBTX, name string, apiKeyHash [32]byte, wallet common.Address) (Agent, error) {
	a := Agent{Name: name, Wallet: wallet, Status: StatusActive, APIKeyHash: apiKeyHash}
	err := q.QueryRow(ctx, `
		INSERT INTO agents (name, api_key_hash, wallet_address)
		VALUES ($1, $2, $3)
		RETURNING id, created_at`,
		name, apiKeyHash[:], wallet.Bytes(),
	).Scan(&a.ID, &a.CreatedAt)
	if store.IsConstraint(err, store.CodeUniqueViolation, "") {
		return Agent{}, ErrDuplicate
	}
	if err != nil {
		return Agent{}, fmt.Errorf("agents: create: %w", err)
	}
	return a, nil
}

// ByAPIKeyHash returns the agent owning the key, whatever its status; callers
// must check Status.
func ByAPIKeyHash(ctx context.Context, q store.DBTX, hash [32]byte) (Agent, error) {
	return scanOne(q.QueryRow(ctx, selectAgent+` WHERE api_key_hash = $1`, hash[:]))
}

// Get returns an agent by id.
func Get(ctx context.Context, q store.DBTX, id uuid.UUID) (Agent, error) {
	return scanOne(q.QueryRow(ctx, selectAgent+` WHERE id = $1`, id))
}

const selectAgent = `SELECT id, name, wallet_address, status, api_key_hash, created_at FROM agents`

func scanOne(row pgx.Row) (Agent, error) {
	var (
		a            Agent
		wallet, hash []byte
	)
	err := row.Scan(&a.ID, &a.Name, &wallet, &a.Status, &hash, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("agents: get: %w", err)
	}
	a.Wallet = common.BytesToAddress(wallet)
	copy(a.APIKeyHash[:], hash)
	return a, nil
}

// SetStatus enables or disables an agent.
func SetStatus(ctx context.Context, q store.DBTX, id uuid.UUID, status Status) error {
	tag, err := q.Exec(ctx, `UPDATE agents SET status = $2 WHERE id = $1`, id, status)
	if err != nil {
		return fmt.Errorf("agents: set status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateKey replaces the agent's API key hash. The old key stops working at
// once.
func RotateKey(ctx context.Context, q store.DBTX, id uuid.UUID, apiKeyHash [32]byte) error {
	tag, err := q.Exec(ctx, `UPDATE agents SET api_key_hash = $2 WHERE id = $1`, id, apiKeyHash[:])
	if store.IsConstraint(err, store.CodeUniqueViolation, "") {
		return ErrDuplicate
	}
	if err != nil {
		return fmt.Errorf("agents: rotate key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
