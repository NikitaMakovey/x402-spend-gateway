// Package bsartifacts embeds the compiled x402 batch-settlement contracts
// (x402BatchSettlement and ERC3009DepositCollector, upstream x402 source
// compiled from solc-input.json, see SOURCES.md) for tests that deploy them
// at their canonical CREATE2 addresses. `make contracts-batch` regenerates
// the JSON files and fails unless the addresses match.
package bsartifacts

import (
	_ "embed"
	"encoding/json"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

// CREATE2 parameters of the upstream deploy script.
var (
	// Deployer is the Arachnid deterministic deployment proxy: calldata is
	// salt (32 bytes) || init code.
	Deployer = common.HexToAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")
	// BatchSalt and ERC3009Salt are the salts of DeployBatchSettlement.s.sol.
	BatchSalt   = common.HexToHash("0x000000000000000000000000000000000000000000000000e000000005be885c")
	ERC3009Salt = common.HexToHash("0x0000000000000000000000000000000000000000000000001800000007a95284")
)

var (
	//go:embed x402BatchSettlement.json
	batchJSON []byte
	//go:embed ERC3009DepositCollector.json
	collectorJSON []byte
	//go:embed create2-deployer.runtime.hex
	deployerRuntimeHex string
)

// Artifact is one compiled contract.
type Artifact struct {
	ABI                 json.RawMessage `json:"abi"`
	Bytecode            string          `json:"bytecode"`
	DeployedBytecode    string          `json:"deployedBytecode"`
	ImmutableReferences json.RawMessage `json:"immutableReferences"`
}

func load(b []byte) Artifact {
	var a Artifact
	if err := json.Unmarshal(b, &a); err != nil {
		panic("bsartifacts: " + err.Error())
	}
	return a
}

// BatchSettlement returns the x402BatchSettlement artifact.
func BatchSettlement() Artifact { return load(batchJSON) }

// ERC3009DepositCollector returns the ERC3009DepositCollector artifact.
func ERC3009DepositCollector() Artifact { return load(collectorJSON) }

// DeployerRuntime is the runtime code of the deterministic deployer.
func DeployerRuntime() []byte { return common.FromHex(strings.TrimSpace(deployerRuntimeHex)) }

// BatchSettlementCreate2Data is the deployer calldata that creates
// x402BatchSettlement at its canonical address.
func BatchSettlementCreate2Data() []byte {
	return append(BatchSalt.Bytes(), common.FromHex(BatchSettlement().Bytecode)...)
}

// ERC3009CollectorCreate2Data is the deployer calldata that creates the
// collector for the settlement contract at settlement.
func ERC3009CollectorCreate2Data(settlement common.Address) []byte {
	data := append(ERC3009Salt.Bytes(), common.FromHex(ERC3009DepositCollector().Bytecode)...)
	return append(data, common.LeftPadBytes(settlement.Bytes(), 32)...)
}
