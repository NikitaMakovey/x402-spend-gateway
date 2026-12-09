package ledger

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store"
)

// ProjectionDrift is a projected account whose row in
// ledger_account_balances differs from its entries (or is missing).
type ProjectionDrift struct {
	Account string
	Asset   Asset
	// Missing: the account should be projected but has no row.
	Missing bool
	// Projected is the row's balance and entry count, Ledger the sum and
	// count of the account's entries (balances are debits minus credits).
	Projected, Ledger               *big.Int
	ProjectedEntries, LedgerEntries int64
}

func (d ProjectionDrift) String() string {
	if d.Missing {
		return fmt.Sprintf("%s (%s, %s): no projection row; ledger balance %s over %d entries",
			d.Account, d.Asset.Network, d.Asset.Token.Hex(), d.Ledger, d.LedgerEntries)
	}
	return fmt.Sprintf("%s (%s, %s): projection %s over %d entries, ledger %s over %d entries",
		d.Account, d.Asset.Network, d.Asset.Token.Hex(), d.Projected, d.ProjectedEntries, d.Ledger, d.LedgerEntries)
}

// CheckProjection compares every projected account of network (all networks
// when network is "") with the sum and count of its entries and returns the
// accounts that differ. An empty result proves ledger_account_balances
// equals the ledger. It reads the whole ledger: run it from a
// reconciliation job, not on the request path; use a REPEATABLE READ
// transaction (or an idle database) for a consistent answer.
func CheckProjection(ctx context.Context, q store.DBTX, network string) ([]ProjectionDrift, error) {
	rows, err := q.Query(ctx, `
		SELECT a.code, a.network, a.asset, b.account_id IS NULL,
		       coalesce(b.balance, 0), coalesce(b.entries, 0), coalesce(s.net, 0), coalesce(s.n, 0)
		FROM ledger_accounts a
		LEFT JOIN ledger_account_balances b ON b.account_id = a.id
		LEFT JOIN (
			SELECT account_id, sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END) AS net, count(*) AS n
			FROM ledger_entries GROUP BY account_id
		) s ON s.account_id = a.id
		WHERE ledger_projected_class(a.code) IS NOT NULL
		  AND ($1 = '' OR a.network = $1)
		  AND (b.account_id IS NULL OR b.balance <> coalesce(s.net, 0) OR b.entries <> coalesce(s.n, 0))
		ORDER BY a.id`, network)
	if err != nil {
		return nil, fmt.Errorf("ledger: check projection: %w", err)
	}
	defer rows.Close()
	var out []ProjectionDrift
	for rows.Next() {
		var (
			d            ProjectionDrift
			token        []byte
			proj, ledger pgtype.Numeric
		)
		if err := rows.Scan(&d.Account, &d.Asset.Network, &token, &d.Missing, &proj, &d.ProjectedEntries, &ledger, &d.LedgerEntries); err != nil {
			return nil, fmt.Errorf("ledger: check projection: %w", err)
		}
		d.Asset.Token = common.BytesToAddress(token)
		if d.Projected, err = store.BigInt(proj); err != nil {
			return nil, err
		}
		if d.Ledger, err = store.BigInt(ledger); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
