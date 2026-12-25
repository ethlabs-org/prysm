package doublylinkedtree

import (
	"context"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/forkchoice"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/time/slots"
	"github.com/pkg/errors"
)

func (f *ForkChoice) SetVoterBalancesByRooter(handler forkchoice.VoterBalancesByRooter) {
	f.voterBalancesByRoot = handler
}

func (f *ForkChoice) countsVotersOnly() bool {
	return f.voterBalancesByRoot != nil && f.pqUpgradeStarted()
}

func (f *ForkChoice) pqUpgradeStarted() bool {
	return slots.ToEpoch(slots.CurrentSlot(f.store.genesisTime)) >= params.BeaconConfig().PQForkEpoch
}

// Spec: get_fork_choice_indices, in the state of get_checkpoint_state
func (f *ForkChoice) updateVoterBalances(ctx context.Context, root [32]byte) error {
	epoch := max(f.store.justifiedCheckpoint.Epoch, params.BeaconConfig().PQForkEpoch)
	balances, weight, err := f.voterBalancesByRoot(ctx, root, epoch)
	if err != nil && f.store.treeRootNode != nil && f.store.treeRootNode.root != root {
		balances, weight, err = f.voterBalancesByRoot(ctx, f.store.treeRootNode.root, epoch)
	}
	if err != nil {
		return errors.Wrap(err, "could not get voter balances")
	}
	f.justifiedBalances = balances
	f.votersOnly = true
	f.store.committeeWeight = weight
	return nil
}
