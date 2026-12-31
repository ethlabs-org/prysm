package sync

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/blockchain"
	mock "github.com/OffchainLabs/prysm/v7/beacon-chain/blockchain/testing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/signing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/db/filesystem"
	dbtest "github.com/OffchainLabs/prysm/v7/beacon-chain/db/testing"
	mockExecution "github.com/OffchainLabs/prysm/v7/beacon-chain/execution/testing"
	doublylinkedtree "github.com/OffchainLabs/prysm/v7/beacon-chain/forkchoice/doubly-linked-tree"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/p2p"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/p2p/peers"
	p2ptest "github.com/OffchainLabs/prysm/v7/beacon-chain/p2p/testing"
	p2ptypes "github.com/OffchainLabs/prysm/v7/beacon-chain/p2p/types"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/startup"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stategen"
	mockSync "github.com/OffchainLabs/prysm/v7/beacon-chain/sync/initial-sync/testing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/verification"
	lruwrpr "github.com/OffchainLabs/prysm/v7/cache/lru"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/blocks"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	"github.com/OffchainLabs/prysm/v7/consensus-types/wrapper"
	"github.com/OffchainLabs/prysm/v7/crypto/bls"
	enginev1 "github.com/OffchainLabs/prysm/v7/proto/engine/v1"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/testing/assert"
	"github.com/OffchainLabs/prysm/v7/testing/util"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/require"
)

func TestRequestLatePayload_Guards(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	var headRoot [32]byte
	headRoot[0] = 0x42

	tests := []struct {
		name    string
		started bool
		syncing bool
		slot    primitives.Slot
	}{
		{name: "chain not started", started: false, syncing: false, slot: 1},
		{name: "still syncing", started: true, syncing: true, slot: 1},
		{name: "slot is not head slot", started: true, syncing: false, slot: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headSlot := primitives.Slot(1)
			// p2p is nil — if a guard fails to short-circuit and we reach
			// requestPayloadEnvelope's peer lookup, the test would panic.
			s := &Service{
				cfg: &config{
					chain: &mock.ChainService{
						Root:         headRoot[:],
						MockHeadSlot: &headSlot,
					},
					initialSync: &mockSync.Sync{IsSyncing: tt.syncing},
				},
				chainStarted:    &atomic.Bool{},
				badPayloadCache: lruwrpr.New(10),
			}
			if tt.started {
				s.chainStarted.Store(true)
			}
			require.NotPanics(t, func() { s.requestLatePayload(tt.slot) })
		})
	}
}

// chainWithHead is a real blockchain service with a fixed head.
type chainWithHead struct {
	*blockchain.Service
	slot primitives.Slot
	root [32]byte
}

func (c *chainWithHead) HeadSlot() primitives.Slot { return c.slot }

func (c *chainWithHead) HeadRoot(context.Context) ([]byte, error) { return c.root[:], nil }

// A node that needs all columns lacks the last one of the head's payload. The payload is not imported until the node's own
// request, at the payload deadline of the slot, brings that column.
func TestRequestLatePayload_LastColumnImportsPayload(t *testing.T) {
	const slot, last = primitives.Slot(5), fieldparams.NumberOfColumns - 1
	params.SetupTestConfigCleanup(t)
	cfg := params.BeaconConfig().Copy()
	cfg.AltairForkEpoch, cfg.BellatrixForkEpoch, cfg.CapellaForkEpoch, cfg.DenebForkEpoch = 0, 0, 0, 0
	cfg.ElectraForkEpoch, cfg.FuluForkEpoch, cfg.GloasForkEpoch = 0, 0, 0
	cfg.BlobSchedule = []params.BlobScheduleEntry{{Epoch: 0, MaxBlobsPerBlock: 10}}
	params.OverrideBeaconConfig(cfg)
	params.BeaconConfig().InitializeForkSchedule()

	roBlock, columns := gloasBlockWithColumns(t, 3, slot)
	root := roBlock.Root()
	commitments, err := roBlock.Block().Body().BlobKzgCommitments()
	require.NoError(t, err)
	builderKey, err := bls.RandKey()
	require.NoError(t, err)
	requestsRoot, err := enginev1.EmptyExecutionRequestsHashTreeRoot()
	require.NoError(t, err)
	st, err := util.NewBeaconStateGloas(func(st *ethpb.BeaconStateGloas) error {
		st.Slot = slot
		st.LatestBlockHeader.Slot = slot
		st.LatestExecutionPayloadBid.Slot = slot
		st.LatestExecutionPayloadBid.BlobKzgCommitments = commitments
		st.LatestExecutionPayloadBid.ExecutionRequestsRoot = requestsRoot[:]
		st.GenesisValidatorsRoot = make([]byte, 32)
		st.Builders = []*ethpb.Builder{{Pubkey: builderKey.PublicKey().Marshal(), Version: []byte{0}, ExecutionAddress: make([]byte, 20)}}
		return nil
	})
	require.NoError(t, err)

	envelopePb := makeSignedEnvelope(root, slot)
	envelopePb.Message.Payload.Timestamp = uint64(slot) * cfg.SecondsPerSlot
	envelopePb.Message.ExecutionRequests = &enginev1.ExecutionRequestsGloas{}
	domain, err := signing.Domain(st.Fork(), 0, cfg.DomainBeaconBuilder, st.GenesisValidatorsRoot())
	require.NoError(t, err)
	signingRoot, err := signing.ComputeSigningRoot(envelopePb.Message, domain)
	require.NoError(t, err)
	envelopePb.Signature = builderKey.Sign(signingRoot[:]).Marshal()
	envelope, err := blocks.WrappedROSignedExecutionPayloadEnvelope(envelopePb)
	require.NoError(t, err)

	tests := []struct {
		name  string
		waits bool // The envelope came by gossip and still waits for the column when the request starts. Otherwise a peer has it.
	}{
		{name: "envelope is waiting for the column", waits: true},
		{name: "envelope comes with the request", waits: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			genesis := time.Now().Add(-time.Duration(slot) * cfg.SlotDuration())
			clock := startup.NewClock(genesis, [32]byte{})
			gs := startup.NewClockSynchronizer()
			require.NoError(t, gs.SetClock(clock))
			initializer, err := verification.NewInitializerWaiter(gs, nil, nil, nil).WaitForInitializer(ctx)
			require.NoError(t, err)
			ctxMap, err := ContextByteVersionsForValRoot([32]byte{})
			require.NoError(t, err)

			privateKey, err := crypto.UnmarshalSecp256k1PrivateKey(append([]byte{1}, make([]byte, 31)...))
			require.NoError(t, err)
			own, other := p2ptest.NewTestP2P(t), p2ptest.NewTestP2P(t, libp2p.Identity(privateKey))
			own.Connect(other)
			own.Peers().SetConnectionState(other.PeerID(), peers.Connected)
			own.Peers().SetChainState(other.PeerID(), &ethpb.StatusV2{HeadSlot: slot})
			own.Peers().SetMetadata(other.PeerID(), wrapper.WrappedMetadataV2(&ethpb.MetaDataV2{CustodyGroupCount: fieldparams.NumberOfColumns}))
			_, _, err = own.UpdateCustodyInfo(0, fieldparams.NumberOfColumns)
			require.NoError(t, err)
			other.SetStreamHandler(p2p.RPCDataColumnSidecarsByRootTopicV1+"/ssz_snappy", func(stream network.Stream) {
				request := new(p2ptypes.DataColumnsByRootIdentifiers)
				assert.NoError(t, other.Encoding().DecodeWithMaxLength(stream, request))
				assert.DeepEqual(t, p2ptypes.DataColumnsByRootIdentifiers{{BlockRoot: root[:], Columns: []uint64{last}}}, *request)
				assert.NoError(t, WriteDataColumnSidecarChunk(stream, clock, other.Encoding(), columns[last].RODataColumn))
				assert.NoError(t, stream.CloseWrite())
			})
			other.SetStreamHandler(p2p.RPCExecutionPayloadEnvelopesByRootTopicV1+"/ssz_snappy", func(stream network.Stream) {
				if !tt.waits {
					assert.NoError(t, WriteExecutionPayloadEnvelopeChunk(stream, other.Encoding(), envelopePb))
				}
				assert.NoError(t, stream.CloseWrite())
			})

			beaconDB := dbtest.SetupDB(t)
			require.NoError(t, beaconDB.SaveBlock(ctx, roBlock))
			require.NoError(t, beaconDB.SaveStateSummary(ctx, &ethpb.StateSummary{Root: root[:], Slot: slot}))
			storage := filesystem.NewEphemeralDataColumnStorage(t)
			require.NoError(t, storage.Save(columns[:last]))
			forkChoice := doublylinkedtree.New()
			stateGen := stategen.New(beaconDB, forkChoice)
			require.NoError(t, stateGen.SaveState(ctx, root, st))
			chainService := &mock.ChainService{}
			chain, err := blockchain.NewService(ctx,
				blockchain.WithDatabase(beaconDB),
				blockchain.WithStateGen(stateGen),
				blockchain.WithForkChoiceStore(forkChoice),
				blockchain.WithStateNotifier(chainService.StateNotifier()),
				blockchain.WithExecutionEngineCaller(&mockExecution.EngineClient{}),
				blockchain.WithP2PBroadcaster(own),
				blockchain.WithDataColumnStorage(storage),
				blockchain.WithClockSynchronizer(startup.NewClockSynchronizer()),
				blockchain.WithSyncChecker(mock.MockChecker{}),
				blockchain.WithGenesisTime(genesis),
			)
			require.NoError(t, err)
			require.NoError(t, chain.InsertNode(ctx, st, roBlock))

			s := NewService(ctx, WithP2P(own), WithDatabase(beaconDB), WithDataColumnStorage(storage),
				WithChainService(&chainWithHead{Service: chain, slot: slot, root: root}), WithInitialSync(&mockSync.Sync{}),
				WithOperationNotifier(chainService.OperationNotifier()))
			s.cfg.clock, s.ctxMap, s.newColumnsVerifier = clock, ctxMap, newDataColumnsVerifierFromInitializer(initializer)
			s.initCaches()
			s.chainStarted.Store(true)

			imported := make(chan error, 1)
			if tt.waits {
				go func() { imported <- chain.ReceiveExecutionPayloadEnvelope(ctx, envelope) }()
				select {
				case err := <-imported:
					t.Fatalf("The payload did not wait for its last column: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
			}
			require.False(t, chain.HasFullNode(root))
			available, err := chain.DataAvailable(ctx, root, slot)
			require.NoError(t, err)
			require.False(t, available)

			s.requestLatePayload(slot)
			require.Eventually(t, func() bool { return chain.HasFullNode(root) }, 5*time.Second, 10*time.Millisecond)
			if tt.waits {
				require.NoError(t, <-imported)
			}
			available, err = chain.DataAvailable(ctx, root, slot)
			require.NoError(t, err)
			require.True(t, available)
		})
	}
}
