package signer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	evmsigners "github.com/x402-foundation/x402/go/v2/signers/evm"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/agents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/config"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/intents"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/ledger"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/payments"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/recovery"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/requirements"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/signer"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const network = "eip155:1337"

type fixture struct {
	pool    *pgxpool.Pool
	key     *signer.PrivateKey
	keyHex  string
	agent   agents.Agent
	allow   config.Allowlist
	svc     *signer.Service
	payTo   common.Address
	token   common.Address
	reserve func(t *testing.T, timeout int) payments.Reservation
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := pgtest.Pool(t)
	ecdsaKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyHex := hexutil.Encode(crypto.FromECDSA(ecdsaKey))
	key, err := signer.ParsePrivateKey(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	_, hash, _ := agents.NewAPIKey()
	agent, err := agents.Create(t.Context(), pool, t.Name(), hash, key.Address())
	if err != nil {
		t.Fatal(err)
	}
	token := pgtest.RandomAddress()
	allow := config.Allowlist{{
		Network: network, Address: strings.ToLower(token.Hex()), Decimals: 6,
		Domain: config.EIP712Domain{Name: "USDC", Version: "2"},
	}}
	asset := ledger.Asset{Network: network, Token: token}
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := ledger.Fund(t.Context(), tx, ledger.FundRequest{
			Wallet: key.Address(), Asset: asset, Amount: big.NewInt(1_000_000), ExternalRef: "fund:" + uuid.NewString(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		pool: pool, key: key, keyHex: keyHex, agent: agent, allow: allow, token: token, payTo: pgtest.RandomAddress(),
		svc: &signer.Service{DB: pool, Keys: signer.NewKeyring(key), Allowlist: allow},
	}
	pgtest.PutPolicy(t, pool, agent.ID, pgtest.OpenRules("https://seller.example", f.payTo))
	f.reserve = func(t *testing.T, timeout int) payments.Reservation {
		t.Helper()
		choice, err := requirements.Policy{Allowlist: allow}.Check(types.PaymentRequirements{
			Scheme: "exact", Network: network, Asset: token.Hex(), Amount: "10000", PayTo: f.payTo.Hex(),
			MaxTimeoutSeconds: timeout, Extra: map[string]any{"name": "USDC", "version": "2"},
		})
		if err != nil {
			t.Fatal(err)
		}
		var res payments.Reservation
		if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			res, err = payments.Reserve(t.Context(), tx, payments.ReserveRequest{
				AgentID: agent.ID, Wallet: key.Address(), URL: &url.URL{Scheme: "https", Host: "seller.example", Path: "/paid"},
				Resource: &types.ResourceInfo{URL: "https://seller.example/paid"}, Choices: []requirements.Choice{choice}, Now: time.Now(),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return res
	}
	return f
}

// I10: the signature is over the database values under the pinned domain,
// and it is byte-identical to what the SDK's own exact client signer
// produces for the same authorization (RFC 6979 signatures are deterministic).
func TestSignIntent(t *testing.T) {
	f := newFixture(t)
	res := f.reserve(t, 120)

	signed, err := f.svc.SignIntent(t.Context(), res.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := signed.Payload.Authorization
	want := evm.ExactEIP3009Authorization{
		From:        f.key.Address().Hex(),
		To:          f.payTo.Hex(),
		Value:       "10000",
		ValidAfter:  fmt.Sprint(res.Authorization.ValidAfter),
		ValidBefore: fmt.Sprint(res.Authorization.ValidBefore),
		Nonce:       hexutil.Encode(res.Authorization.Nonce[:]),
	}
	if a != want {
		t.Fatalf("authorization = %+v, want %+v", a, want)
	}
	if res.Authorization.ValidBefore-time.Now().Unix() > 120 || res.Authorization.ValidBefore-time.Now().Unix() < 110 {
		t.Fatalf("validBefore %d is not now + 120 s", res.Authorization.ValidBefore)
	}

	sdk, err := evmsigners.NewClientSignerFromPrivateKey(f.keyHex)
	if err != nil {
		t.Fatal(err)
	}
	sdkSig, err := sdk.SignTypedData(t.Context(), evm.TypedDataDomain{
		Name: "USDC", Version: "2", ChainID: big.NewInt(1337), VerifyingContract: f.token.Hex(),
	}, map[string][]evm.TypedDataField{
		"TransferWithAuthorization": {
			{Name: "from", Type: "address"}, {Name: "to", Type: "address"}, {Name: "value", Type: "uint256"},
			{Name: "validAfter", Type: "uint256"}, {Name: "validBefore", Type: "uint256"}, {Name: "nonce", Type: "bytes32"},
		},
	}, "TransferWithAuthorization", map[string]any{
		"from": want.From, "to": want.To, "value": big.NewInt(10000),
		"validAfter": big.NewInt(res.Authorization.ValidAfter), "validBefore": big.NewInt(res.Authorization.ValidBefore),
		"nonce": res.Authorization.Nonce[:],
	})
	if err != nil {
		t.Fatal(err)
	}
	if signed.Payload.Signature != hexutil.Encode(sdkSig) {
		t.Fatalf("signature %s differs from the SDK signer's %s", signed.Payload.Signature, hexutil.Encode(sdkSig))
	}

	stored, err := intents.GetAuthorization(t.Context(), f.pool, res.Intent.ID)
	if err != nil || !bytes.Equal(stored.Signature, sdkSig) || stored.SignedAt == nil || stored.Nonce != res.Authorization.Nonce {
		t.Fatalf("stored authorization = %+v, %v", stored, err)
	}

	// A second call returns the stored signature; nothing is signed again.
	again, err := f.svc.SignIntent(t.Context(), res.Intent.ID)
	if err != nil || again.Payload != signed.Payload {
		t.Fatalf("second SignIntent = %+v, %v", again.Payload, err)
	}
	if _, err := signer.Verify(again.Intent, again.Authorization, f.allow); err != nil {
		t.Fatal(err)
	}
	// Verify rejects the same authorization under another domain (I10).
	other := config.Allowlist{f.allow[0]}
	other[0].Domain.Name = "USD Coin"
	if _, err := signer.Verify(again.Intent, again.Authorization, other); !errors.Is(err, signer.ErrMismatch) {
		t.Fatalf("verify under a foreign domain: %v", err)
	}
}

func TestSignIntentRefuses(t *testing.T) {
	f := newFixture(t)

	t.Run("expired window", func(t *testing.T) {
		res := f.reserve(t, 60)
		svc := *f.svc
		svc.Now = func() time.Time { return time.Now().Add(55 * time.Second) }
		if _, err := svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrExpired) {
			t.Fatalf("err = %v, want ErrExpired", err)
		}
		requireUnsigned(t, f.pool, res.Intent.ID)
	})
	t.Run("window above policy maximum (I11)", func(t *testing.T) {
		res := f.reserve(t, 300)
		svc := *f.svc
		svc.MaxWindow = 60 * time.Second
		if _, err := svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrWindowTooLong) {
			t.Fatalf("err = %v, want ErrWindowTooLong", err)
		}
		requireUnsigned(t, f.pool, res.Intent.ID)
	})
	t.Run("no key for payer", func(t *testing.T) {
		res := f.reserve(t, 60)
		other, _ := crypto.GenerateKey()
		k, _ := signer.ParsePrivateKey(hexutil.Encode(crypto.FromECDSA(other)))
		svc := *f.svc
		svc.Keys = signer.NewKeyring(k)
		if _, err := svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrNoKey) {
			t.Fatalf("err = %v, want ErrNoKey", err)
		}
	})
	t.Run("asset not allowlisted", func(t *testing.T) {
		res := f.reserve(t, 60)
		svc := *f.svc
		svc.Allowlist = config.DefaultAssets
		if _, err := svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrAssetNotAllowed) {
			t.Fatalf("err = %v, want ErrAssetNotAllowed", err)
		}
	})
	t.Run("voided intent", func(t *testing.T) {
		res := f.reserve(t, 60)
		if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			if _, err := ledger.Void(t.Context(), tx, res.Intent.ID, ""); err != nil {
				return err
			}
			return intents.Transition(t.Context(), tx, res.Intent.ID, intents.StateAuthorized, intents.StateVoided)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrNotSignable) {
			t.Fatalf("err = %v, want ErrNotSignable", err)
		}
	})
	// I3: no signature without a hold. An intent driven to authorized by
	// another path (a future approval flow, a hand-written transition) with
	// its nonce recorded but no hold is refused.
	t.Run("authorized without a hold", func(t *testing.T) {
		in, err := intents.Create(t.Context(), f.pool, intents.New{
			AgentID: f.agent.ID, ResourceURL: "https://seller.example/paid", Origin: "https://seller.example",
			Scheme: "exact", Network: network, Asset: f.token, PayTo: f.payTo, Amount: big.NewInt(10000),
		})
		if err != nil {
			t.Fatal(err)
		}
		nonce, _ := intents.NewNonce()
		now := time.Now().Unix()
		if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			if err := intents.Transition(t.Context(), tx, in.ID, intents.StateCreated, intents.StateAuthorized); err != nil {
				return err
			}
			return intents.RecordAuthorization(t.Context(), tx, intents.Authorization{
				IntentID: in.ID, From: f.key.Address(), Nonce: nonce, ValidAfter: now - 60, ValidBefore: now + 60,
			})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.SignIntent(t.Context(), in.ID); !errors.Is(err, signer.ErrNotSignable) {
			t.Fatalf("err = %v, want ErrNotSignable", err)
		}
		requireUnsigned(t, f.pool, in.ID)
	})
	t.Run("unknown intent", func(t *testing.T) {
		if _, err := f.svc.SignIntent(t.Context(), uuid.New()); !errors.Is(err, intents.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("disabled agent", func(t *testing.T) {
		res := f.reserve(t, 60)
		if err := agents.SetStatus(t.Context(), f.pool, f.agent.ID, agents.StatusDisabled); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = agents.SetStatus(context.Background(), f.pool, f.agent.ID, agents.StatusActive) })
		if _, err := f.svc.SignIntent(t.Context(), res.Intent.ID); !errors.Is(err, signer.ErrNotSignable) {
			t.Fatalf("err = %v, want ErrNotSignable", err)
		}
	})
}

// SignIntent and the recovery job race on unsigned holds: each intent ends
// either signed (and authorized) or voided (and unsigned), never both.
//
// The race is forced: a blocker holds every intent's row lock while the job
// (which has already listed all of them as unsigned) and one signer per
// intent queue behind it. The job queues first on ids[0], so it wins that
// one; the signers of the others are queued before the job reaches them.
// Every intent is contested, and both outcomes occur.
func TestSignRacesRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const n = 8
	// Every waiter holds a connection: blocker, job, n signers, and the
	// lock-wait probe (the shared pool may have as few as 4).
	cfg := f.pool.Config().Copy()
	cfg.MaxConns = n + 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	svc := *f.svc
	svc.DB = pool
	job := &recovery.Job{DB: pool, After: time.Nanosecond}
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = f.reserve(t, 60).Intent.ID
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `SELECT id FROM payment_intents WHERE id = ANY($1) FOR UPDATE`, ids); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := job.Tick(ctx); err != nil {
			t.Error(err)
		}
	})
	waitForLockWaiters(t, pool, 1) // the job, on ids[0]
	signErrs := make([]error, n)
	for i, id := range ids {
		wg.Go(func() { _, signErrs[i] = svc.SignIntent(ctx, id) })
	}
	waitForLockWaiters(t, pool, 1+n)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	for i, id := range ids {
		in, _ := intents.Get(t.Context(), f.pool, id)
		auth, _ := intents.GetAuthorization(t.Context(), f.pool, id)
		kind, _ := ledger.Resolution(t.Context(), f.pool, id)
		switch {
		case signErrs[i] == nil:
			if in.State != intents.StateAuthorized || auth.Signature == nil || kind != "" {
				t.Fatalf("signed intent %s: state %s, signature %x, resolution %q", id, in.State, auth.Signature, kind)
			}
		case errors.Is(signErrs[i], signer.ErrNotSignable):
			if in.State != intents.StateVoided || auth.Signature != nil || kind != ledger.KindVoid {
				t.Fatalf("voided intent %s: state %s, signature %x, resolution %q", id, in.State, auth.Signature, kind)
			}
		default:
			t.Fatalf("sign %s: %v", id, signErrs[i])
		}
	}
	signed := 0
	for _, err := range signErrs {
		if err == nil {
			signed++
		}
	}
	if signed == 0 || signed == n {
		t.Fatalf("%d of %d contested intents signed; want both outcomes", signed, n)
	}
}

// waitForLockWaiters waits until at least n backends wait on a lock.
func waitForLockWaiters(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d lock waiters after 10s, want %d", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func requireUnsigned(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	a, err := intents.GetAuthorization(t.Context(), pool, id)
	if err != nil || a.Signature != nil {
		t.Fatalf("authorization = %+v, %v; want unsigned", a, err)
	}
}

// The key must not appear in any formatting, log or JSON output.
func TestKeyNeverPrinted(t *testing.T) {
	ecdsaKey, _ := crypto.GenerateKey()
	raw := hexutil.Encode(crypto.FromECDSA(ecdsaKey))
	k, err := signer.ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("loaded", "key", k)
	slog.New(slog.NewTextHandler(&logs, nil)).Info("loaded", "key", k)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("loaded", "key", *k)
	j, _ := json.Marshal(struct{ K *signer.PrivateKey }{k})
	jv, _ := json.Marshal(struct{ K signer.PrivateKey }{*k})
	v := *k // a dereferenced copy must not print the key either
	out := strings.Join([]string{
		fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s %q %x", k, k, k, k, k, k),
		fmt.Sprintf("%v %+v %#v %s %q %x", v, v, v, v, v, v),
		fmt.Sprintf("%+v", struct{ K *signer.PrivateKey }{k}), fmt.Sprintf("%+v %#v", struct{ K signer.PrivateKey }{v}, []signer.PrivateKey{v}),
		logs.String(), string(j), string(jv),
	}, "\n")
	for _, secret := range []string{raw[2:], strings.ToUpper(raw[2:]), new(big.Int).SetBytes(crypto.FromECDSA(ecdsaKey)).String()} {
		if strings.Contains(out, secret) {
			t.Fatalf("key material in output:\n%s", out)
		}
	}
	if !strings.Contains(out, k.Address().Hex()) {
		t.Fatalf("address missing from output:\n%s", out)
	}

	// Parse errors never quote the input.
	for _, bad := range []string{"0x" + strings.Repeat("g", 64), raw[:40], raw + "00"} {
		if _, err := signer.ParsePrivateKey(bad); err == nil || err.Error() != "signer: invalid private key" {
			t.Fatalf("parse error = %v", err)
		}
	}
}

func TestLoadKeyFiles(t *testing.T) {
	ecdsaKey, _ := crypto.GenerateKey()
	raw := hexutil.Encode(crypto.FromECDSA(ecdsaKey))
	addr := crypto.PubkeyToAddress(ecdsaKey.PublicKey)
	dir := t.TempDir()

	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, []byte(raw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := signer.LoadKeyFile(path)
	if err != nil || k.Address() != addr {
		t.Fatalf("LoadKeyFile = %v, %v", k, err)
	}
	if err := os.Chmod(path, 0o644); err != nil { // #nosec G302 -- the test checks that a readable key file is refused
		t.Fatal(err)
	}
	if _, err := signer.LoadKeyFile(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable key file: %v", err)
	}
	if _, err := signer.LoadKeyFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}

	json, err := keystore.EncryptKey(&keystore.Key{Id: uuid.New(), Address: addr, PrivateKey: ecdsaKey}, "hunter2", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	ks, pw := filepath.Join(dir, "keystore.json"), filepath.Join(dir, "password")
	if err := os.WriteFile(ks, json, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pw, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err = signer.LoadKeystore(ks, pw)
	if err != nil || k.Address() != addr {
		t.Fatalf("LoadKeystore = %v, %v", k, err)
	}
	if err := os.WriteFile(pw, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := signer.LoadKeystore(ks, pw); err == nil {
		t.Fatal("wrong password accepted")
	}

	sig, err := k.SignDigest(t.Context(), crypto.Keccak256([]byte("x")))
	if err != nil || len(sig) != 65 || (sig[64] != 27 && sig[64] != 28) {
		t.Fatalf("SignDigest = %x, %v", sig, err)
	}
	if _, err := k.SignDigest(t.Context(), []byte("short")); err == nil {
		t.Fatal("short digest accepted")
	}
}
