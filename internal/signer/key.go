package signer

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Key signs 32-byte digests for one address. PrivateKey implements it with a
// key held in memory; a KMS or HSM backend can implement it without the key
// ever entering the process.
type Key interface {
	Address() common.Address
	// SignDigest returns a 65-byte r || s || v signature with v in {27, 28}.
	SignDigest(ctx context.Context, digest []byte) ([]byte, error)
}

// Keyring maps payer addresses to their keys.
type Keyring map[common.Address]Key

// NewKeyring indexes keys by address.
func NewKeyring(keys ...Key) Keyring {
	r := make(Keyring, len(keys))
	for _, k := range keys {
		r[k.Address()] = k
	}
	return r
}

// errBadKey never carries key material: parse errors from hex or ecdsa may
// quote the offending input.
var errBadKey = errors.New("signer: invalid private key")

// PrivateKey is an in-memory secp256k1 key. Its String, GoString, Format,
// LogValue and MarshalText print only the address, so the key cannot leak
// through logs, JSON or error messages by accident. They have value
// receivers, so a dereferenced copy (*k) prints the address too.
type PrivateKey struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

var (
	_ Key            = (*PrivateKey)(nil)
	_ fmt.Formatter  = PrivateKey{}
	_ slog.LogValuer = PrivateKey{}
	_ fmt.Formatter  = (*PrivateKey)(nil)
	_ slog.LogValuer = (*PrivateKey)(nil)
)

// ParsePrivateKey parses a hex private key, with or without 0x and
// surrounding whitespace. Prefer LoadKeyFile: a Go string cannot be wiped.
func ParsePrivateKey(s string) (*PrivateKey, error) {
	b := []byte(s)
	defer clear(b)
	return parseKey(b)
}

// parseKey decodes a hex key from b without making string copies, and wipes
// its own buffer. The big.Int inside ecdsa.PrivateKey still holds the key
// for the life of the process; Go offers no way to pin or wipe it.
func parseKey(b []byte) (*PrivateKey, error) {
	b = bytes.TrimSpace(b)
	b = bytes.TrimPrefix(b, []byte("0x"))
	if hex.DecodedLen(len(b)) != 32 {
		return nil, errBadKey
	}
	var raw [32]byte
	defer clear(raw[:])
	if _, err := hex.Decode(raw[:], b); err != nil {
		return nil, errBadKey
	}
	k, err := crypto.ToECDSA(raw[:])
	if err != nil {
		return nil, errBadKey
	}
	return fromECDSA(k), nil
}

func fromECDSA(k *ecdsa.PrivateKey) *PrivateKey {
	return &PrivateKey{key: k, addr: crypto.PubkeyToAddress(k.PublicKey)}
}

// LoadKeyFile reads a hex private key from a file that only its owner can
// read (mode 0600 or stricter on Unix).
func LoadKeyFile(path string) (*PrivateKey, error) {
	raw, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return parseKey(raw)
}

// LoadKeystore decrypts a go-ethereum (Web3 Secret Storage v3) keystore file
// with the password read from passwordFile. Both files must be readable only
// by their owner. keystore.DecryptKey takes the password as a string, so one
// copy of it cannot be wiped.
func LoadKeystore(path, passwordFile string) (*PrivateKey, error) {
	keyJSON, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(keyJSON)
	password, err := readSecretFile(passwordFile)
	if err != nil {
		return nil, err
	}
	defer clear(password)
	k, err := keystore.DecryptKey(keyJSON, strings.TrimRight(string(password), "\r\n"))
	if err != nil {
		return nil, fmt.Errorf("signer: decrypt keystore %s: %w", path, err)
	}
	return fromECDSA(k.PrivateKey), nil
}

// readSecretFile opens the file once and checks the mode of what it opened,
// so the file cannot be swapped between the check and the read.
func readSecretFile(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-supplied secret path
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("signer: %s is not a regular file", path)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("signer: %s is accessible by group or others (mode %s); chmod 600 it", path, fi.Mode().Perm())
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	return raw, nil
}

// Address implements Key.
func (k *PrivateKey) Address() common.Address { return k.addr }

// SignDigest implements Key.
func (k *PrivateKey) SignDigest(_ context.Context, digest []byte) ([]byte, error) {
	if len(digest) != 32 {
		return nil, fmt.Errorf("signer: digest must be 32 bytes, got %d", len(digest))
	}
	sig, err := crypto.Sign(digest, k.key)
	if err != nil {
		return nil, fmt.Errorf("signer: sign: %w", err)
	}
	sig[64] += 27 // recovery id 0/1 -> v 27/28, as EIP-3009 tokens expect
	return sig, nil
}

// String prints the address only.
func (k PrivateKey) String() string { return "signer.PrivateKey(" + k.addr.Hex() + ")" }

// GoString prints the address only (%#v).
func (k PrivateKey) GoString() string { return k.String() }

// Format prints the address only, for every verb.
func (k PrivateKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, k.String()) }

// LogValue prints the address only.
func (k PrivateKey) LogValue() slog.Value { return slog.StringValue(k.String()) }

// MarshalText prints the address only.
func (k PrivateKey) MarshalText() ([]byte, error) { return []byte(k.String()), nil }
