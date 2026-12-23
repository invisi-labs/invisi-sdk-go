package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/invisi-labs/invisi-sdk-go/wallet"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
)

func syncGrantState() credit.State {
	return credit.State{AvailableCredit: primitives.ElementFromUint64(400), ProtocolContext: primitives.ProtocolContext{ChainID: primitives.ElementFromUint64(31337), ProtocolAddress: primitives.ElementFromUint64(17)}, TokenAddress: primitives.ElementFromUint64(34), OwnerWalletIdentity: primitives.ElementFromUint64(1), SpenderWalletIdentity: primitives.ElementFromUint64(2), GrantID: primitives.ElementFromUint64(1), Nonce: primitives.ElementFromUint64(3), Expiry: primitives.ElementFromUint64(2000000000), CreditSharedKey: primitives.ElementFromUint64(4)}
}
func TestRefreshRestoresUnresolvedCreditReservationsForBothRoles(t *testing.T) {
	grant := syncGrantState()
	commitment, e := grant.Commitment()
	if e != nil {
		t.Fatal(e)
	}
	hash := common.Hash(commitment.Bytes())
	state := creditsession.EmptyState()
	for _, role := range []credit.Role{credit.Owner, credit.Spender} {
		state.Grants[creditsession.GrantKey(hash, role)] = creditsession.StoredState{GrantStatus: 1, Commitment: hash, Role: role}
	}
	state.Operations["pending"] = creditsession.Journal{ID: "pending", Externalized: true, Status: "broadcast", Intent: credit.Intent{Inputs: []credit.LocatedState{{State: grant}}}}
	if e = restoreCreditReservations(&state); e != nil {
		t.Fatal(e)
	}
	for _, stored := range state.Grants {
		if stored.ReservedBy != "pending" {
			t.Fatal("externalized authority reservation lost")
		}
	}
	state.Operations["other"] = creditsession.Journal{ID: "other", Status: "prepared", Intent: credit.Intent{Inputs: []credit.LocatedState{{State: grant}}}}
	if e = restoreCreditReservations(&state); e == nil {
		t.Fatal("conflicting restored reservation accepted")
	}
}
func TestCanonicalCreditCreationReceiptProducesStatesAndNoCashNotes(t *testing.T) {
	ctx := context.Background()
	session, token, _ := testSession(t)
	original := session.options.Provider.(sessionProvider)
	snapshot, e := session.options.Store.ReadSnapshot(ctx, session.scope)
	if e != nil {
		t.Fatal(e)
	}
	state := syncGrantState()
	state.ProtocolContext = session.coreContext()
	state.TokenAddress = primitives.BigIntToElement(token.Big())
	identity := primitives.BigIntToElement(session.wallet.OwnerAddress().Big())
	state.OwnerWalletIdentity = identity
	state.SpenderWalletIdentity = identity
	state.Expiry = primitives.ElementFromUint64(original.head.Time + 1000)
	commitment, e := state.Commitment()
	if e != nil {
		t.Fatal(e)
	}
	leaf := common.Hash(commitment.Bytes())
	original.leaves.Store(uint64(2), leaf)
	keys := primitives.ReceivingKeys{ViewingPublicKey: session.wallet.ViewingPublicKey(), ClueKey: session.wallet.ClueKey()}
	delivery := credit.DeliveryState{State: state, OwnerReceivingKeys: keys, SpenderReceivingKeys: keys}
	deliveryContext := credit.DeliveryContext{ProtocolContext: session.coreContext(), TokenAddress: state.TokenAddress, Commitment: commitment, RecipientIdentity: identity}
	envelopes := []contracts.IInvisiCoreDelivery{}
	for _, role := range []credit.Role{credit.Owner, credit.Spender} {
		cipher, e := credit.Encrypt(delivery, deliveryContext, role)
		if e != nil {
			t.Fatal(e)
		}
		envelopes = append(envelopes, contracts.IInvisiCoreDelivery{Ciphertext: cipher, Clue: make([]byte, 68)})
	}
	contract, e := contracts.InvisiCoreMetaData.GetAbi()
	if e != nil {
		t.Fatal(e)
	}
	tx := common.HexToHash("1234")
	log := func(name string, index uint, indexed []any, args ...any) *types.Log {
		t.Helper()
		event := contract.Events[name]
		data, e := event.Inputs.NonIndexed().Pack(args...)
		if e != nil {
			t.Fatal(e)
		}
		topics := []common.Hash{event.ID}
		for _, value := range indexed {
			v, e := abi.MakeTopics([]any{value})
			if e != nil {
				t.Fatal(e)
			}
			topics = append(topics, v[0][0])
		}
		return &types.Log{Address: session.scope.ProtocolAddress, Index: index, TxHash: tx, BlockNumber: 10, BlockHash: original.head.Hash(), Topics: topics, Data: data}
	}
	insertion := log("CommitmentsInserted", 1, []any{big.NewInt(2)}, uint32(0), [][32]byte{leaf})
	created := log("CreditCreated", 2, []any{token, session.wallet.OwnerAddress(), big.NewInt(2)}, big.NewInt(1), [32]byte(leaf), uint32(0), envelopes, big.NewInt(int64(original.head.Time+100)), common.Address{}, big.NewInt(0))
	receipt := &types.Receipt{TxHash: tx, Status: types.ReceiptStatusSuccessful, BlockNumber: big.NewInt(10), BlockHash: original.head.Hash(), Logs: []*types.Log{insertion, created}}
	provider := receiptProvider{original, receipt}
	session.options.Provider = provider
	session.rpc = session.rpc.WithProvider(provider)
	notes, states, draws, e := readTransactionForTest(session, ctx, tx, *snapshot.ObservedThrough)
	if e != nil {
		t.Fatal(e)
	}
	if len(notes) != 0 || len(states) != 2 || len(draws) != 0 {
		t.Fatalf("mixed receipt projection notes=%d states=%d draws=%d", len(notes), len(states), len(draws))
	}
	if states[0].Role == states[1].Role || states[0].Commitment != leaf || states[1].Nullifier != states[0].Nullifier {
		t.Fatal("role envelope or state identity lost")
	}
	insertion.TxHash = common.HexToHash("99")
	if _, _, _, e = readTransactionForTest(session, ctx, tx, *snapshot.ObservedThrough); e == nil {
		t.Fatal("unauthenticated insertion accepted")
	}
}

type creditDrawSyncProvider struct {
	receiptProvider
	consumed common.Hash
}

func (p creditDrawSyncProvider) CallContract(ctx context.Context, msg ethereum.CallMsg, height *big.Int) ([]byte, error) {
	a, e := contracts.InvisiCoreMetaData.GetAbi()
	if e != nil {
		return nil, e
	}
	method, e := a.MethodById(msg.Data[:4])
	if e == nil && method.RawName == "creditStatus" {
		return method.Outputs.Pack(big.NewInt(1))
	}
	if e == nil && method.RawName == "isNullifierSpent" {
		values, e := method.Inputs.Unpack(msg.Data[4:])
		if e != nil {
			return nil, e
		}
		return method.Outputs.Pack(common.Hash(values[0].([32]byte)) == p.consumed)
	}
	return p.sessionProvider.CallContract(ctx, msg, height)
}
func TestRefreshKeepsAuthenticatedChildPayloadAndDropsUnknownRecoveredPayload(t *testing.T) {
	testCreditRefresh(t, ReceiptHistory, false)
}

func TestCompactCreditRefreshAndLateParentRecovery(t *testing.T) {
	testCreditRefresh(t, CompactHistory, false)
}

func TestCompactCreditConsumptionBeforeIndexedTransition(t *testing.T) {
	testCreditRefresh(t, CompactHistory, true)
}

func testCreditRefresh(t *testing.T, mode HistoryMode, earlyConsumption bool) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprint("corrupt=", corrupt), func(t *testing.T) {
			ctx := context.Background()
			session, token, _ := testSession(t, 2678401)
			if earlyConsumption {
				session.options.Store = NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
			}
			base := session.options.Provider.(sessionProvider)
			dep := session.protocol.Deployment()
			block := protocolrpc.CanonicalBlock{Number: 10, Hash: base.head.Hash(), ParentHash: base.head.ParentHash, Timestamp: base.head.Time}
			state := syncGrantState()
			state.ProtocolContext = session.coreContext()
			state.TokenAddress = primitives.BigIntToElement(token.Big())
			identity := primitives.BigIntToElement(session.wallet.OwnerAddress().Big())
			state.OwnerWalletIdentity = identity
			state.SpenderWalletIdentity = identity
			state.Expiry = primitives.ElementFromUint64(base.head.Time + 10000)
			state.Payload = []byte{1, 2, 3}
			keys := primitives.ReceivingKeys{ViewingPublicKey: session.wallet.ViewingPublicKey(), ClueKey: session.wallet.ClueKey()}
			parent := credit.DeliveryState{State: state, OwnerReceivingKeys: keys, SpenderReceivingKeys: keys}
			oldLeaf, e := state.Commitment()
			if e != nil {
				t.Fatal(e)
			}
			oldNF, e := state.Nullifier()
			if e != nil {
				t.Fatal(e)
			}
			if e = session.options.Store.Update(ctx, session.scope, func(wallet *WalletState) error {
				var prior *protocolrpc.CanonicalBlock
				if earlyConsumption {
					b := compactCheckpoint(session, 9)
					prior = &b
					wallet.Scan = PrivateScanState{Compact: true, IndexedHead: prior, Coverage: []CoverageRange{{1, *prior}}}
					wallet.ObservedThrough = prior
					wallet.DiscoveryThrough = prior
				}
				for _, role := range []credit.Role{credit.Owner, credit.Spender} {
					wallet.PostpaidCredit.Grants[creditsession.GrantKey(common.Hash(oldLeaf.Bytes()), role)] = creditsession.StoredState{SourceBlock: prior, GrantStatusBlock: prior, GrantStatus: 1, Delivery: parent, Commitment: common.Hash(oldLeaf.Bytes()), Nullifier: common.Hash(oldNF.Bytes()), TreeID: 1, Role: role}
				}
				return nil
			}); e != nil {
				t.Fatal(e)
			}
			draw, e := state.Draw(primitives.ElementFromUint64(7), base.head.Time)
			if e != nil {
				t.Fatal(e)
			}
			child := parent
			child.State = draw.State
			child.State.Payload = []byte{4, 5}
			note := common.HexToHash("8")
			cipherContext := credit.DeliveryContext{ProtocolContext: session.coreContext(), TokenAddress: state.TokenAddress, Commitment: draw.StateCommitment, RecipientIdentity: identity}
			deliveries := []contracts.IInvisiCoreDelivery{}
			for _, role := range []credit.Role{credit.Owner, credit.Spender} {
				cipher, e := credit.Encrypt(child, cipherContext, role)
				if e != nil {
					t.Fatal(e)
				}
				if corrupt {
					cipher[len(cipher)-1] ^= 1
				}
				deliveries = append(deliveries, contracts.IInvisiCoreDelivery{Ciphertext: cipher, Clue: make([]byte, 68)})
			}
			deliveries = append(deliveries, contracts.IInvisiCoreDelivery{})
			a, e := contracts.InvisiCoreMetaData.GetAbi()
			if e != nil {
				t.Fatal(e)
			}
			tx := common.HexToHash("5678")
			pack := func(name string, index uint, indexed []any, args ...any) *types.Log {
				t.Helper()
				event := a.Events[name]
				data, e := event.Inputs.NonIndexed().Pack(args...)
				if e != nil {
					t.Fatal(e)
				}
				topics := []common.Hash{event.ID}
				for _, value := range indexed {
					v, e := abi.MakeTopics([]any{value})
					if e != nil {
						t.Fatal(e)
					}
					topics = append(topics, v[0][0])
				}
				return &types.Log{Address: session.scope.ProtocolAddress, Index: index, TxHash: tx, BlockNumber: 10, BlockHash: block.Hash, Topics: topics, Data: data}
			}
			leaf := common.Hash(draw.StateCommitment.Bytes())
			nf := common.Hash(draw.Nullifier.Bytes())
			params := contracts.IInvisiCoreCreditDrawParams{Token: token, Sources: []contracts.IInvisiCoreInputSource{{TreeId: big.NewInt(1), MerkleRoot: [32]byte{9}}}, Payers: []contracts.IInvisiCoreCreditPayer{{Payer: session.wallet.OwnerAddress(), Amount: big.NewInt(7)}}, GrantRefs: []contracts.IInvisiCoreCreditGrantRef{{PayerIndex: big.NewInt(0), GrantID: big.NewInt(1)}}, Nullifiers: [][32]byte{nf}, CreditCommitments: [][32]byte{leaf}, RecoveryAmounts: [][32]byte{draw.RecoveryAmount.Bytes()}, NoteCommitment: note, TotalAmount: big.NewInt(7), Deadline: new(big.Int).SetUint64(base.head.Time + 100), FeeAmount: big.NewInt(0)}
			insertion := pack("CommitmentsInserted", 1, []any{big.NewInt(2)}, uint32(0), [][32]byte{leaf, note})
			transition := pack("CreditStateTransition", 2, []any{big.NewInt(2), params.NoteCommitment}, contracts.IInvisiCoreCreditDrawState{Sources: params.Sources, Payers: params.Payers, GrantRefs: params.GrantRefs, Nullifiers: params.Nullifiers, CreditCommitments: params.CreditCommitments, RecoveryAmounts: params.RecoveryAmounts}, []uint32{0}, deliveries[:2])
			event := pack("CreditDraw", 3, []any{token, big.NewInt(2), params.NoteCommitment}, uint32(1), params.TotalAmount, params.Deadline, params.FeeRecipient, params.FeeAmount, deliveries[2])
			receipt := &types.Receipt{TxHash: tx, Status: types.ReceiptStatusSuccessful, BlockNumber: big.NewInt(10), BlockHash: block.Hash, Logs: []*types.Log{insertion, transition, event}}
			provider := creditDrawSyncProvider{receiptProvider{base, receipt}, nf}
			var compact protocolrpc.EventsPage
			if mode == CompactHistory {
				compact = compactFixture(t, block, receipt)
				compact.Direction = "backward"
				if earlyConsumption {
					compact.Direction = "forward"
				}
				provider.receipt = nil
			}
			siblings := make([]common.Hash, 16)
			siblings[0] = note
			root := draw.StateCommitment
			for _, sibling := range siblings {
				root, e = primitives.Poseidon2Hash(root, primitives.BigIntToElement(sibling.Big()))
				if e != nil {
					t.Fatal(e)
				}
			}
			anchor := map[string]any{"treeId": 2, "root": common.Hash(root.Bytes()), "leafCount": 2, "block": block}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID     uint64
					Method string
					Params []json.RawMessage
				}
				json.NewDecoder(r.Body).Decode(&request)
				var result any
				switch request.Method {
				case "invisi_getStatus":
					result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": dep, "indexedHead": block}
				case "invisi_getEvents":
					if mode != CompactHistory {
						t.Error("unexpected compact lookup")
					}
					result = compact
				case "invisi_getNoteUpdates":
					if mode == CompactHistory {
						t.Error("unexpected legacy lookup")
					}
					result = map[string]any{"blockHash": block.Hash, "notes": []any{}}
				case "invisi_getCreditTransitions":
					result = []any{map[string]any{"block": block, "name": "CreditStateTransition", "transactionHash": tx, "logIndex": 2, "data": map[string]any{}}}
				case "invisi_getRoots":
					var tree uint64
					_ = json.Unmarshal(request.Params[0], &tree)
					if tree == 1 {
						result = retainedNoteFixture(base, block, request.Method, request.Params)
					} else {
						result = []any{anchor}
					}
				case "invisi_getMembership":
					var tree uint64
					_ = json.Unmarshal(request.Params[0], &tree)
					if tree == 1 {
						result = retainedNoteFixture(base, block, request.Method, request.Params)
						break
					}
					var index uint32
					_ = json.Unmarshal(request.Params[1], &index)
					path := append([]common.Hash(nil), siblings...)
					commitment := leaf
					if index == 1 {
						path[0] = leaf
						commitment = note
					}
					result = map[string]any{"anchor": anchor, "leafIndex": index, "commitment": commitment, "siblings": path}
				default:
					t.Error("unexpected RPC", request.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			}))
			defer server.Close()
			client, e := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &dep})
			if e != nil {
				t.Fatal(e)
			}
			session.rpc = client.WithProvider(provider)
			session.options.Provider = provider

			session.publicHistory, e = NewPublicHistory(PublicHistoryOptions{Mode: mode, Protocol: session.protocol, Provider: provider, ProtocolRPC: session.rpc})
			if e != nil {
				t.Fatal(e)
			}
			if earlyConsumption {
				if e = session.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); e != nil {
					t.Fatal(e)
				}
			}
			beforePending, e := session.options.Store.ReadSnapshot(ctx, session.scope)
			if e != nil {
				t.Fatal(e)
			}
			if earlyConsumption && len(beforePending.PostpaidCredit.Grants) != 2 {
				t.Fatal("spent Credit parents archived before discovery reached the spend")
			}

			pending, e := session.Refresh(ctx, RefreshOptions{FromBlock: 10})
			if e != nil {
				t.Fatal(e)
			}
			afterPending, _ := session.options.Store.ReadSnapshot(ctx, session.scope)
			if beforePending.Revision != afterPending.Revision {
				t.Fatal("pending discovery changed real store")
			}
			decryptor := testDeliveryDecryptor(session)
			for _, appErr := range []error{errors.New("App wallet locked"), errors.New("App decryption cancelled"), errors.New("App transport failed"), wallet.ErrNotRecipient, fmt.Errorf("App failure: %w", wallet.ErrNotRecipient)} {
				failed := decryptor
				failed.Credit = func(context.Context, []byte, credit.DeliveryContext, credit.Role) ([]byte, error) {
					return nil, appErr
				}
				if _, err := pending.Decrypt(ctx, failed); err == nil {
					t.Fatal("App failure must abort refresh")
				}
				unchanged, _ := session.options.Store.ReadSnapshot(ctx, session.scope)
				if unchanged.Revision != beforePending.Revision {
					t.Fatal("App failure wrote inventory")
				}
			}
			result, e := pending.Decrypt(ctx, decryptor)
			if e != nil {
				t.Fatal(e)
			}
			if result.AddedNotes != 0 || result.AddedCredits != 2 {
				t.Fatal(result)
			}
			wallet, e := session.fullHistorySnapshot(ctx)
			if e != nil {
				t.Fatal(e)
			}
			for _, role := range []credit.Role{credit.Owner, credit.Spender} {
				got := wallet.PostpaidCredit.Grants[creditsession.GrantKey(leaf, role)]
				if got.GrantStatus != 1 || got.Revoked || primitives.ElementToBigInt(got.Delivery.State.TotalSpent).Uint64() != 7 || got.Delivery.State.AvailableCredit != primitives.ElementFromUint64(393) {
					t.Fatal("recovered usage lost")
				}
				if corrupt && len(got.Delivery.State.Payload) != 0 {
					t.Fatal("unknown payload was inherited")
				}
				if !corrupt && !bytes.Equal(got.Delivery.State.Payload, []byte{4, 5}) {
					t.Fatal("authenticated child payload lost")
				}
				if !wallet.PostpaidCredit.Grants[creditsession.GrantKey(common.Hash(oldLeaf.Bytes()), role)].Consumed {
					t.Fatal("parent consumption lost")
				}
			}

			if earlyConsumption {
				status := compactStatus(t, session)
				if !status.IsSynced || status.CreditRecoveryPending {
					t.Fatal("successor recovery still pending", status)
				}
				active, err := session.options.Store.ReadSnapshot(ctx, session.scope)
				if err != nil || len(active.PostpaidCredit.Grants) != 2 || active.Records.Counts["credits"] != 4 {
					t.Fatal("completed replay did not archive spent parents", err)
				}
				return
			}
			if mode == CompactHistory && !corrupt {
				t.Run("delayed-credit-reservation", func(t *testing.T) {
					testDelayedCreditReservation(t, session, child.State, leaf, block.Number)
				})
			}

			// Simulate a previously unresolved historical parent being delivered
			// after the draw page was already scanned. Replay must recover both
			// roles from the authenticated transition, without decrypting it again.
			if e = session.options.Store.Update(ctx, session.scope, func(v *WalletState) error {
				// A later canonical observation disabled this grant. Replaying
				// the older draw must carry that status into its recovered child.
				later := types.CopyHeader(base.head)
				later.Number = new(big.Int).Add(base.head.Number, big.NewInt(1))
				later.ParentHash = base.head.Hash()
				observed := protocolrpc.CanonicalBlock{Number: later.Number.Uint64(), Hash: later.Hash(), ParentHash: later.ParentHash, Timestamp: later.Time}
				v.CheckedThrough = &observed
				v.Scan.ChainHead = &observed
				for _, role := range []credit.Role{credit.Owner, credit.Spender} {
					delete(v.PostpaidCredit.Grants, creditsession.GrantKey(leaf, role))
					key := creditsession.GrantKey(common.Hash(oldLeaf.Bytes()), role)
					parent := v.PostpaidCredit.Grants[key]
					_ = parent.SetGrantStatus(2, &observed)
					v.PostpaidCredit.Grants[key] = parent
				}
				scheduleCreditReplay(&v.Scan, 10, 10)
				return nil
			}); e != nil {
				t.Fatal(e)
			}
			var replayed []BlockRange
			if e = session.replayCredits(ctx, block, 1, ScanOptions{SkipStateRefresh: true, OnProgress: func(p HistoryProgress) {
				replayed = append(replayed, p.Range)
			}}, &RefreshResult{}); e != nil {
				t.Fatal("late parent recovery", e)
			}
			if len(replayed) != 1 || replayed[0] != (BlockRange{10, 10}) {
				t.Fatal("late parent replayed before creation", replayed)
			}
			wallet, e = session.options.Store.ReadSnapshot(ctx, session.scope)
			if e != nil {
				t.Fatal(e)
			}
			for _, role := range []credit.Role{credit.Owner, credit.Spender} {
				child, ok := wallet.PostpaidCredit.Grants[creditsession.GrantKey(leaf, role)]
				if !ok || (!child.Revoked || child.GrantStatus != 2) || wallet.CheckedThrough.Number <= block.Number || child.Delivery.State.AvailableCredit != primitives.ElementFromUint64(393) || len(child.Delivery.State.Payload) != 0 {
					t.Fatal("late parent successor recovery failed")
				}
				if !wallet.PostpaidCredit.Grants[creditsession.GrantKey(common.Hash(oldLeaf.Bytes()), role)].Consumed {
					t.Fatal("replay lost parent consumption")
				}
			}
		})
	}
}

func TestDirectResetFencesExternalizedCreditJournalOnReorg(t *testing.T) {
	s, _ := refreshFixture(t, false, nil, nil)
	ctx := context.Background()
	if e := s.options.Store.Update(ctx, s.scope, func(state *WalletState) error {
		copy := *state.ObservedThrough
		copy.Hash = common.HexToHash("dead")
		state.ObservedThrough = &copy
		state.PostpaidCredit.Operations["exposed"] = creditsession.Journal{ID: "exposed", Status: "confirmed", WorkerID: "old-worker", Externalized: true, Calldata: []byte{1, 2, 3}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := refreshForTest(s, ctx, RefreshOptions{FromBlock: 1, Reset: true}); e != nil {
		t.Fatal(e)
	}
	state, e := s.options.Store.ReadSnapshot(ctx, s.scope)
	if e != nil {
		t.Fatal(e)
	}
	journal := state.PostpaidCredit.Operations["exposed"]
	if journal.Status != "reorged" || journal.WorkerID != "" || !journal.Externalized || !bytes.Equal(journal.Calldata, []byte{1, 2, 3}) {
		t.Fatalf("direct reset released or hid exposed Credit journal: %+v", journal)
	}
}

// Both owner and spender records may first appear after a journal was restored.
func testDelayedCreditReservation(t *testing.T, session *WalletSession, input credit.State, leaf common.Hash, from uint64) {
	t.Helper()
	ctx := t.Context()
	s := *session
	s.options.Store = NewMemoryWalletStore()
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.PostpaidCredit.Operations["pending"] = creditsession.Journal{ID: "pending", Externalized: true, Status: "reorged", Intent: credit.Intent{Inputs: []credit.LocatedState{{State: input}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	locked := testDeliveryDecryptor(&s)
	locked.Credit = func(context.Context, []byte, credit.DeliveryContext, credit.Role) ([]byte, error) {
		return nil, wallet.ErrAuthenticationFailed
	}
	if _, err := s.ScanHistory(ctx, locked, ScanOptions{Offline: true, FromBlock: &from}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(pending.Scan.Unresolved) == 0 || len(pending.PostpaidCredit.Grants) != 0 {
		t.Fatal("missing unresolved credit delivery", err)
	}
	if _, err := s.RetryUnresolved(ctx, testDeliveryDecryptor(&s)); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || recovered.Scan.CreditReplayTarget != from {
		t.Fatal("retry lost credit replay obligation", err)
	}
	for _, role := range []credit.Role{credit.Owner, credit.Spender} {
		if recovered.PostpaidCredit.Grants[creditsession.GrantKey(leaf, role)].ReservedBy != "pending" {
			t.Fatal("retry released an in-flight Credit input")
		}
	}
}
