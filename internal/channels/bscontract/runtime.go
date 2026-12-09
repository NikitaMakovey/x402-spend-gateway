package bscontract

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

//go:embed runtime.json
var runtimeJSON []byte

// Canonical deployment addresses (CREATE2 through the deterministic
// deployer; the Go SDK hardcodes them).
var (
	SettlementAddress = common.HexToAddress("0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003")
	CollectorAddress  = common.HexToAddress("0x4020806089470a89826cB9fB1f4059150b550004")
)

// EIP-712 domain of x402BatchSettlement.
const (
	DomainName    = "x402 Batch Settlement"
	DomainVersion = "1"
)

// Immutable AST ids of the pinned build (solc 0.8.28 over
// test/contracts/batch-settlement): OpenZeppelin EIP712's seven immutables
// in x402BatchSettlement, and DepositCollector.x402BatchSettlement.
const (
	idCachedDomainSeparator = "4759"
	idCachedChainID         = "4761"
	idCachedThis            = "4763"
	idHashedName            = "4765"
	idHashedVersion         = "4767"
	idName                  = "4770"
	idVersion               = "4773"
	idCollectorSettlement   = "9055"
)

// Runtime is a contract's expected deployed bytecode and the byte ranges of
// its immutables. The immutables are not masked: Immutables gives the
// value each must hold for a chain id, so a contract built from the same
// source but deployed with other constructor values (another settlement
// address behind the collector, another EIP-712 name) does not match.
type Runtime struct {
	DeployedBytecode    string `json:"deployedBytecode"`
	ImmutableReferences map[string][]struct {
		Start  int `json:"start"`
		Length int `json:"length"`
	} `json:"immutableReferences"`
	// Immutables returns the 32-byte value of each immutable (by AST id) on
	// a chain. Set by Runtimes.
	Immutables func(chainID *big.Int) map[string][32]byte `json:"-"`
}

// Runtimes returns the pinned runtimes of x402BatchSettlement and
// ERC3009DepositCollector, compiled from the sources in
// test/contracts/batch-settlement.
func Runtimes() (settlement, collector Runtime, err error) {
	var m map[string]Runtime
	if err := json.Unmarshal(runtimeJSON, &m); err != nil {
		return Runtime{}, Runtime{}, fmt.Errorf("bscontract: runtime.json: %w", err)
	}
	settlement, collector = m["x402BatchSettlement"], m["ERC3009DepositCollector"]
	settlement.Immutables = SettlementImmutables
	collector.Immutables = CollectorImmutables
	for name, r := range map[string]Runtime{"x402BatchSettlement": settlement, "ERC3009DepositCollector": collector} {
		want := slices.Sorted(maps.Keys(r.Immutables(big.NewInt(1))))
		got := slices.Sorted(maps.Keys(r.ImmutableReferences))
		if !slices.Equal(want, got) {
			return Runtime{}, Runtime{}, fmt.Errorf("bscontract: %s immutables %v, expected values for %v", name, got, want)
		}
	}
	return settlement, collector, nil
}

// SettlementImmutables are x402BatchSettlement's EIP712 immutables at its
// canonical address on chainID.
func SettlementImmutables(chainID *big.Int) map[string][32]byte {
	name, version := crypto.Keccak256Hash([]byte(DomainName)), crypto.Keccak256Hash([]byte(DomainVersion))
	typeHash := crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	separator := crypto.Keccak256Hash(typeHash[:], name[:], version[:],
		common.LeftPadBytes(chainID.Bytes(), 32), common.LeftPadBytes(SettlementAddress.Bytes(), 32))
	return map[string][32]byte{
		idCachedDomainSeparator: separator,
		idCachedChainID:         word(chainID.Bytes()),
		idCachedThis:            word(SettlementAddress.Bytes()),
		idHashedName:            name,
		idHashedVersion:         version,
		idName:                  shortString(DomainName),
		idVersion:               shortString(DomainVersion),
	}
}

// CollectorImmutables is ERC3009DepositCollector's only immutable: the
// settlement contract it forwards to.
func CollectorImmutables(*big.Int) map[string][32]byte {
	return map[string][32]byte{idCollectorSettlement: word(SettlementAddress.Bytes())}
}

func word(b []byte) [32]byte {
	var w [32]byte
	copy(w[32-len(b):], b)
	return w
}

// shortString is OpenZeppelin's ShortString of s (< 32 bytes): the bytes
// left-aligned, the length in the last byte.
func shortString(s string) [32]byte {
	var w [32]byte
	copy(w[:], s)
	w[31] = byte(len(s)) // #nosec G115 -- len(s) < 32 (DomainName, DomainVersion)
	return w
}

// Expected is the deployed code this runtime must have on chainID: the
// pinned bytecode with every immutable filled in.
func (r Runtime) Expected(chainID *big.Int) ([]byte, error) {
	want := common.FromHex(r.DeployedBytecode)
	if len(want) == 0 {
		return nil, fmt.Errorf("bscontract: empty pinned runtime")
	}
	if r.Immutables == nil {
		return nil, fmt.Errorf("bscontract: runtime without immutable values (use Runtimes)")
	}
	values := r.Immutables(chainID)
	for id, refs := range r.ImmutableReferences {
		v, ok := values[id]
		if !ok {
			return nil, fmt.Errorf("bscontract: no expected value for immutable %s", strconv.Quote(id))
		}
		for _, ref := range refs {
			if ref.Start < 0 || ref.Length != 32 || ref.Start+ref.Length > len(want) {
				return nil, fmt.Errorf("bscontract: immutable %s out of range", strconv.Quote(id))
			}
			copy(want[ref.Start:ref.Start+ref.Length], v[:])
		}
	}
	return want, nil
}

// Matches reports whether code is this runtime as deployed on chainID,
// immutables included.
func (r Runtime) Matches(code []byte, chainID *big.Int) error {
	want, err := r.Expected(chainID)
	if err != nil {
		return err
	}
	if len(code) != len(want) {
		return fmt.Errorf("bscontract: deployed code is %d bytes, want %d", len(code), len(want))
	}
	if !bytes.Equal(code, want) {
		for i := range code {
			if code[i] != want[i] {
				return fmt.Errorf("bscontract: deployed code differs from the pinned runtime at byte %d", i)
			}
		}
	}
	return nil
}
