package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

// A leaked admin key is revoked with a shipped command (no SQL by hand), and
// admin-key-list shows which keys are live.
func TestAdminKeyCommands(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	name := "ops-" + uuid.NewString()
	k, secret, err := admin.CreateKey(ctx, pool, name)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := adminKeyList(ctx, pool, &out); err != nil || !strings.Contains(out.String(), name+"\t"+k.ID.String()) ||
		!strings.Contains(out.String(), "\tactive") {
		t.Fatalf("list = %q, %v", out.String(), err)
	}
	out.Reset()
	if err := adminKeyRevoke(ctx, pool, name, &out, log); err != nil || !strings.Contains(out.String(), "revoked") {
		t.Fatalf("revoke = %q, %v", out.String(), err)
	}
	if err := adminKeyRevoke(ctx, pool, name, io.Discard, log); err == nil || !strings.Contains(err.Error(), "no unrevoked admin key") {
		t.Fatalf("revoke twice: %v", err)
	}
	if _, err := admin.KeyByHash(ctx, pool, admin.HashKey(secret)); !errors.Is(err, admin.ErrKeyNotFound) {
		t.Fatalf("revoked key still authenticates: %v", err)
	}
	out.Reset()
	if err := adminKeyList(ctx, pool, &out); err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.HasPrefix(line, name+"\t") && !strings.Contains(line, "\trevoked ") {
			t.Fatalf("revoked key listed as %q", line)
		}
	}
}

func TestBudgetsReconcileCommand(t *testing.T) {
	pool := pgtest.Pool(t)
	var out bytes.Buffer
	if err := budgetsReconcile(t.Context(), pool, &out); err != nil || !strings.Contains(out.String(), "match") {
		t.Fatalf("reconcile = %q, %v", out.String(), err)
	}
	// Drift, injected with the guard disabled inside a rolled-back
	// transaction: reported, and the command fails.
	agent := pgtest.NewAgent(t, pool)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), `ALTER TABLE budgets DISABLE TRIGGER budgets_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO budgets (agent_id, period_start, held, limit_amount) VALUES ($1, '2026-01-01', 5, 10)`, agent.ID); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := budgetsReconcile(t.Context(), tx, &out); !errors.Is(err, errDrift) || !strings.Contains(out.String(), agent.ID.String()) {
		t.Fatalf("drift: %q, %v", out.String(), err)
	}
}
