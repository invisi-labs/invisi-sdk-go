package receipts

import (
	"encoding/json"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type Block struct {
	Timestamp  uint64      `json:"timestamp"`
	Number     uint64      `json:"number"`
	Hash       common.Hash `json:"hash"`
	ParentHash common.Hash `json:"parentHash"`
}
type Insertion struct {
	TreeID      uint64        `json:"treeId"`
	Start       uint32        `json:"startLeafIndex"`
	Commitments []common.Hash `json:"commitments"`
	LogIndex    uint          `json:"logIndex"`
}
type Output struct {
	OperationID     common.Hash    `json:"operationId,omitempty"`
	Block           Block          `json:"block"`
	TreeID          uint64         `json:"treeId"`
	LeafIndex       uint32         `json:"leafIndex"`
	Commitment      common.Hash    `json:"commitment"`
	Token           common.Address `json:"token"`
	Ciphertext      hexutil.Bytes  `json:"ciphertext"`
	Clue            hexutil.Bytes  `json:"clue"`
	TransactionHash common.Hash    `json:"transactionHash"`
	LogIndex        uint           `json:"logIndex"`
	Kind            string         `json:"kind"`
	Role            string         `json:"role"`
}
type Delivery struct {
	Ciphertext hexutil.Bytes `json:"ciphertext"`
	Clue       hexutil.Bytes `json:"clue"`
}
type CreditState struct {
	Block           Block          `json:"block"`
	TreeID          uint64         `json:"treeId"`
	LeafIndex       uint32         `json:"leafIndex"`
	Commitment      common.Hash    `json:"commitment"`
	Token           common.Address `json:"token"`
	Deliveries      []Delivery     `json:"deliveries"`
	TransactionHash common.Hash    `json:"transactionHash"`
	LogIndex        uint           `json:"logIndex"`
	Kind            string         `json:"kind"`
}

func StateFromOutput(o Output, ds []Delivery) CreditState {
	return CreditState{o.Block, o.TreeID, o.LeafIndex, o.Commitment, o.Token, ds, o.TransactionHash, o.LogIndex, o.Kind}
}

type Event struct {
	Block           Block           `json:"block"`
	Name            string          `json:"name"`
	TransactionHash common.Hash     `json:"transactionHash"`
	LogIndex        uint            `json:"logIndex"`
	Data            json.RawMessage `json:"data"`
}

// NoteSpend binds public flows to one operation, even in an aggregated transaction.
// It contains no wallet-specific ownership information.
type NoteSpend struct {
	OperationID, TransactionHash          common.Hash
	Token, Payer, Recipient, FeeRecipient common.Address
	Funding, Withdrawal, Fee              *big.Int
	Inputs, Outputs                       []common.Hash
	// Distinguishes public-funded transfers from shields without private inputs.
	PublicTransfer bool `json:",omitempty"`
}

type Batch struct {
	// Derived from Logs during decoding. Retained pages keep their original wire format.
	Spends           []NoteSpend   `json:"-"`
	Block            Block         `json:"block"`
	Logs             []types.Log   `json:"logs"`
	Events           []Event       `json:"events"`
	CreatedTrees     []uint64      `json:"createdTrees"`
	Insertions       []Insertion   `json:"insertions"`
	Outputs          []Output      `json:"outputs"`
	CreditStates     []CreditState `json:"creditStates"`
	CreditNullifiers []common.Hash `json:"creditNullifiers"`
	Nullifiers       []common.Hash `json:"nullifiers"`
}
