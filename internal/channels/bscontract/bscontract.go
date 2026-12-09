// Code generated - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package bscontract

import (
	"errors"
	"math/big"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = errors.New
	_ = big.NewInt
	_ = strings.NewReader
	_ = ethereum.NotFound
	_ = bind.Bind
	_ = common.Big1
	_ = types.BloomLookup
	_ = event.NewSubscription
	_ = abi.ConvertType
)

// X402BatchSettlementChannelConfig is an auto generated low-level Go binding around an user-defined struct.
type X402BatchSettlementChannelConfig struct {
	Payer              common.Address
	PayerAuthorizer    common.Address
	Receiver           common.Address
	ReceiverAuthorizer common.Address
	Token              common.Address
	WithdrawDelay      *big.Int
	Salt               [32]byte
}

// X402BatchSettlementVoucher is an auto generated low-level Go binding around an user-defined struct.
type X402BatchSettlementVoucher struct {
	Channel            X402BatchSettlementChannelConfig
	MaxClaimableAmount *big.Int
}

// X402BatchSettlementVoucherClaim is an auto generated low-level Go binding around an user-defined struct.
type X402BatchSettlementVoucherClaim struct {
	Voucher      X402BatchSettlementVoucher
	Signature    []byte
	TotalClaimed *big.Int
}

// BatchSettlementMetaData contains all meta data concerning the BatchSettlement contract.
var BatchSettlementMetaData = &bind.MetaData{
	ABI: "[{\"inputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"constructor\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"target\",\"type\":\"address\"}],\"name\":\"AddressEmptyCode\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ClaimExceedsBalance\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ClaimExceedsCeiling\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"DepositCollectionFailed\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"DepositOverflow\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ECDSAInvalidSignature\",\"type\":\"error\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"length\",\"type\":\"uint256\"}],\"name\":\"ECDSAInvalidSignatureLength\",\"type\":\"error\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"s\",\"type\":\"bytes32\"}],\"name\":\"ECDSAInvalidSignatureS\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"EmptyBatch\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"FailedCall\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"InvalidChannel\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"InvalidCollector\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"InvalidRefundNonce\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"InvalidShortString\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"InvalidSignature\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"NotAuthorizedToClaim\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"NotAuthorizedToFinalizeWithdraw\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"NotAuthorizedToRefund\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"NotReceiverAuthorizer\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"NothingToWithdraw\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ReentrancyGuardReentrantCall\",\"type\":\"error\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"}],\"name\":\"SafeERC20FailedOperation\",\"type\":\"error\"},{\"inputs\":[{\"internalType\":\"string\",\"name\":\"str\",\"type\":\"string\"}],\"name\":\"StringTooLong\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"WithdrawAmountExceedsAvailable\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"WithdrawDelayNotElapsed\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"WithdrawDelayOutOfRange\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"WithdrawalAlreadyPending\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"WithdrawalNotPending\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ZeroDeposit\",\"type\":\"error\"},{\"inputs\":[],\"name\":\"ZeroRefund\",\"type\":\"error\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"indexed\":false,\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"}],\"name\":\"ChannelClosed\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"indexed\":false,\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"}],\"name\":\"ChannelCreated\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"claimAmount\",\"type\":\"uint128\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"newTotalClaimed\",\"type\":\"uint128\"}],\"name\":\"Claimed\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"newBalance\",\"type\":\"uint128\"}],\"name\":\"Deposited\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[],\"name\":\"EIP712DomainChanged\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"Refunded\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"Settled\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"WithdrawFinalized\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"indexed\":false,\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"},{\"indexed\":false,\"internalType\":\"uint40\",\"name\":\"finalizeAfter\",\"type\":\"uint40\"}],\"name\":\"WithdrawInitiated\",\"type\":\"event\"},{\"inputs\":[],\"name\":\"CHANNEL_CONFIG_TYPEHASH\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"CLAIM_BATCH_TYPEHASH\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"CLAIM_ENTRY_TYPEHASH\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"MAX_WITHDRAW_DELAY\",\"outputs\":[{\"internalType\":\"uint40\",\"name\":\"\",\"type\":\"uint40\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"MIN_WITHDRAW_DELAY\",\"outputs\":[{\"internalType\":\"uint40\",\"name\":\"\",\"type\":\"uint40\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"REFUND_TYPEHASH\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"VOUCHER_TYPEHASH\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"}],\"name\":\"channels\",\"outputs\":[{\"internalType\":\"uint128\",\"name\":\"balance\",\"type\":\"uint128\"},{\"internalType\":\"uint128\",\"name\":\"totalClaimed\",\"type\":\"uint128\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"components\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"channel\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"maxClaimableAmount\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.Voucher\",\"name\":\"voucher\",\"type\":\"tuple\"},{\"internalType\":\"bytes\",\"name\":\"signature\",\"type\":\"bytes\"},{\"internalType\":\"uint128\",\"name\":\"totalClaimed\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.VoucherClaim[]\",\"name\":\"voucherClaims\",\"type\":\"tuple[]\"}],\"name\":\"claim\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"components\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"channel\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"maxClaimableAmount\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.Voucher\",\"name\":\"voucher\",\"type\":\"tuple\"},{\"internalType\":\"bytes\",\"name\":\"signature\",\"type\":\"bytes\"},{\"internalType\":\"uint128\",\"name\":\"totalClaimed\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.VoucherClaim[]\",\"name\":\"voucherClaims\",\"type\":\"tuple[]\"},{\"internalType\":\"bytes\",\"name\":\"authorizerSignature\",\"type\":\"bytes\"}],\"name\":\"claimWithSignature\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"},{\"internalType\":\"address\",\"name\":\"collector\",\"type\":\"address\"},{\"internalType\":\"bytes\",\"name\":\"collectorData\",\"type\":\"bytes\"}],\"name\":\"deposit\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"eip712Domain\",\"outputs\":[{\"internalType\":\"bytes1\",\"name\":\"fields\",\"type\":\"bytes1\"},{\"internalType\":\"string\",\"name\":\"name\",\"type\":\"string\"},{\"internalType\":\"string\",\"name\":\"version\",\"type\":\"string\"},{\"internalType\":\"uint256\",\"name\":\"chainId\",\"type\":\"uint256\"},{\"internalType\":\"address\",\"name\":\"verifyingContract\",\"type\":\"address\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"},{\"internalType\":\"uint256[]\",\"name\":\"extensions\",\"type\":\"uint256[]\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"}],\"name\":\"finalizeWithdraw\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"}],\"name\":\"getChannelId\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"components\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"channel\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"maxClaimableAmount\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.Voucher\",\"name\":\"voucher\",\"type\":\"tuple\"},{\"internalType\":\"bytes\",\"name\":\"signature\",\"type\":\"bytes\"},{\"internalType\":\"uint128\",\"name\":\"totalClaimed\",\"type\":\"uint128\"}],\"internalType\":\"structx402BatchSettlement.VoucherClaim[]\",\"name\":\"voucherClaims\",\"type\":\"tuple[]\"}],\"name\":\"getClaimBatchDigest\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"internalType\":\"uint256\",\"name\":\"nonce\",\"type\":\"uint256\"},{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"getRefundDigest\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"},{\"internalType\":\"uint128\",\"name\":\"maxClaimableAmount\",\"type\":\"uint128\"}],\"name\":\"getVoucherDigest\",\"outputs\":[{\"internalType\":\"bytes32\",\"name\":\"\",\"type\":\"bytes32\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"initiateWithdraw\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes[]\",\"name\":\"data\",\"type\":\"bytes[]\"}],\"name\":\"multicall\",\"outputs\":[{\"internalType\":\"bytes[]\",\"name\":\"results\",\"type\":\"bytes[]\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"}],\"name\":\"pendingWithdrawals\",\"outputs\":[{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"},{\"internalType\":\"uint40\",\"name\":\"initiatedAt\",\"type\":\"uint40\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"}],\"name\":\"receivers\",\"outputs\":[{\"internalType\":\"uint128\",\"name\":\"totalClaimed\",\"type\":\"uint128\"},{\"internalType\":\"uint128\",\"name\":\"totalSettled\",\"type\":\"uint128\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"}],\"name\":\"refund\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"bytes32\",\"name\":\"channelId\",\"type\":\"bytes32\"}],\"name\":\"refundNonce\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"components\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payerAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"receiverAuthorizer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"},{\"internalType\":\"uint40\",\"name\":\"withdrawDelay\",\"type\":\"uint40\"},{\"internalType\":\"bytes32\",\"name\":\"salt\",\"type\":\"bytes32\"}],\"internalType\":\"structx402BatchSettlement.ChannelConfig\",\"name\":\"config\",\"type\":\"tuple\"},{\"internalType\":\"uint128\",\"name\":\"amount\",\"type\":\"uint128\"},{\"internalType\":\"uint256\",\"name\":\"nonce\",\"type\":\"uint256\"},{\"internalType\":\"bytes\",\"name\":\"receiverAuthorizerSignature\",\"type\":\"bytes\"}],\"name\":\"refundWithSignature\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"receiver\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"token\",\"type\":\"address\"}],\"name\":\"settle\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"}]",
}

// BatchSettlementABI is the input ABI used to generate the binding from.
// Deprecated: Use BatchSettlementMetaData.ABI instead.
var BatchSettlementABI = BatchSettlementMetaData.ABI

// BatchSettlement is an auto generated Go binding around an Ethereum contract.
type BatchSettlement struct {
	BatchSettlementCaller     // Read-only binding to the contract
	BatchSettlementTransactor // Write-only binding to the contract
	BatchSettlementFilterer   // Log filterer for contract events
}

// BatchSettlementCaller is an auto generated read-only Go binding around an Ethereum contract.
type BatchSettlementCaller struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// BatchSettlementTransactor is an auto generated write-only Go binding around an Ethereum contract.
type BatchSettlementTransactor struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// BatchSettlementFilterer is an auto generated log filtering Go binding around an Ethereum contract events.
type BatchSettlementFilterer struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// BatchSettlementSession is an auto generated Go binding around an Ethereum contract,
// with pre-set call and transact options.
type BatchSettlementSession struct {
	Contract     *BatchSettlement  // Generic contract binding to set the session for
	CallOpts     bind.CallOpts     // Call options to use throughout this session
	TransactOpts bind.TransactOpts // Transaction auth options to use throughout this session
}

// BatchSettlementCallerSession is an auto generated read-only Go binding around an Ethereum contract,
// with pre-set call options.
type BatchSettlementCallerSession struct {
	Contract *BatchSettlementCaller // Generic contract caller binding to set the session for
	CallOpts bind.CallOpts          // Call options to use throughout this session
}

// BatchSettlementTransactorSession is an auto generated write-only Go binding around an Ethereum contract,
// with pre-set transact options.
type BatchSettlementTransactorSession struct {
	Contract     *BatchSettlementTransactor // Generic contract transactor binding to set the session for
	TransactOpts bind.TransactOpts          // Transaction auth options to use throughout this session
}

// BatchSettlementRaw is an auto generated low-level Go binding around an Ethereum contract.
type BatchSettlementRaw struct {
	Contract *BatchSettlement // Generic contract binding to access the raw methods on
}

// BatchSettlementCallerRaw is an auto generated low-level read-only Go binding around an Ethereum contract.
type BatchSettlementCallerRaw struct {
	Contract *BatchSettlementCaller // Generic read-only contract binding to access the raw methods on
}

// BatchSettlementTransactorRaw is an auto generated low-level write-only Go binding around an Ethereum contract.
type BatchSettlementTransactorRaw struct {
	Contract *BatchSettlementTransactor // Generic write-only contract binding to access the raw methods on
}

// NewBatchSettlement creates a new instance of BatchSettlement, bound to a specific deployed contract.
func NewBatchSettlement(address common.Address, backend bind.ContractBackend) (*BatchSettlement, error) {
	contract, err := bindBatchSettlement(address, backend, backend, backend)
	if err != nil {
		return nil, err
	}
	return &BatchSettlement{BatchSettlementCaller: BatchSettlementCaller{contract: contract}, BatchSettlementTransactor: BatchSettlementTransactor{contract: contract}, BatchSettlementFilterer: BatchSettlementFilterer{contract: contract}}, nil
}

// NewBatchSettlementCaller creates a new read-only instance of BatchSettlement, bound to a specific deployed contract.
func NewBatchSettlementCaller(address common.Address, caller bind.ContractCaller) (*BatchSettlementCaller, error) {
	contract, err := bindBatchSettlement(address, caller, nil, nil)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementCaller{contract: contract}, nil
}

// NewBatchSettlementTransactor creates a new write-only instance of BatchSettlement, bound to a specific deployed contract.
func NewBatchSettlementTransactor(address common.Address, transactor bind.ContractTransactor) (*BatchSettlementTransactor, error) {
	contract, err := bindBatchSettlement(address, nil, transactor, nil)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementTransactor{contract: contract}, nil
}

// NewBatchSettlementFilterer creates a new log filterer instance of BatchSettlement, bound to a specific deployed contract.
func NewBatchSettlementFilterer(address common.Address, filterer bind.ContractFilterer) (*BatchSettlementFilterer, error) {
	contract, err := bindBatchSettlement(address, nil, nil, filterer)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementFilterer{contract: contract}, nil
}

// bindBatchSettlement binds a generic wrapper to an already deployed contract.
func bindBatchSettlement(address common.Address, caller bind.ContractCaller, transactor bind.ContractTransactor, filterer bind.ContractFilterer) (*bind.BoundContract, error) {
	parsed, err := BatchSettlementMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return bind.NewBoundContract(address, *parsed, caller, transactor, filterer), nil
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_BatchSettlement *BatchSettlementRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _BatchSettlement.Contract.BatchSettlementCaller.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_BatchSettlement *BatchSettlementRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _BatchSettlement.Contract.BatchSettlementTransactor.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_BatchSettlement *BatchSettlementRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _BatchSettlement.Contract.BatchSettlementTransactor.contract.Transact(opts, method, params...)
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_BatchSettlement *BatchSettlementCallerRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _BatchSettlement.Contract.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_BatchSettlement *BatchSettlementTransactorRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _BatchSettlement.Contract.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_BatchSettlement *BatchSettlementTransactorRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _BatchSettlement.Contract.contract.Transact(opts, method, params...)
}

// CHANNELCONFIGTYPEHASH is a free data retrieval call binding the contract method 0x8e4a68ac.
//
// Solidity: function CHANNEL_CONFIG_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) CHANNELCONFIGTYPEHASH(opts *bind.CallOpts) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "CHANNEL_CONFIG_TYPEHASH")

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// CHANNELCONFIGTYPEHASH is a free data retrieval call binding the contract method 0x8e4a68ac.
//
// Solidity: function CHANNEL_CONFIG_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) CHANNELCONFIGTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CHANNELCONFIGTYPEHASH(&_BatchSettlement.CallOpts)
}

// CHANNELCONFIGTYPEHASH is a free data retrieval call binding the contract method 0x8e4a68ac.
//
// Solidity: function CHANNEL_CONFIG_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) CHANNELCONFIGTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CHANNELCONFIGTYPEHASH(&_BatchSettlement.CallOpts)
}

// CLAIMBATCHTYPEHASH is a free data retrieval call binding the contract method 0x53ab0fae.
//
// Solidity: function CLAIM_BATCH_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) CLAIMBATCHTYPEHASH(opts *bind.CallOpts) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "CLAIM_BATCH_TYPEHASH")

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// CLAIMBATCHTYPEHASH is a free data retrieval call binding the contract method 0x53ab0fae.
//
// Solidity: function CLAIM_BATCH_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) CLAIMBATCHTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CLAIMBATCHTYPEHASH(&_BatchSettlement.CallOpts)
}

// CLAIMBATCHTYPEHASH is a free data retrieval call binding the contract method 0x53ab0fae.
//
// Solidity: function CLAIM_BATCH_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) CLAIMBATCHTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CLAIMBATCHTYPEHASH(&_BatchSettlement.CallOpts)
}

// CLAIMENTRYTYPEHASH is a free data retrieval call binding the contract method 0xba94ec0d.
//
// Solidity: function CLAIM_ENTRY_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) CLAIMENTRYTYPEHASH(opts *bind.CallOpts) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "CLAIM_ENTRY_TYPEHASH")

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// CLAIMENTRYTYPEHASH is a free data retrieval call binding the contract method 0xba94ec0d.
//
// Solidity: function CLAIM_ENTRY_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) CLAIMENTRYTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CLAIMENTRYTYPEHASH(&_BatchSettlement.CallOpts)
}

// CLAIMENTRYTYPEHASH is a free data retrieval call binding the contract method 0xba94ec0d.
//
// Solidity: function CLAIM_ENTRY_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) CLAIMENTRYTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.CLAIMENTRYTYPEHASH(&_BatchSettlement.CallOpts)
}

// MAXWITHDRAWDELAY is a free data retrieval call binding the contract method 0x1fc3277d.
//
// Solidity: function MAX_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementCaller) MAXWITHDRAWDELAY(opts *bind.CallOpts) (*big.Int, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "MAX_WITHDRAW_DELAY")

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// MAXWITHDRAWDELAY is a free data retrieval call binding the contract method 0x1fc3277d.
//
// Solidity: function MAX_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementSession) MAXWITHDRAWDELAY() (*big.Int, error) {
	return _BatchSettlement.Contract.MAXWITHDRAWDELAY(&_BatchSettlement.CallOpts)
}

// MAXWITHDRAWDELAY is a free data retrieval call binding the contract method 0x1fc3277d.
//
// Solidity: function MAX_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementCallerSession) MAXWITHDRAWDELAY() (*big.Int, error) {
	return _BatchSettlement.Contract.MAXWITHDRAWDELAY(&_BatchSettlement.CallOpts)
}

// MINWITHDRAWDELAY is a free data retrieval call binding the contract method 0xae159439.
//
// Solidity: function MIN_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementCaller) MINWITHDRAWDELAY(opts *bind.CallOpts) (*big.Int, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "MIN_WITHDRAW_DELAY")

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// MINWITHDRAWDELAY is a free data retrieval call binding the contract method 0xae159439.
//
// Solidity: function MIN_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementSession) MINWITHDRAWDELAY() (*big.Int, error) {
	return _BatchSettlement.Contract.MINWITHDRAWDELAY(&_BatchSettlement.CallOpts)
}

// MINWITHDRAWDELAY is a free data retrieval call binding the contract method 0xae159439.
//
// Solidity: function MIN_WITHDRAW_DELAY() view returns(uint40)
func (_BatchSettlement *BatchSettlementCallerSession) MINWITHDRAWDELAY() (*big.Int, error) {
	return _BatchSettlement.Contract.MINWITHDRAWDELAY(&_BatchSettlement.CallOpts)
}

// REFUNDTYPEHASH is a free data retrieval call binding the contract method 0x1e69ef40.
//
// Solidity: function REFUND_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) REFUNDTYPEHASH(opts *bind.CallOpts) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "REFUND_TYPEHASH")

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// REFUNDTYPEHASH is a free data retrieval call binding the contract method 0x1e69ef40.
//
// Solidity: function REFUND_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) REFUNDTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.REFUNDTYPEHASH(&_BatchSettlement.CallOpts)
}

// REFUNDTYPEHASH is a free data retrieval call binding the contract method 0x1e69ef40.
//
// Solidity: function REFUND_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) REFUNDTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.REFUNDTYPEHASH(&_BatchSettlement.CallOpts)
}

// VOUCHERTYPEHASH is a free data retrieval call binding the contract method 0x94739e87.
//
// Solidity: function VOUCHER_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) VOUCHERTYPEHASH(opts *bind.CallOpts) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "VOUCHER_TYPEHASH")

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// VOUCHERTYPEHASH is a free data retrieval call binding the contract method 0x94739e87.
//
// Solidity: function VOUCHER_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) VOUCHERTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.VOUCHERTYPEHASH(&_BatchSettlement.CallOpts)
}

// VOUCHERTYPEHASH is a free data retrieval call binding the contract method 0x94739e87.
//
// Solidity: function VOUCHER_TYPEHASH() view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) VOUCHERTYPEHASH() ([32]byte, error) {
	return _BatchSettlement.Contract.VOUCHERTYPEHASH(&_BatchSettlement.CallOpts)
}

// Channels is a free data retrieval call binding the contract method 0x7a7ebd7b.
//
// Solidity: function channels(bytes32 channelId) view returns(uint128 balance, uint128 totalClaimed)
func (_BatchSettlement *BatchSettlementCaller) Channels(opts *bind.CallOpts, channelId [32]byte) (struct {
	Balance      *big.Int
	TotalClaimed *big.Int
}, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "channels", channelId)

	outstruct := new(struct {
		Balance      *big.Int
		TotalClaimed *big.Int
	})
	if err != nil {
		return *outstruct, err
	}

	outstruct.Balance = *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)
	outstruct.TotalClaimed = *abi.ConvertType(out[1], new(*big.Int)).(**big.Int)

	return *outstruct, err

}

// Channels is a free data retrieval call binding the contract method 0x7a7ebd7b.
//
// Solidity: function channels(bytes32 channelId) view returns(uint128 balance, uint128 totalClaimed)
func (_BatchSettlement *BatchSettlementSession) Channels(channelId [32]byte) (struct {
	Balance      *big.Int
	TotalClaimed *big.Int
}, error) {
	return _BatchSettlement.Contract.Channels(&_BatchSettlement.CallOpts, channelId)
}

// Channels is a free data retrieval call binding the contract method 0x7a7ebd7b.
//
// Solidity: function channels(bytes32 channelId) view returns(uint128 balance, uint128 totalClaimed)
func (_BatchSettlement *BatchSettlementCallerSession) Channels(channelId [32]byte) (struct {
	Balance      *big.Int
	TotalClaimed *big.Int
}, error) {
	return _BatchSettlement.Contract.Channels(&_BatchSettlement.CallOpts, channelId)
}

// Eip712Domain is a free data retrieval call binding the contract method 0x84b0196e.
//
// Solidity: function eip712Domain() view returns(bytes1 fields, string name, string version, uint256 chainId, address verifyingContract, bytes32 salt, uint256[] extensions)
func (_BatchSettlement *BatchSettlementCaller) Eip712Domain(opts *bind.CallOpts) (struct {
	Fields            [1]byte
	Name              string
	Version           string
	ChainId           *big.Int
	VerifyingContract common.Address
	Salt              [32]byte
	Extensions        []*big.Int
}, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "eip712Domain")

	outstruct := new(struct {
		Fields            [1]byte
		Name              string
		Version           string
		ChainId           *big.Int
		VerifyingContract common.Address
		Salt              [32]byte
		Extensions        []*big.Int
	})
	if err != nil {
		return *outstruct, err
	}

	outstruct.Fields = *abi.ConvertType(out[0], new([1]byte)).(*[1]byte)
	outstruct.Name = *abi.ConvertType(out[1], new(string)).(*string)
	outstruct.Version = *abi.ConvertType(out[2], new(string)).(*string)
	outstruct.ChainId = *abi.ConvertType(out[3], new(*big.Int)).(**big.Int)
	outstruct.VerifyingContract = *abi.ConvertType(out[4], new(common.Address)).(*common.Address)
	outstruct.Salt = *abi.ConvertType(out[5], new([32]byte)).(*[32]byte)
	outstruct.Extensions = *abi.ConvertType(out[6], new([]*big.Int)).(*[]*big.Int)

	return *outstruct, err

}

// Eip712Domain is a free data retrieval call binding the contract method 0x84b0196e.
//
// Solidity: function eip712Domain() view returns(bytes1 fields, string name, string version, uint256 chainId, address verifyingContract, bytes32 salt, uint256[] extensions)
func (_BatchSettlement *BatchSettlementSession) Eip712Domain() (struct {
	Fields            [1]byte
	Name              string
	Version           string
	ChainId           *big.Int
	VerifyingContract common.Address
	Salt              [32]byte
	Extensions        []*big.Int
}, error) {
	return _BatchSettlement.Contract.Eip712Domain(&_BatchSettlement.CallOpts)
}

// Eip712Domain is a free data retrieval call binding the contract method 0x84b0196e.
//
// Solidity: function eip712Domain() view returns(bytes1 fields, string name, string version, uint256 chainId, address verifyingContract, bytes32 salt, uint256[] extensions)
func (_BatchSettlement *BatchSettlementCallerSession) Eip712Domain() (struct {
	Fields            [1]byte
	Name              string
	Version           string
	ChainId           *big.Int
	VerifyingContract common.Address
	Salt              [32]byte
	Extensions        []*big.Int
}, error) {
	return _BatchSettlement.Contract.Eip712Domain(&_BatchSettlement.CallOpts)
}

// GetChannelId is a free data retrieval call binding the contract method 0x5e5e0b87.
//
// Solidity: function getChannelId((address,address,address,address,address,uint40,bytes32) config) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) GetChannelId(opts *bind.CallOpts, config X402BatchSettlementChannelConfig) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "getChannelId", config)

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// GetChannelId is a free data retrieval call binding the contract method 0x5e5e0b87.
//
// Solidity: function getChannelId((address,address,address,address,address,uint40,bytes32) config) view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) GetChannelId(config X402BatchSettlementChannelConfig) ([32]byte, error) {
	return _BatchSettlement.Contract.GetChannelId(&_BatchSettlement.CallOpts, config)
}

// GetChannelId is a free data retrieval call binding the contract method 0x5e5e0b87.
//
// Solidity: function getChannelId((address,address,address,address,address,uint40,bytes32) config) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) GetChannelId(config X402BatchSettlementChannelConfig) ([32]byte, error) {
	return _BatchSettlement.Contract.GetChannelId(&_BatchSettlement.CallOpts, config)
}

// GetClaimBatchDigest is a free data retrieval call binding the contract method 0x488ccc3b.
//
// Solidity: function getClaimBatchDigest((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) GetClaimBatchDigest(opts *bind.CallOpts, voucherClaims []X402BatchSettlementVoucherClaim) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "getClaimBatchDigest", voucherClaims)

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// GetClaimBatchDigest is a free data retrieval call binding the contract method 0x488ccc3b.
//
// Solidity: function getClaimBatchDigest((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) GetClaimBatchDigest(voucherClaims []X402BatchSettlementVoucherClaim) ([32]byte, error) {
	return _BatchSettlement.Contract.GetClaimBatchDigest(&_BatchSettlement.CallOpts, voucherClaims)
}

// GetClaimBatchDigest is a free data retrieval call binding the contract method 0x488ccc3b.
//
// Solidity: function getClaimBatchDigest((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) GetClaimBatchDigest(voucherClaims []X402BatchSettlementVoucherClaim) ([32]byte, error) {
	return _BatchSettlement.Contract.GetClaimBatchDigest(&_BatchSettlement.CallOpts, voucherClaims)
}

// GetRefundDigest is a free data retrieval call binding the contract method 0xe25cf189.
//
// Solidity: function getRefundDigest(bytes32 channelId, uint256 nonce, uint128 amount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) GetRefundDigest(opts *bind.CallOpts, channelId [32]byte, nonce *big.Int, amount *big.Int) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "getRefundDigest", channelId, nonce, amount)

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// GetRefundDigest is a free data retrieval call binding the contract method 0xe25cf189.
//
// Solidity: function getRefundDigest(bytes32 channelId, uint256 nonce, uint128 amount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) GetRefundDigest(channelId [32]byte, nonce *big.Int, amount *big.Int) ([32]byte, error) {
	return _BatchSettlement.Contract.GetRefundDigest(&_BatchSettlement.CallOpts, channelId, nonce, amount)
}

// GetRefundDigest is a free data retrieval call binding the contract method 0xe25cf189.
//
// Solidity: function getRefundDigest(bytes32 channelId, uint256 nonce, uint128 amount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) GetRefundDigest(channelId [32]byte, nonce *big.Int, amount *big.Int) ([32]byte, error) {
	return _BatchSettlement.Contract.GetRefundDigest(&_BatchSettlement.CallOpts, channelId, nonce, amount)
}

// GetVoucherDigest is a free data retrieval call binding the contract method 0x862bb199.
//
// Solidity: function getVoucherDigest(bytes32 channelId, uint128 maxClaimableAmount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCaller) GetVoucherDigest(opts *bind.CallOpts, channelId [32]byte, maxClaimableAmount *big.Int) ([32]byte, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "getVoucherDigest", channelId, maxClaimableAmount)

	if err != nil {
		return *new([32]byte), err
	}

	out0 := *abi.ConvertType(out[0], new([32]byte)).(*[32]byte)

	return out0, err

}

// GetVoucherDigest is a free data retrieval call binding the contract method 0x862bb199.
//
// Solidity: function getVoucherDigest(bytes32 channelId, uint128 maxClaimableAmount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementSession) GetVoucherDigest(channelId [32]byte, maxClaimableAmount *big.Int) ([32]byte, error) {
	return _BatchSettlement.Contract.GetVoucherDigest(&_BatchSettlement.CallOpts, channelId, maxClaimableAmount)
}

// GetVoucherDigest is a free data retrieval call binding the contract method 0x862bb199.
//
// Solidity: function getVoucherDigest(bytes32 channelId, uint128 maxClaimableAmount) view returns(bytes32)
func (_BatchSettlement *BatchSettlementCallerSession) GetVoucherDigest(channelId [32]byte, maxClaimableAmount *big.Int) ([32]byte, error) {
	return _BatchSettlement.Contract.GetVoucherDigest(&_BatchSettlement.CallOpts, channelId, maxClaimableAmount)
}

// PendingWithdrawals is a free data retrieval call binding the contract method 0xb7f06ebe.
//
// Solidity: function pendingWithdrawals(bytes32 channelId) view returns(uint128 amount, uint40 initiatedAt)
func (_BatchSettlement *BatchSettlementCaller) PendingWithdrawals(opts *bind.CallOpts, channelId [32]byte) (struct {
	Amount      *big.Int
	InitiatedAt *big.Int
}, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "pendingWithdrawals", channelId)

	outstruct := new(struct {
		Amount      *big.Int
		InitiatedAt *big.Int
	})
	if err != nil {
		return *outstruct, err
	}

	outstruct.Amount = *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)
	outstruct.InitiatedAt = *abi.ConvertType(out[1], new(*big.Int)).(**big.Int)

	return *outstruct, err

}

// PendingWithdrawals is a free data retrieval call binding the contract method 0xb7f06ebe.
//
// Solidity: function pendingWithdrawals(bytes32 channelId) view returns(uint128 amount, uint40 initiatedAt)
func (_BatchSettlement *BatchSettlementSession) PendingWithdrawals(channelId [32]byte) (struct {
	Amount      *big.Int
	InitiatedAt *big.Int
}, error) {
	return _BatchSettlement.Contract.PendingWithdrawals(&_BatchSettlement.CallOpts, channelId)
}

// PendingWithdrawals is a free data retrieval call binding the contract method 0xb7f06ebe.
//
// Solidity: function pendingWithdrawals(bytes32 channelId) view returns(uint128 amount, uint40 initiatedAt)
func (_BatchSettlement *BatchSettlementCallerSession) PendingWithdrawals(channelId [32]byte) (struct {
	Amount      *big.Int
	InitiatedAt *big.Int
}, error) {
	return _BatchSettlement.Contract.PendingWithdrawals(&_BatchSettlement.CallOpts, channelId)
}

// Receivers is a free data retrieval call binding the contract method 0x21ff6389.
//
// Solidity: function receivers(address receiver, address token) view returns(uint128 totalClaimed, uint128 totalSettled)
func (_BatchSettlement *BatchSettlementCaller) Receivers(opts *bind.CallOpts, receiver common.Address, token common.Address) (struct {
	TotalClaimed *big.Int
	TotalSettled *big.Int
}, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "receivers", receiver, token)

	outstruct := new(struct {
		TotalClaimed *big.Int
		TotalSettled *big.Int
	})
	if err != nil {
		return *outstruct, err
	}

	outstruct.TotalClaimed = *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)
	outstruct.TotalSettled = *abi.ConvertType(out[1], new(*big.Int)).(**big.Int)

	return *outstruct, err

}

// Receivers is a free data retrieval call binding the contract method 0x21ff6389.
//
// Solidity: function receivers(address receiver, address token) view returns(uint128 totalClaimed, uint128 totalSettled)
func (_BatchSettlement *BatchSettlementSession) Receivers(receiver common.Address, token common.Address) (struct {
	TotalClaimed *big.Int
	TotalSettled *big.Int
}, error) {
	return _BatchSettlement.Contract.Receivers(&_BatchSettlement.CallOpts, receiver, token)
}

// Receivers is a free data retrieval call binding the contract method 0x21ff6389.
//
// Solidity: function receivers(address receiver, address token) view returns(uint128 totalClaimed, uint128 totalSettled)
func (_BatchSettlement *BatchSettlementCallerSession) Receivers(receiver common.Address, token common.Address) (struct {
	TotalClaimed *big.Int
	TotalSettled *big.Int
}, error) {
	return _BatchSettlement.Contract.Receivers(&_BatchSettlement.CallOpts, receiver, token)
}

// RefundNonce is a free data retrieval call binding the contract method 0xf0dc792e.
//
// Solidity: function refundNonce(bytes32 channelId) view returns(uint256)
func (_BatchSettlement *BatchSettlementCaller) RefundNonce(opts *bind.CallOpts, channelId [32]byte) (*big.Int, error) {
	var out []interface{}
	err := _BatchSettlement.contract.Call(opts, &out, "refundNonce", channelId)

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// RefundNonce is a free data retrieval call binding the contract method 0xf0dc792e.
//
// Solidity: function refundNonce(bytes32 channelId) view returns(uint256)
func (_BatchSettlement *BatchSettlementSession) RefundNonce(channelId [32]byte) (*big.Int, error) {
	return _BatchSettlement.Contract.RefundNonce(&_BatchSettlement.CallOpts, channelId)
}

// RefundNonce is a free data retrieval call binding the contract method 0xf0dc792e.
//
// Solidity: function refundNonce(bytes32 channelId) view returns(uint256)
func (_BatchSettlement *BatchSettlementCallerSession) RefundNonce(channelId [32]byte) (*big.Int, error) {
	return _BatchSettlement.Contract.RefundNonce(&_BatchSettlement.CallOpts, channelId)
}

// Claim is a paid mutator transaction binding the contract method 0x29237b0c.
//
// Solidity: function claim((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) returns()
func (_BatchSettlement *BatchSettlementTransactor) Claim(opts *bind.TransactOpts, voucherClaims []X402BatchSettlementVoucherClaim) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "claim", voucherClaims)
}

// Claim is a paid mutator transaction binding the contract method 0x29237b0c.
//
// Solidity: function claim((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) returns()
func (_BatchSettlement *BatchSettlementSession) Claim(voucherClaims []X402BatchSettlementVoucherClaim) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Claim(&_BatchSettlement.TransactOpts, voucherClaims)
}

// Claim is a paid mutator transaction binding the contract method 0x29237b0c.
//
// Solidity: function claim((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) Claim(voucherClaims []X402BatchSettlementVoucherClaim) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Claim(&_BatchSettlement.TransactOpts, voucherClaims)
}

// ClaimWithSignature is a paid mutator transaction binding the contract method 0xe43ce1f2.
//
// Solidity: function claimWithSignature((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims, bytes authorizerSignature) returns()
func (_BatchSettlement *BatchSettlementTransactor) ClaimWithSignature(opts *bind.TransactOpts, voucherClaims []X402BatchSettlementVoucherClaim, authorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "claimWithSignature", voucherClaims, authorizerSignature)
}

// ClaimWithSignature is a paid mutator transaction binding the contract method 0xe43ce1f2.
//
// Solidity: function claimWithSignature((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims, bytes authorizerSignature) returns()
func (_BatchSettlement *BatchSettlementSession) ClaimWithSignature(voucherClaims []X402BatchSettlementVoucherClaim, authorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.ClaimWithSignature(&_BatchSettlement.TransactOpts, voucherClaims, authorizerSignature)
}

// ClaimWithSignature is a paid mutator transaction binding the contract method 0xe43ce1f2.
//
// Solidity: function claimWithSignature((((address,address,address,address,address,uint40,bytes32),uint128),bytes,uint128)[] voucherClaims, bytes authorizerSignature) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) ClaimWithSignature(voucherClaims []X402BatchSettlementVoucherClaim, authorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.ClaimWithSignature(&_BatchSettlement.TransactOpts, voucherClaims, authorizerSignature)
}

// Deposit is a paid mutator transaction binding the contract method 0x140f1e75.
//
// Solidity: function deposit((address,address,address,address,address,uint40,bytes32) config, uint128 amount, address collector, bytes collectorData) returns()
func (_BatchSettlement *BatchSettlementTransactor) Deposit(opts *bind.TransactOpts, config X402BatchSettlementChannelConfig, amount *big.Int, collector common.Address, collectorData []byte) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "deposit", config, amount, collector, collectorData)
}

// Deposit is a paid mutator transaction binding the contract method 0x140f1e75.
//
// Solidity: function deposit((address,address,address,address,address,uint40,bytes32) config, uint128 amount, address collector, bytes collectorData) returns()
func (_BatchSettlement *BatchSettlementSession) Deposit(config X402BatchSettlementChannelConfig, amount *big.Int, collector common.Address, collectorData []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Deposit(&_BatchSettlement.TransactOpts, config, amount, collector, collectorData)
}

// Deposit is a paid mutator transaction binding the contract method 0x140f1e75.
//
// Solidity: function deposit((address,address,address,address,address,uint40,bytes32) config, uint128 amount, address collector, bytes collectorData) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) Deposit(config X402BatchSettlementChannelConfig, amount *big.Int, collector common.Address, collectorData []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Deposit(&_BatchSettlement.TransactOpts, config, amount, collector, collectorData)
}

// FinalizeWithdraw is a paid mutator transaction binding the contract method 0xe88377b1.
//
// Solidity: function finalizeWithdraw((address,address,address,address,address,uint40,bytes32) config) returns()
func (_BatchSettlement *BatchSettlementTransactor) FinalizeWithdraw(opts *bind.TransactOpts, config X402BatchSettlementChannelConfig) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "finalizeWithdraw", config)
}

// FinalizeWithdraw is a paid mutator transaction binding the contract method 0xe88377b1.
//
// Solidity: function finalizeWithdraw((address,address,address,address,address,uint40,bytes32) config) returns()
func (_BatchSettlement *BatchSettlementSession) FinalizeWithdraw(config X402BatchSettlementChannelConfig) (*types.Transaction, error) {
	return _BatchSettlement.Contract.FinalizeWithdraw(&_BatchSettlement.TransactOpts, config)
}

// FinalizeWithdraw is a paid mutator transaction binding the contract method 0xe88377b1.
//
// Solidity: function finalizeWithdraw((address,address,address,address,address,uint40,bytes32) config) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) FinalizeWithdraw(config X402BatchSettlementChannelConfig) (*types.Transaction, error) {
	return _BatchSettlement.Contract.FinalizeWithdraw(&_BatchSettlement.TransactOpts, config)
}

// InitiateWithdraw is a paid mutator transaction binding the contract method 0xcf5cf3dc.
//
// Solidity: function initiateWithdraw((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementTransactor) InitiateWithdraw(opts *bind.TransactOpts, config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "initiateWithdraw", config, amount)
}

// InitiateWithdraw is a paid mutator transaction binding the contract method 0xcf5cf3dc.
//
// Solidity: function initiateWithdraw((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementSession) InitiateWithdraw(config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.Contract.InitiateWithdraw(&_BatchSettlement.TransactOpts, config, amount)
}

// InitiateWithdraw is a paid mutator transaction binding the contract method 0xcf5cf3dc.
//
// Solidity: function initiateWithdraw((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) InitiateWithdraw(config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.Contract.InitiateWithdraw(&_BatchSettlement.TransactOpts, config, amount)
}

// Multicall is a paid mutator transaction binding the contract method 0xac9650d8.
//
// Solidity: function multicall(bytes[] data) returns(bytes[] results)
func (_BatchSettlement *BatchSettlementTransactor) Multicall(opts *bind.TransactOpts, data [][]byte) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "multicall", data)
}

// Multicall is a paid mutator transaction binding the contract method 0xac9650d8.
//
// Solidity: function multicall(bytes[] data) returns(bytes[] results)
func (_BatchSettlement *BatchSettlementSession) Multicall(data [][]byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Multicall(&_BatchSettlement.TransactOpts, data)
}

// Multicall is a paid mutator transaction binding the contract method 0xac9650d8.
//
// Solidity: function multicall(bytes[] data) returns(bytes[] results)
func (_BatchSettlement *BatchSettlementTransactorSession) Multicall(data [][]byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Multicall(&_BatchSettlement.TransactOpts, data)
}

// Refund is a paid mutator transaction binding the contract method 0xdce4bfae.
//
// Solidity: function refund((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementTransactor) Refund(opts *bind.TransactOpts, config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "refund", config, amount)
}

// Refund is a paid mutator transaction binding the contract method 0xdce4bfae.
//
// Solidity: function refund((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementSession) Refund(config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Refund(&_BatchSettlement.TransactOpts, config, amount)
}

// Refund is a paid mutator transaction binding the contract method 0xdce4bfae.
//
// Solidity: function refund((address,address,address,address,address,uint40,bytes32) config, uint128 amount) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) Refund(config X402BatchSettlementChannelConfig, amount *big.Int) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Refund(&_BatchSettlement.TransactOpts, config, amount)
}

// RefundWithSignature is a paid mutator transaction binding the contract method 0xb77433e9.
//
// Solidity: function refundWithSignature((address,address,address,address,address,uint40,bytes32) config, uint128 amount, uint256 nonce, bytes receiverAuthorizerSignature) returns()
func (_BatchSettlement *BatchSettlementTransactor) RefundWithSignature(opts *bind.TransactOpts, config X402BatchSettlementChannelConfig, amount *big.Int, nonce *big.Int, receiverAuthorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "refundWithSignature", config, amount, nonce, receiverAuthorizerSignature)
}

// RefundWithSignature is a paid mutator transaction binding the contract method 0xb77433e9.
//
// Solidity: function refundWithSignature((address,address,address,address,address,uint40,bytes32) config, uint128 amount, uint256 nonce, bytes receiverAuthorizerSignature) returns()
func (_BatchSettlement *BatchSettlementSession) RefundWithSignature(config X402BatchSettlementChannelConfig, amount *big.Int, nonce *big.Int, receiverAuthorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.RefundWithSignature(&_BatchSettlement.TransactOpts, config, amount, nonce, receiverAuthorizerSignature)
}

// RefundWithSignature is a paid mutator transaction binding the contract method 0xb77433e9.
//
// Solidity: function refundWithSignature((address,address,address,address,address,uint40,bytes32) config, uint128 amount, uint256 nonce, bytes receiverAuthorizerSignature) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) RefundWithSignature(config X402BatchSettlementChannelConfig, amount *big.Int, nonce *big.Int, receiverAuthorizerSignature []byte) (*types.Transaction, error) {
	return _BatchSettlement.Contract.RefundWithSignature(&_BatchSettlement.TransactOpts, config, amount, nonce, receiverAuthorizerSignature)
}

// Settle is a paid mutator transaction binding the contract method 0x9db32a8f.
//
// Solidity: function settle(address receiver, address token) returns()
func (_BatchSettlement *BatchSettlementTransactor) Settle(opts *bind.TransactOpts, receiver common.Address, token common.Address) (*types.Transaction, error) {
	return _BatchSettlement.contract.Transact(opts, "settle", receiver, token)
}

// Settle is a paid mutator transaction binding the contract method 0x9db32a8f.
//
// Solidity: function settle(address receiver, address token) returns()
func (_BatchSettlement *BatchSettlementSession) Settle(receiver common.Address, token common.Address) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Settle(&_BatchSettlement.TransactOpts, receiver, token)
}

// Settle is a paid mutator transaction binding the contract method 0x9db32a8f.
//
// Solidity: function settle(address receiver, address token) returns()
func (_BatchSettlement *BatchSettlementTransactorSession) Settle(receiver common.Address, token common.Address) (*types.Transaction, error) {
	return _BatchSettlement.Contract.Settle(&_BatchSettlement.TransactOpts, receiver, token)
}

// BatchSettlementChannelClosedIterator is returned from FilterChannelClosed and is used to iterate over the raw logs and unpacked data for ChannelClosed events raised by the BatchSettlement contract.
type BatchSettlementChannelClosedIterator struct {
	Event *BatchSettlementChannelClosed // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementChannelClosedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementChannelClosed)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementChannelClosed)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementChannelClosedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementChannelClosedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementChannelClosed represents a ChannelClosed event raised by the BatchSettlement contract.
type BatchSettlementChannelClosed struct {
	ChannelId [32]byte
	Config    X402BatchSettlementChannelConfig
	Raw       types.Log // Blockchain specific contextual infos
}

// FilterChannelClosed is a free log retrieval operation binding the contract event 0x8d5942f197f362dfd44dfdc1b0b7a9721c9151b67f55817c83349271d3c08d37.
//
// Solidity: event ChannelClosed(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) FilterChannelClosed(opts *bind.FilterOpts, channelId [][32]byte) (*BatchSettlementChannelClosedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "ChannelClosed", channelIdRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementChannelClosedIterator{contract: _BatchSettlement.contract, event: "ChannelClosed", logs: logs, sub: sub}, nil
}

// WatchChannelClosed is a free log subscription operation binding the contract event 0x8d5942f197f362dfd44dfdc1b0b7a9721c9151b67f55817c83349271d3c08d37.
//
// Solidity: event ChannelClosed(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) WatchChannelClosed(opts *bind.WatchOpts, sink chan<- *BatchSettlementChannelClosed, channelId [][32]byte) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "ChannelClosed", channelIdRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementChannelClosed)
				if err := _BatchSettlement.contract.UnpackLog(event, "ChannelClosed", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseChannelClosed is a log parse operation binding the contract event 0x8d5942f197f362dfd44dfdc1b0b7a9721c9151b67f55817c83349271d3c08d37.
//
// Solidity: event ChannelClosed(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) ParseChannelClosed(log types.Log) (*BatchSettlementChannelClosed, error) {
	event := new(BatchSettlementChannelClosed)
	if err := _BatchSettlement.contract.UnpackLog(event, "ChannelClosed", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementChannelCreatedIterator is returned from FilterChannelCreated and is used to iterate over the raw logs and unpacked data for ChannelCreated events raised by the BatchSettlement contract.
type BatchSettlementChannelCreatedIterator struct {
	Event *BatchSettlementChannelCreated // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementChannelCreatedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementChannelCreated)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementChannelCreated)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementChannelCreatedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementChannelCreatedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementChannelCreated represents a ChannelCreated event raised by the BatchSettlement contract.
type BatchSettlementChannelCreated struct {
	ChannelId [32]byte
	Config    X402BatchSettlementChannelConfig
	Raw       types.Log // Blockchain specific contextual infos
}

// FilterChannelCreated is a free log retrieval operation binding the contract event 0x69d8248d5566bdb2ebc4d218970710d8378a2ff9b709a999e052b71970f808fa.
//
// Solidity: event ChannelCreated(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) FilterChannelCreated(opts *bind.FilterOpts, channelId [][32]byte) (*BatchSettlementChannelCreatedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "ChannelCreated", channelIdRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementChannelCreatedIterator{contract: _BatchSettlement.contract, event: "ChannelCreated", logs: logs, sub: sub}, nil
}

// WatchChannelCreated is a free log subscription operation binding the contract event 0x69d8248d5566bdb2ebc4d218970710d8378a2ff9b709a999e052b71970f808fa.
//
// Solidity: event ChannelCreated(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) WatchChannelCreated(opts *bind.WatchOpts, sink chan<- *BatchSettlementChannelCreated, channelId [][32]byte) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "ChannelCreated", channelIdRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementChannelCreated)
				if err := _BatchSettlement.contract.UnpackLog(event, "ChannelCreated", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseChannelCreated is a log parse operation binding the contract event 0x69d8248d5566bdb2ebc4d218970710d8378a2ff9b709a999e052b71970f808fa.
//
// Solidity: event ChannelCreated(bytes32 indexed channelId, (address,address,address,address,address,uint40,bytes32) config)
func (_BatchSettlement *BatchSettlementFilterer) ParseChannelCreated(log types.Log) (*BatchSettlementChannelCreated, error) {
	event := new(BatchSettlementChannelCreated)
	if err := _BatchSettlement.contract.UnpackLog(event, "ChannelCreated", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementClaimedIterator is returned from FilterClaimed and is used to iterate over the raw logs and unpacked data for Claimed events raised by the BatchSettlement contract.
type BatchSettlementClaimedIterator struct {
	Event *BatchSettlementClaimed // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementClaimedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementClaimed)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementClaimed)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementClaimedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementClaimedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementClaimed represents a Claimed event raised by the BatchSettlement contract.
type BatchSettlementClaimed struct {
	ChannelId       [32]byte
	Sender          common.Address
	ClaimAmount     *big.Int
	NewTotalClaimed *big.Int
	Raw             types.Log // Blockchain specific contextual infos
}

// FilterClaimed is a free log retrieval operation binding the contract event 0x36bd546bb573e8921fdbfd934bbed62d872796b01792cd240cce27f79dd3eddd.
//
// Solidity: event Claimed(bytes32 indexed channelId, address indexed sender, uint128 claimAmount, uint128 newTotalClaimed)
func (_BatchSettlement *BatchSettlementFilterer) FilterClaimed(opts *bind.FilterOpts, channelId [][32]byte, sender []common.Address) (*BatchSettlementClaimedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "Claimed", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementClaimedIterator{contract: _BatchSettlement.contract, event: "Claimed", logs: logs, sub: sub}, nil
}

// WatchClaimed is a free log subscription operation binding the contract event 0x36bd546bb573e8921fdbfd934bbed62d872796b01792cd240cce27f79dd3eddd.
//
// Solidity: event Claimed(bytes32 indexed channelId, address indexed sender, uint128 claimAmount, uint128 newTotalClaimed)
func (_BatchSettlement *BatchSettlementFilterer) WatchClaimed(opts *bind.WatchOpts, sink chan<- *BatchSettlementClaimed, channelId [][32]byte, sender []common.Address) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "Claimed", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementClaimed)
				if err := _BatchSettlement.contract.UnpackLog(event, "Claimed", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseClaimed is a log parse operation binding the contract event 0x36bd546bb573e8921fdbfd934bbed62d872796b01792cd240cce27f79dd3eddd.
//
// Solidity: event Claimed(bytes32 indexed channelId, address indexed sender, uint128 claimAmount, uint128 newTotalClaimed)
func (_BatchSettlement *BatchSettlementFilterer) ParseClaimed(log types.Log) (*BatchSettlementClaimed, error) {
	event := new(BatchSettlementClaimed)
	if err := _BatchSettlement.contract.UnpackLog(event, "Claimed", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementDepositedIterator is returned from FilterDeposited and is used to iterate over the raw logs and unpacked data for Deposited events raised by the BatchSettlement contract.
type BatchSettlementDepositedIterator struct {
	Event *BatchSettlementDeposited // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementDepositedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementDeposited)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementDeposited)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementDepositedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementDepositedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementDeposited represents a Deposited event raised by the BatchSettlement contract.
type BatchSettlementDeposited struct {
	ChannelId  [32]byte
	Sender     common.Address
	Amount     *big.Int
	NewBalance *big.Int
	Raw        types.Log // Blockchain specific contextual infos
}

// FilterDeposited is a free log retrieval operation binding the contract event 0x6c2a09353b5e75e70d0b9778b80a413809bb235d46c211811c474b3346791d89.
//
// Solidity: event Deposited(bytes32 indexed channelId, address indexed sender, uint128 amount, uint128 newBalance)
func (_BatchSettlement *BatchSettlementFilterer) FilterDeposited(opts *bind.FilterOpts, channelId [][32]byte, sender []common.Address) (*BatchSettlementDepositedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "Deposited", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementDepositedIterator{contract: _BatchSettlement.contract, event: "Deposited", logs: logs, sub: sub}, nil
}

// WatchDeposited is a free log subscription operation binding the contract event 0x6c2a09353b5e75e70d0b9778b80a413809bb235d46c211811c474b3346791d89.
//
// Solidity: event Deposited(bytes32 indexed channelId, address indexed sender, uint128 amount, uint128 newBalance)
func (_BatchSettlement *BatchSettlementFilterer) WatchDeposited(opts *bind.WatchOpts, sink chan<- *BatchSettlementDeposited, channelId [][32]byte, sender []common.Address) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "Deposited", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementDeposited)
				if err := _BatchSettlement.contract.UnpackLog(event, "Deposited", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseDeposited is a log parse operation binding the contract event 0x6c2a09353b5e75e70d0b9778b80a413809bb235d46c211811c474b3346791d89.
//
// Solidity: event Deposited(bytes32 indexed channelId, address indexed sender, uint128 amount, uint128 newBalance)
func (_BatchSettlement *BatchSettlementFilterer) ParseDeposited(log types.Log) (*BatchSettlementDeposited, error) {
	event := new(BatchSettlementDeposited)
	if err := _BatchSettlement.contract.UnpackLog(event, "Deposited", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementEIP712DomainChangedIterator is returned from FilterEIP712DomainChanged and is used to iterate over the raw logs and unpacked data for EIP712DomainChanged events raised by the BatchSettlement contract.
type BatchSettlementEIP712DomainChangedIterator struct {
	Event *BatchSettlementEIP712DomainChanged // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementEIP712DomainChangedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementEIP712DomainChanged)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementEIP712DomainChanged)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementEIP712DomainChangedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementEIP712DomainChangedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementEIP712DomainChanged represents a EIP712DomainChanged event raised by the BatchSettlement contract.
type BatchSettlementEIP712DomainChanged struct {
	Raw types.Log // Blockchain specific contextual infos
}

// FilterEIP712DomainChanged is a free log retrieval operation binding the contract event 0x0a6387c9ea3628b88a633bb4f3b151770f70085117a15f9bf3787cda53f13d31.
//
// Solidity: event EIP712DomainChanged()
func (_BatchSettlement *BatchSettlementFilterer) FilterEIP712DomainChanged(opts *bind.FilterOpts) (*BatchSettlementEIP712DomainChangedIterator, error) {

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "EIP712DomainChanged")
	if err != nil {
		return nil, err
	}
	return &BatchSettlementEIP712DomainChangedIterator{contract: _BatchSettlement.contract, event: "EIP712DomainChanged", logs: logs, sub: sub}, nil
}

// WatchEIP712DomainChanged is a free log subscription operation binding the contract event 0x0a6387c9ea3628b88a633bb4f3b151770f70085117a15f9bf3787cda53f13d31.
//
// Solidity: event EIP712DomainChanged()
func (_BatchSettlement *BatchSettlementFilterer) WatchEIP712DomainChanged(opts *bind.WatchOpts, sink chan<- *BatchSettlementEIP712DomainChanged) (event.Subscription, error) {

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "EIP712DomainChanged")
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementEIP712DomainChanged)
				if err := _BatchSettlement.contract.UnpackLog(event, "EIP712DomainChanged", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseEIP712DomainChanged is a log parse operation binding the contract event 0x0a6387c9ea3628b88a633bb4f3b151770f70085117a15f9bf3787cda53f13d31.
//
// Solidity: event EIP712DomainChanged()
func (_BatchSettlement *BatchSettlementFilterer) ParseEIP712DomainChanged(log types.Log) (*BatchSettlementEIP712DomainChanged, error) {
	event := new(BatchSettlementEIP712DomainChanged)
	if err := _BatchSettlement.contract.UnpackLog(event, "EIP712DomainChanged", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementRefundedIterator is returned from FilterRefunded and is used to iterate over the raw logs and unpacked data for Refunded events raised by the BatchSettlement contract.
type BatchSettlementRefundedIterator struct {
	Event *BatchSettlementRefunded // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementRefundedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementRefunded)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementRefunded)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementRefundedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementRefundedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementRefunded represents a Refunded event raised by the BatchSettlement contract.
type BatchSettlementRefunded struct {
	ChannelId [32]byte
	Sender    common.Address
	Amount    *big.Int
	Raw       types.Log // Blockchain specific contextual infos
}

// FilterRefunded is a free log retrieval operation binding the contract event 0xa84286cf8ebc7903a663c77c8d99aa92b600d4c2fcca872a5d4a663db4eb394b.
//
// Solidity: event Refunded(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) FilterRefunded(opts *bind.FilterOpts, channelId [][32]byte, sender []common.Address) (*BatchSettlementRefundedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "Refunded", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementRefundedIterator{contract: _BatchSettlement.contract, event: "Refunded", logs: logs, sub: sub}, nil
}

// WatchRefunded is a free log subscription operation binding the contract event 0xa84286cf8ebc7903a663c77c8d99aa92b600d4c2fcca872a5d4a663db4eb394b.
//
// Solidity: event Refunded(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) WatchRefunded(opts *bind.WatchOpts, sink chan<- *BatchSettlementRefunded, channelId [][32]byte, sender []common.Address) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "Refunded", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementRefunded)
				if err := _BatchSettlement.contract.UnpackLog(event, "Refunded", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseRefunded is a log parse operation binding the contract event 0xa84286cf8ebc7903a663c77c8d99aa92b600d4c2fcca872a5d4a663db4eb394b.
//
// Solidity: event Refunded(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) ParseRefunded(log types.Log) (*BatchSettlementRefunded, error) {
	event := new(BatchSettlementRefunded)
	if err := _BatchSettlement.contract.UnpackLog(event, "Refunded", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementSettledIterator is returned from FilterSettled and is used to iterate over the raw logs and unpacked data for Settled events raised by the BatchSettlement contract.
type BatchSettlementSettledIterator struct {
	Event *BatchSettlementSettled // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementSettledIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementSettled)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementSettled)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementSettledIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementSettledIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementSettled represents a Settled event raised by the BatchSettlement contract.
type BatchSettlementSettled struct {
	Receiver common.Address
	Token    common.Address
	Sender   common.Address
	Amount   *big.Int
	Raw      types.Log // Blockchain specific contextual infos
}

// FilterSettled is a free log retrieval operation binding the contract event 0x7337b4386b690fdb8ba66905b92b9d45d33bc6626ee2620c905fb150ec0cc47d.
//
// Solidity: event Settled(address indexed receiver, address indexed token, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) FilterSettled(opts *bind.FilterOpts, receiver []common.Address, token []common.Address, sender []common.Address) (*BatchSettlementSettledIterator, error) {

	var receiverRule []interface{}
	for _, receiverItem := range receiver {
		receiverRule = append(receiverRule, receiverItem)
	}
	var tokenRule []interface{}
	for _, tokenItem := range token {
		tokenRule = append(tokenRule, tokenItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "Settled", receiverRule, tokenRule, senderRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementSettledIterator{contract: _BatchSettlement.contract, event: "Settled", logs: logs, sub: sub}, nil
}

// WatchSettled is a free log subscription operation binding the contract event 0x7337b4386b690fdb8ba66905b92b9d45d33bc6626ee2620c905fb150ec0cc47d.
//
// Solidity: event Settled(address indexed receiver, address indexed token, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) WatchSettled(opts *bind.WatchOpts, sink chan<- *BatchSettlementSettled, receiver []common.Address, token []common.Address, sender []common.Address) (event.Subscription, error) {

	var receiverRule []interface{}
	for _, receiverItem := range receiver {
		receiverRule = append(receiverRule, receiverItem)
	}
	var tokenRule []interface{}
	for _, tokenItem := range token {
		tokenRule = append(tokenRule, tokenItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "Settled", receiverRule, tokenRule, senderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementSettled)
				if err := _BatchSettlement.contract.UnpackLog(event, "Settled", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseSettled is a log parse operation binding the contract event 0x7337b4386b690fdb8ba66905b92b9d45d33bc6626ee2620c905fb150ec0cc47d.
//
// Solidity: event Settled(address indexed receiver, address indexed token, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) ParseSettled(log types.Log) (*BatchSettlementSettled, error) {
	event := new(BatchSettlementSettled)
	if err := _BatchSettlement.contract.UnpackLog(event, "Settled", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementWithdrawFinalizedIterator is returned from FilterWithdrawFinalized and is used to iterate over the raw logs and unpacked data for WithdrawFinalized events raised by the BatchSettlement contract.
type BatchSettlementWithdrawFinalizedIterator struct {
	Event *BatchSettlementWithdrawFinalized // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementWithdrawFinalizedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementWithdrawFinalized)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementWithdrawFinalized)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementWithdrawFinalizedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementWithdrawFinalizedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementWithdrawFinalized represents a WithdrawFinalized event raised by the BatchSettlement contract.
type BatchSettlementWithdrawFinalized struct {
	ChannelId [32]byte
	Sender    common.Address
	Amount    *big.Int
	Raw       types.Log // Blockchain specific contextual infos
}

// FilterWithdrawFinalized is a free log retrieval operation binding the contract event 0x546ce1e2242cd930c196bd08b894443562d709b4fffe4f028a75a6d233efc6e3.
//
// Solidity: event WithdrawFinalized(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) FilterWithdrawFinalized(opts *bind.FilterOpts, channelId [][32]byte, sender []common.Address) (*BatchSettlementWithdrawFinalizedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "WithdrawFinalized", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementWithdrawFinalizedIterator{contract: _BatchSettlement.contract, event: "WithdrawFinalized", logs: logs, sub: sub}, nil
}

// WatchWithdrawFinalized is a free log subscription operation binding the contract event 0x546ce1e2242cd930c196bd08b894443562d709b4fffe4f028a75a6d233efc6e3.
//
// Solidity: event WithdrawFinalized(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) WatchWithdrawFinalized(opts *bind.WatchOpts, sink chan<- *BatchSettlementWithdrawFinalized, channelId [][32]byte, sender []common.Address) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}
	var senderRule []interface{}
	for _, senderItem := range sender {
		senderRule = append(senderRule, senderItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "WithdrawFinalized", channelIdRule, senderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementWithdrawFinalized)
				if err := _BatchSettlement.contract.UnpackLog(event, "WithdrawFinalized", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseWithdrawFinalized is a log parse operation binding the contract event 0x546ce1e2242cd930c196bd08b894443562d709b4fffe4f028a75a6d233efc6e3.
//
// Solidity: event WithdrawFinalized(bytes32 indexed channelId, address indexed sender, uint128 amount)
func (_BatchSettlement *BatchSettlementFilterer) ParseWithdrawFinalized(log types.Log) (*BatchSettlementWithdrawFinalized, error) {
	event := new(BatchSettlementWithdrawFinalized)
	if err := _BatchSettlement.contract.UnpackLog(event, "WithdrawFinalized", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// BatchSettlementWithdrawInitiatedIterator is returned from FilterWithdrawInitiated and is used to iterate over the raw logs and unpacked data for WithdrawInitiated events raised by the BatchSettlement contract.
type BatchSettlementWithdrawInitiatedIterator struct {
	Event *BatchSettlementWithdrawInitiated // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *BatchSettlementWithdrawInitiatedIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(BatchSettlementWithdrawInitiated)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(BatchSettlementWithdrawInitiated)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *BatchSettlementWithdrawInitiatedIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *BatchSettlementWithdrawInitiatedIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// BatchSettlementWithdrawInitiated represents a WithdrawInitiated event raised by the BatchSettlement contract.
type BatchSettlementWithdrawInitiated struct {
	ChannelId     [32]byte
	Amount        *big.Int
	FinalizeAfter *big.Int
	Raw           types.Log // Blockchain specific contextual infos
}

// FilterWithdrawInitiated is a free log retrieval operation binding the contract event 0xe4280d0d903c7f258f62b07c62f262377cbaa23f7791d78126e6446e0f0e3c23.
//
// Solidity: event WithdrawInitiated(bytes32 indexed channelId, uint128 amount, uint40 finalizeAfter)
func (_BatchSettlement *BatchSettlementFilterer) FilterWithdrawInitiated(opts *bind.FilterOpts, channelId [][32]byte) (*BatchSettlementWithdrawInitiatedIterator, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.FilterLogs(opts, "WithdrawInitiated", channelIdRule)
	if err != nil {
		return nil, err
	}
	return &BatchSettlementWithdrawInitiatedIterator{contract: _BatchSettlement.contract, event: "WithdrawInitiated", logs: logs, sub: sub}, nil
}

// WatchWithdrawInitiated is a free log subscription operation binding the contract event 0xe4280d0d903c7f258f62b07c62f262377cbaa23f7791d78126e6446e0f0e3c23.
//
// Solidity: event WithdrawInitiated(bytes32 indexed channelId, uint128 amount, uint40 finalizeAfter)
func (_BatchSettlement *BatchSettlementFilterer) WatchWithdrawInitiated(opts *bind.WatchOpts, sink chan<- *BatchSettlementWithdrawInitiated, channelId [][32]byte) (event.Subscription, error) {

	var channelIdRule []interface{}
	for _, channelIdItem := range channelId {
		channelIdRule = append(channelIdRule, channelIdItem)
	}

	logs, sub, err := _BatchSettlement.contract.WatchLogs(opts, "WithdrawInitiated", channelIdRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(BatchSettlementWithdrawInitiated)
				if err := _BatchSettlement.contract.UnpackLog(event, "WithdrawInitiated", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseWithdrawInitiated is a log parse operation binding the contract event 0xe4280d0d903c7f258f62b07c62f262377cbaa23f7791d78126e6446e0f0e3c23.
//
// Solidity: event WithdrawInitiated(bytes32 indexed channelId, uint128 amount, uint40 finalizeAfter)
func (_BatchSettlement *BatchSettlementFilterer) ParseWithdrawInitiated(log types.Log) (*BatchSettlementWithdrawInitiated, error) {
	event := new(BatchSettlementWithdrawInitiated)
	if err := _BatchSettlement.contract.UnpackLog(event, "WithdrawInitiated", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}
