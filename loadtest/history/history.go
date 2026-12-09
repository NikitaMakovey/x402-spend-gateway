// Package history gives load-test wallets a ledger history, so benchmarks
// can measure a long-lived wallet instead of a fresh one.
//
// Since migration 00008 a hold reads the wallet's balance from the
// ledger_account_balances projection (one row, kept by a trigger), so its
// cost should not grow with history; before it, a hold summed every entry
// of the wallet. A fresh wallet would hide a regression: Prefill adds n
// one-unit deposits ("fund" postings, two entries each) to a wallet whose
// accounts already exist, through the ledger tables and their triggers
// (balanced per transaction, append-only, projection updated).
package history

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
)

// batch is the number of postings per database transaction.
const batch = 50_000

// Prefill adds n fund postings of one unit to wallet's account for asset;
// tag makes their external_ref unique. The wallet must have been funded
// once (its account and equity:funding exist). It analyzes ledger_entries
// afterwards, so the planner sees the new rows as it would in production.
func Prefill(ctx context.Context, pool *pgxpool.Pool, wallet common.Address, asset ledger.Asset, n int, tag string) error {
	for done := 0; done < n; done += batch {
		size := min(batch, n-done)
		ct, err := pool.Exec(ctx, `
			WITH acct AS (
				SELECT (SELECT id FROM ledger_accounts WHERE code = $1 AND network = $3 AND asset = $4) AS w,
				       (SELECT id FROM ledger_accounts WHERE code = $5 AND network = $3 AND asset = $4) AS e),
			t AS (
				INSERT INTO ledger_transactions (kind, external_ref)
				SELECT 'fund', 'history:' || $2 || ':' || g FROM generate_series($6::int, $7::int) g
				RETURNING id)
			INSERT INTO ledger_entries (tx_id, account_id, direction, amount)
			SELECT t.id, acct.w, 'debit', 1 FROM t, acct
			UNION ALL
			SELECT t.id, acct.e, 'credit', 1 FROM t, acct`,
			ledger.WalletAccount(wallet), tag, asset.Network, asset.Token.Bytes(), ledger.EquityFunding, done+1, done+size)
		if err != nil {
			return fmt.Errorf("history: prefill %s: %w", wallet, err)
		}
		if ct.RowsAffected() != int64(2*size) {
			return fmt.Errorf("history: prefill %s: %d entries written, want %d (accounts missing?)", wallet, ct.RowsAffected(), 2*size)
		}
	}
	if n > 0 {
		if _, err := pool.Exec(ctx, "ANALYZE ledger_entries"); err != nil {
			return fmt.Errorf("history: analyze: %w", err)
		}
	}
	return nil
}
