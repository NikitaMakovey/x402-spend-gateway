package ledger_test

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// The gateway places the hold, moves the intent to authorized and records the
// nonce in one database transaction (I3: the nonce exists before anything is
// signed, and never without a hold). The hold debits held:{agent} and credits
// the agent's own wallet for exactly the intent's amount; the database checks
// that at COMMIT. payments.Reserve does all of this for the gateway.
func ExampleHold() {
	ctx := context.Background()
	pool, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	var (
		agentID = uuid.MustParse("6f1c6a3e-1d2b-4c3a-9e8f-0a1b2c3d4e5f")
		wallet  = common.HexToAddress("0x1111111111111111111111111111111111111111")
		usdc    = ledger.Asset{Network: "eip155:80002", Token: common.HexToAddress("0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582")}
	)
	err = store.InTx(ctx, pool, func(tx pgx.Tx) error {
		in, err := intents.Create(ctx, tx, intents.New{
			AgentID: agentID, ResourceURL: "https://seller.example/report", Origin: "https://seller.example",
			Scheme: "exact", Network: usdc.Network, Asset: usdc.Token,
			PayTo: common.HexToAddress("0x2222222222222222222222222222222222222222"), Amount: big.NewInt(10_000),
		})
		if err != nil {
			return err
		}
		if _, err := ledger.Hold(ctx, tx, ledger.HoldRequest{
			IntentID: in.ID, AgentID: agentID, Wallet: wallet, Asset: usdc, Amount: in.Amount,
		}); err != nil {
			return err // e.g. ledger.ErrInsufficientFunds
		}
		nonce, err := intents.NewNonce()
		if err != nil {
			return err
		}
		if err := intents.RecordAuthorization(ctx, tx, intents.Authorization{
			IntentID: in.ID, From: wallet, Nonce: nonce, ValidAfter: 0, ValidBefore: 1_800_000_000,
		}); err != nil {
			return err
		}
		return intents.Transition(ctx, tx, in.ID, intents.StateCreated, intents.StateAuthorized)
	})
	if err != nil {
		log.Fatal(err)
	}
	available, _ := ledger.Available(ctx, pool, wallet, usdc)
	held, _ := ledger.Held(ctx, pool, agentID, usdc)
	fmt.Println("available", available, "held", held)
}

// Once authorizationState(from, nonce) is true at a finalized block, the
// finality poller posts the hold and settles the intent atomically (the
// database refuses one without the other). The external_ref is the onchain
// evidence, built by payments.SettlementRef, so one transfer can settle only
// one intent (I5).
func ExamplePost() {
	ctx := context.Background()
	pool, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	in, err := intents.Get(ctx, pool, uuid.MustParse(os.Getenv("INTENT_ID")))
	if err != nil {
		log.Fatal(err)
	}
	auth, err := intents.GetAuthorization(ctx, pool, in.ID)
	if err != nil {
		log.Fatal(err)
	}
	chainID, err := evm.GetEvmChainId(in.Network)
	if err != nil {
		log.Fatal(err)
	}
	err = store.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := ledger.Post(ctx, tx, ledger.PostRequest{
			IntentID:    in.ID,
			Origin:      in.Origin,
			ExternalRef: payments.SettlementRef(chainID, auth.From, auth.Nonce), // eip3009:80002:0xabc…:0x01…
		}); err != nil {
			return err // ledger.ErrAlreadyVoided can never be followed by a post (I12)
		}
		return intents.Transition(ctx, tx, in.ID, in.State, intents.StateSettled)
	})
	if err != nil {
		log.Fatal(err)
	}
}
