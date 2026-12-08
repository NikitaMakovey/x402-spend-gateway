package agents_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

func TestNewAPIKey(t *testing.T) {
	k1, h1, err := agents.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	k2, h2, _ := agents.NewAPIKey()
	if !strings.HasPrefix(k1, agents.APIKeyPrefix) || len(k1) != len(agents.APIKeyPrefix)+43 {
		t.Fatalf("key %q has the wrong shape", k1)
	}
	if k1 == k2 || h1 == h2 {
		t.Fatal("two keys are equal")
	}
	if agents.HashAPIKey(k1) != h1 {
		t.Fatal("HashAPIKey differs from the hash returned by NewAPIKey")
	}
}

func TestCreateAndLookup(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	key, hash, err := agents.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet := pgtest.RandomAddress()
	a, err := agents.Create(ctx, pool, "research-bot", hash, wallet)
	if err != nil {
		t.Fatal(err)
	}

	got, err := agents.ByAPIKeyHash(ctx, pool, agents.HashAPIKey(key))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != a.ID || got.Wallet != wallet || got.Status != agents.StatusActive || got.Name != "research-bot" ||
		got.APIKeyHash != hash {
		t.Fatalf("ByAPIKeyHash = %+v, want %+v", got, a)
	}
	if got, err := agents.Get(ctx, pool, a.ID); err != nil || got.ID != a.ID {
		t.Fatalf("Get = %+v, %v", got, err)
	}

	if _, err := agents.ByAPIKeyHash(ctx, pool, agents.HashAPIKey(key+"x")); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("unknown key: %v, want ErrNotFound", err)
	}
	if _, err := agents.Get(ctx, pool, uuid.New()); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("unknown id: %v, want ErrNotFound", err)
	}

	if err := agents.SetStatus(ctx, pool, a.ID, agents.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if got, err := agents.Get(ctx, pool, a.ID); err != nil || got.Status != agents.StatusDisabled {
		t.Fatalf("after disable: %+v, %v", got, err)
	}
	if err := agents.SetStatus(ctx, pool, uuid.New(), agents.StatusDisabled); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("disable unknown: %v, want ErrNotFound", err)
	}

	_, other, _ := agents.NewAPIKey()
	if _, err := agents.Create(ctx, pool, "dup-wallet", other, wallet); !errors.Is(err, agents.ErrDuplicate) {
		t.Fatalf("duplicate wallet: %v, want ErrDuplicate", err)
	}
	if _, err := agents.Create(ctx, pool, "dup-key", hash, pgtest.RandomAddress()); !errors.Is(err, agents.ErrDuplicate) {
		t.Fatalf("duplicate key: %v, want ErrDuplicate", err)
	}
}
