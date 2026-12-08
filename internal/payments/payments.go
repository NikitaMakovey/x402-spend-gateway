// Package payments holds the money-moving step of the `exact` flow that must
// be atomic: Reserve creates the intent, the ledger hold, the EIP-3009 nonce
// and validity window, and the accepted requirement in the caller's
// transaction. The nonce is committed before anything is signed (I3); the
// window is computed by the gateway, never taken from the seller (I11).
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ValidAfterSkew backdates validAfter, so a chain whose clock is slightly
// behind the gateway's still accepts the authorization immediately (EIP-3009
// requires block.timestamp > validAfter).
const ValidAfterSkew = 60 * time.Second

// ReserveRequest describes a payment the policy accepted.
type ReserveRequest struct {
	AgentID     uuid.UUID
	Wallet      common.Address
	ResourceURL string
	Origin      string
	Choice      requirements.Choice
	// Resource and Extensions come from the seller's PAYMENT-REQUIRED and are
	// echoed in the PaymentPayload.
	Resource   *types.ResourceInfo
	Extensions map[string]any
	Now        time.Time
}

// Reservation is the result of Reserve.
type Reservation struct {
	Intent        intents.Intent
	Authorization intents.Authorization
}

// Reserve, in tx: creates the intent and moves it to authorized, holds the
// amount on the wallet (ledger.ErrInsufficientFunds if it cannot), records a
// fresh random nonce with validAfter = now - ValidAfterSkew and validBefore =
// now + Choice.Window, and stores the accepted requirement.
func Reserve(ctx context.Context, tx pgx.Tx, r ReserveRequest) (Reservation, error) {
	if r.Choice.Window <= 0 {
		return Reservation{}, errors.New("payments: empty validity window")
	}
	in, err := intents.Create(ctx, tx, intents.New{
		AgentID:     r.AgentID,
		ResourceURL: r.ResourceURL,
		Origin:      r.Origin,
		Scheme:      r.Choice.Requirement.Scheme,
		Network:     r.Choice.Requirement.Network,
		Asset:       r.Choice.Token,
		PayTo:       r.Choice.PayTo,
		Amount:      r.Choice.Amount,
	})
	if err != nil {
		return Reservation{}, err
	}
	if err := intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
		return Reservation{}, err
	}
	in.State = intents.StateAuthorized

	if _, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
		IntentID: in.ID,
		AgentID:  r.AgentID,
		Wallet:   r.Wallet,
		Asset:    ledger.Asset{Network: in.Network, Token: in.Asset},
		Amount:   in.Amount,
	}); err != nil {
		return Reservation{}, err
	}

	nonce, err := intents.NewNonce()
	if err != nil {
		return Reservation{}, err
	}
	auth := intents.Authorization{
		IntentID:    in.ID,
		From:        r.Wallet,
		Nonce:       nonce,
		ValidAfter:  max(0, r.Now.Add(-ValidAfterSkew).Unix()),
		ValidBefore: r.Now.Add(r.Choice.Window).Unix(),
	}
	if err := intents.RecordAuthorization(ctx, tx, auth); err != nil {
		return Reservation{}, err
	}
	if err := recordRequirement(ctx, tx, in.ID, r.Choice.Requirement, r.Resource, r.Extensions); err != nil {
		return Reservation{}, err
	}
	return Reservation{Intent: in, Authorization: auth}, nil
}

func recordRequirement(ctx context.Context, tx pgx.Tx, intentID uuid.UUID,
	accepted types.PaymentRequirements, resource *types.ResourceInfo, extensions map[string]any,
) error {
	acc, err := json.Marshal(accepted)
	if err != nil {
		return fmt.Errorf("payments: encode accepted: %w", err)
	}
	var res, ext []byte
	if resource != nil {
		if res, err = json.Marshal(resource); err != nil {
			return fmt.Errorf("payments: encode resource: %w", err)
		}
	}
	if extensions != nil {
		if ext, err = json.Marshal(extensions); err != nil {
			return fmt.Errorf("payments: encode extensions: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO intent_requirements (intent_id, accepted, resource, extensions)
		VALUES ($1, $2, $3, $4)`, intentID, acc, res, ext); err != nil {
		return fmt.Errorf("payments: record requirement: %w", err)
	}
	return nil
}

// Accepted is the stored requirement of an intent.
type Accepted struct {
	Requirement types.PaymentRequirements
	Resource    *types.ResourceInfo
	Extensions  map[string]any
}

// LoadAccepted reads the requirement stored by Reserve.
func LoadAccepted(ctx context.Context, q store.DBTX, intentID uuid.UUID) (Accepted, error) {
	var acc, res, ext []byte
	err := q.QueryRow(ctx, `
		SELECT accepted, resource, extensions FROM intent_requirements WHERE intent_id = $1`,
		intentID).Scan(&acc, &res, &ext)
	if errors.Is(err, pgx.ErrNoRows) {
		return Accepted{}, intents.ErrNotFound
	}
	if err != nil {
		return Accepted{}, fmt.Errorf("payments: load requirement: %w", err)
	}
	var a Accepted
	if err := json.Unmarshal(acc, &a.Requirement); err != nil {
		return Accepted{}, fmt.Errorf("payments: decode accepted: %w", err)
	}
	if res != nil {
		a.Resource = new(types.ResourceInfo)
		if err := json.Unmarshal(res, a.Resource); err != nil {
			return Accepted{}, fmt.Errorf("payments: decode resource: %w", err)
		}
	}
	if ext != nil {
		if err := json.Unmarshal(ext, &a.Extensions); err != nil {
			return Accepted{}, fmt.Errorf("payments: decode extensions: %w", err)
		}
	}
	return a, nil
}

// SettlementRef is the ledger external_ref of a settled EIP-3009
// authorization: one (chain, payer, nonce) can be posted once (I5).
func SettlementRef(chainID *big.Int, from common.Address, nonce [32]byte) string {
	return fmt.Sprintf("eip3009:%s:%s:0x%x", chainID, strings.ToLower(from.Hex()), nonce)
}

// Origin is the counterparty of a resource URL: lower-case scheme://host[:port],
// with the scheme's default port dropped.
func Origin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host
}
