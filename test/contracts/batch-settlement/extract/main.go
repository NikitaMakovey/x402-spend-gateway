// Command extract reads the solc standard-JSON output of solc-input.json,
// writes the committed artifacts of x402BatchSettlement and
// ERC3009DepositCollector, and fails unless the CREATE2 addresses of their
// init code (through the Arachnid deterministic deployer, with the salts of
// the upstream DeployBatchSettlement script) are the canonical addresses the
// x402 Go SDK hardcodes. Run by `make contracts-batch`.
//
//	go run ./test/contracts/batch-settlement/extract solc-output.json test/contracts/batch-settlement internal/channels/bscontract
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	batchsettlement "github.com/x402-foundation/x402/go/v2/mechanisms/evm/batch-settlement"
)

// Constants of the upstream deploy script (script/DeployBatchSettlement.s.sol).
var (
	deployer     = common.HexToAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")
	batchSalt    = common.HexToHash("0x000000000000000000000000000000000000000000000000e000000005be885c")
	erc3009Salt  = common.HexToHash("0x0000000000000000000000000000000000000000000000001800000007a95284")
	contractList = []struct{ file, name string }{
		{"src/x402BatchSettlement.sol", "x402BatchSettlement"},
		{"src/periphery/ERC3009DepositCollector.sol", "ERC3009DepositCollector"},
	}
)

type solcOutput struct {
	Errors []struct {
		Severity         string `json:"severity"`
		FormattedMessage string `json:"formattedMessage"`
	} `json:"errors"`
	Contracts map[string]map[string]struct {
		ABI json.RawMessage `json:"abi"`
		EVM struct {
			Bytecode struct {
				Object string `json:"object"`
			} `json:"bytecode"`
			DeployedBytecode struct {
				Object              string          `json:"object"`
				ImmutableReferences json.RawMessage `json:"immutableReferences"`
			} `json:"deployedBytecode"`
		} `json:"evm"`
	} `json:"contracts"`
}

// Artifact is the committed form of one contract.
type Artifact struct {
	ABI                 json.RawMessage `json:"abi"`
	Bytecode            string          `json:"bytecode"`
	DeployedBytecode    string          `json:"deployedBytecode"`
	ImmutableReferences json.RawMessage `json:"immutableReferences"`
}

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: extract solc-output.json artifacts-dir bindings-dir")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, "extract:", err)
		os.Exit(1)
	}
}

func run(in, outDir, bindDir string) error {
	raw, err := os.ReadFile(in) // #nosec G304 G703 -- build tool input from the Makefile
	if err != nil {
		return err
	}
	var out solcOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	for _, e := range out.Errors {
		if e.Severity == "error" {
			return errors.New(e.FormattedMessage)
		}
	}
	arts := map[string]Artifact{}
	for _, c := range contractList {
		src, ok := out.Contracts[c.file][c.name]
		if !ok {
			return fmt.Errorf("%s:%s missing from the solc output", c.file, c.name)
		}
		a := Artifact{
			ABI:                 src.ABI,
			Bytecode:            "0x" + src.EVM.Bytecode.Object,
			DeployedBytecode:    "0x" + src.EVM.DeployedBytecode.Object,
			ImmutableReferences: src.EVM.DeployedBytecode.ImmutableReferences,
		}
		arts[c.name] = a
		if err := writeJSON(filepath.Join(outDir, c.name+".json"), a); err != nil {
			return err
		}
		// The init code alone, for deploy/e2e-batch/deploy.sh (cast, no JSON parser).
		if err := os.WriteFile(filepath.Join(outDir, c.name+".initcode.hex"), []byte(a.Bytecode+"\n"), 0o644); err != nil { // #nosec G306 G703 -- public build output, read by the deploy container
			return err
		}
	}
	batchInit := common.FromHex(arts["x402BatchSettlement"].Bytecode)
	batch := crypto.CreateAddress2(deployer, batchSalt, crypto.Keccak256(batchInit))
	if batch != common.HexToAddress(batchsettlement.BatchSettlementAddress) {
		return fmt.Errorf("x402BatchSettlement CREATE2 address %s, want %s", batch, batchsettlement.BatchSettlementAddress)
	}
	collectorInit := append(common.FromHex(arts["ERC3009DepositCollector"].Bytecode), common.LeftPadBytes(batch.Bytes(), 32)...)
	collector := crypto.CreateAddress2(deployer, erc3009Salt, crypto.Keccak256(collectorInit))
	if collector != common.HexToAddress(batchsettlement.ERC3009DepositCollectorAddress) {
		return fmt.Errorf("ERC3009DepositCollector CREATE2 address %s, want %s", collector, batchsettlement.ERC3009DepositCollectorAddress)
	}
	fmt.Printf("x402BatchSettlement      %s (init code keccak %x)\n", batch, crypto.Keccak256(batchInit))
	fmt.Printf("ERC3009DepositCollector  %s (init code keccak %x)\n", collector, crypto.Keccak256(collectorInit))

	// The gateway's startup code check needs only the runtime code and the
	// immutable ranges; the bindings need only the ABI.
	abiPath := filepath.Join(bindDir, "x402BatchSettlement.abi")
	if err := os.WriteFile(abiPath, compact(arts["x402BatchSettlement"].ABI), 0o600); err != nil { // #nosec G703 -- build tool output dir
		return err
	}
	runtime := map[string]Artifact{}
	for name, a := range arts {
		runtime[name] = Artifact{DeployedBytecode: a.DeployedBytecode, ImmutableReferences: a.ImmutableReferences}
	}
	return writeJSON(filepath.Join(bindDir, "runtime.json"), runtime)
}

func compact(b []byte) []byte {
	var buf bytes.Buffer
	_ = json.Compact(&buf, b)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if strings.HasSuffix(path, ".json") {
		return os.WriteFile(path, b, 0o600) // #nosec G703 -- build tool output dir
	}
	return fmt.Errorf("unexpected path %s", path)
}
