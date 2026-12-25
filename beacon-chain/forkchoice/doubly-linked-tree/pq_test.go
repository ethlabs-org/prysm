package doublylinkedtree

import (
	"context"
	"testing"
	"time"

	forkchoicetypes "github.com/OffchainLabs/prysm/v7/beacon-chain/forkchoice/types"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	"github.com/OffchainLabs/prysm/v7/testing/require"
)

// The core of the upgraded justified state counts, also while the justified checkpoint is from before the upgrade.
func TestForkChoice_PQUpgradeWithPreForkJustifiedCheckpoint(t *testing.T) {
	const forkEpoch = 4
	params.SetupTestConfigCleanup(t)
	cfg := params.BeaconConfig().Copy()
	cfg.PQForkEpoch = forkEpoch
	params.OverrideBeaconConfig(cfg)
	forkSlot := cfg.SlotsPerEpoch.Mul(forkEpoch)
	ctx := t.Context()

	justified := forkEpoch - primitives.Epoch(1)
	f := setup(justified, justified-1)
	// Validator 0 is not in the core.
	f.SetBalancesByRooter(func(context.Context, [32]byte) ([]uint64, error) { return []uint64{100, 40, 0}, nil })
	f.SetVoterBalancesByRooter(func(_ context.Context, _ [32]byte, epoch primitives.Epoch) ([]uint64, uint64, error) {
		require.Equal(t, primitives.Epoch(forkEpoch), epoch)
		return []uint64{0, 40, 0}, 40, nil
	})
	startSlot := func(slot primitives.Slot) {
		f.SetGenesisTime(time.Now().Add(-time.Duration(uint64(slot)*cfg.SecondsPerSlot) * time.Second))
		require.NoError(t, f.NewSlot(ctx, slot))
	}
	requireHead := func(want [32]byte) {
		head, err := f.Head(ctx)
		require.NoError(t, err)
		require.Equal(t, want, head)
	}

	startSlot(forkSlot - 1)
	require.NoError(t, f.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{Epoch: justified, Root: cfg.ZeroHash}))
	first, second := indexToHash(1), indexToHash(2)
	for _, root := range [][32]byte{first, second} {
		st, block, err := prepareForkchoiceState(ctx, forkSlot-2, root, cfg.ZeroHash, root, justified, justified-1)
		require.NoError(t, err)
		require.NoError(t, f.InsertNode(ctx, st, block))
	}
	f.ProcessAttestation(ctx, []uint64{0}, first, forkSlot-2, true)
	f.ProcessAttestation(ctx, []uint64{1}, second, forkSlot-2, true)
	requireHead(first)

	startSlot(forkSlot)
	requireHead(second)
	f.ProcessAttestation(ctx, []uint64{1}, first, forkSlot-1, true)
	requireHead(second)

	// The balances stay those of the core when finality stalls and the node restarts.
	startSlot(forkSlot + 3*cfg.SlotsPerEpoch)
	require.NoError(t, f.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{Epoch: justified, Root: cfg.ZeroHash}))
	requireHead(second)
	f.ProcessAttestation(ctx, []uint64{1}, first, forkSlot, true)
	requireHead(first)
}
