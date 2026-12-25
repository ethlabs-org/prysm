package gloas_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/gloas"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/helpers"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/transition"
	dbtest "github.com/OffchainLabs/prysm/v7/beacon-chain/db/testing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	enginev1 "github.com/OffchainLabs/prysm/v7/proto/engine/v1"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/testing/require"
)

func pendingDeposits(t *testing.T, st state.ReadOnlyBeaconState) []*ethpb.PendingDeposit {
	deposits, err := st.PendingDeposits()
	require.NoError(t, err)
	return deposits
}

func applyRequests(t *testing.T, st state.BeaconState, requests *enginev1.ExecutionRequestsPQ) {
	require.NoError(t, gloas.ApplyParentExecutionPayloadPQ(t.Context(), st, requests))
}

// A full parent, also one from before the upgrade, can still carry deposits.
func TestApplyParentExecutionPayloadPQ_IgnoresDeposits(t *testing.T) {
	builderKey := registeredKey(500)
	newKey, known := registeredKey(501), registeredKey(3)
	st := upgraded(t, hezeState(t, func(s *ethpb.BeaconStateHeze) {
		s.Builders = []*ethpb.Builder{{
			Pubkey: testBLSKey(500), Version: []byte{0}, ExecutionAddress: testAddress(500), Balance: increment,
			WithdrawableEpoch: params.BeaconConfig().FarFutureEpoch,
		}}
		s.BuilderPqRegistrations = []*ethpb.BuilderPQRegistration{{BuilderPubkey: testBLSKey(500), PqData: testXMSSKey(500)}}
	}), testForkSlot(t))
	_, ok := st.BuilderIndexByPubkey(builderKey)
	require.Equal(t, true, ok)

	signature := make([]byte, fieldparams.BLSSignatureLength)
	deposits := &enginev1.ExecutionRequestsPQ{}
	for _, key := range [][]byte{newKey[:], known[:], testBLSKey(600), testBLSKey(200)} {
		deposits.Deposits = append(deposits.Deposits, &enginev1.DepositRequest{
			Pubkey: key, WithdrawalCredentials: testCredentials(1, 1), Amount: 32 * increment, Signature: signature,
		})
	}
	prefix := params.BeaconConfig().BuilderWithdrawalPrefixByte
	for _, key := range [][]byte{newKey[:], builderKey[:], testBLSKey(600)} {
		deposits.BuilderDeposits = append(deposits.BuilderDeposits, &enginev1.BuilderDepositRequest{
			Pubkey: key, WithdrawalCredentials: testCredentials(prefix, 500), Amount: increment, Signature: signature,
		})
	}

	want := st.Copy()
	applyRequests(t, want, &enginev1.ExecutionRequestsPQ{})
	applyRequests(t, st, deposits)
	require.Equal(t, 0, len(pendingDeposits(t, st)))
	require.Equal(t, stateRoot(t, want), stateRoot(t, st))
}

func balanceAt(t *testing.T, st state.ReadOnlyBeaconState, i primitives.ValidatorIndex) uint64 {
	balance, err := st.BalanceAtIndex(i)
	require.NoError(t, err)
	return balance
}

// leftover returns a deposit that is not final at the upgrade.
func leftover(blsKey uint64, prefix byte, address, amount uint64) *ethpb.PendingDeposit {
	return &ethpb.PendingDeposit{
		PublicKey:             testBLSKey(blsKey),
		WithdrawalCredentials: testCredentials(prefix, address),
		Amount:                amount * increment,
		Signature:             make([]byte, fieldparams.BLSSignatureLength),
		Slot:                  params.BeaconConfig().SlotsPerEpoch.Mul(testForkEpoch) - 1,
	}
}

func leftoverKey(d *ethpb.PendingDeposit) paddedKey {
	return helpers.LegacyDepositPubkey(d.PublicKey, d.WithdrawalCredentials)
}

func withDeposits(deposits ...*ethpb.PendingDeposit) func(*ethpb.BeaconStateHeze) {
	return func(s *ethpb.BeaconStateHeze) { s.PendingDeposits = deposits }
}

func branchWithDeposits(t *testing.T, st state.BeaconState, deposits ...*ethpb.PendingDeposit) state.BeaconState {
	st = branchOf(t, st)
	require.NoError(t, st.SetPendingDeposits(deposits))
	return st
}

// The registries of the branches differ, and each state resolves keys from its own.
func TestUpgradeToPQ_BranchesWithDifferentDeposits(t *testing.T) {
	db := dbtest.SetupDB(t)
	first, second := leftover(300, 1, 1, 32), leftover(301, 1, 1, 1)
	parent := hezeState(t)
	branch := func(deposits ...*ethpb.PendingDeposit) state.BeaconState {
		return upgraded(t, branchWithDeposits(t, parent, deposits...), testForkSlot(t))
	}
	for _, b := range []struct {
		st   state.BeaconState
		keys []paddedKey
	}{
		{branch(first, second), []paddedKey{leftoverKey(first), leftoverKey(second)}},
		{branch(second), []paddedKey{leftoverKey(second)}},
		{branch(), nil},
	} {
		for _, st := range []state.BeaconState{b.st, fromDisk(t, db, b.st), fromSSZ(t, b.st)} {
			require.Equal(t, testValidators+len(b.keys), st.NumValidators())
			for i, key := range b.keys {
				require.Equal(t, key, st.PubkeyAtIndex(primitives.ValidatorIndex(testValidators+i)))
			}
			requireLookups(t, st, leftoverKey(first), leftoverKey(second))
			require.Equal(t, stateRoot(t, b.st), stateRoot(t, st))
		}
	}
}

// A leftover for a new validator is refunded through a validator that exits at the upgrade.
func TestUpgradeToPQ_LeftoversForNewValidators(t *testing.T) {
	xmssNamed := leftover(0, 1, 9, 3)
	key := registeredKey(700)
	xmssNamed.PublicKey = key[:]
	deposits := []*ethpb.PendingDeposit{
		leftover(300, 1, 1, 32), leftover(300, 2, 2, 5), leftover(300, 0, 1, 7), leftover(300, 1, 1, 5), xmssNamed, leftover(300, 2, 2, 5),
	}
	st := upgraded(t, hezeState(t, withDeposits(deposits...)), testForkSlot(t))
	require.Equal(t, 0, len(pendingDeposits(t, st)))
	require.Equal(t, testValidators+3, st.NumValidators())
	for i, want := range []struct {
		deposit *ethpb.PendingDeposit
		amount  uint64
	}{{deposits[0], 37}, {deposits[1], 10}, {xmssNamed, 3}} {
		index := primitives.ValidatorIndex(testValidators + i)
		v, err := st.ValidatorAtIndexReadOnly(index)
		require.NoError(t, err)
		require.Equal(t, leftoverKey(want.deposit), v.PublicKey())
		require.DeepEqual(t, want.deposit.WithdrawalCredentials[12:], v.GetWithdrawalCredentials()[12:])
		require.Equal(t, want.amount*increment, balanceAt(t, st, index))
		require.Equal(t, want.amount*increment, v.EffectiveBalance())
		require.Equal(t, params.BeaconConfig().FarFutureEpoch, v.ActivationEpoch())
		require.Equal(t, primitives.Epoch(testForkEpoch), v.ExitEpoch())
		require.Equal(t, testForkEpoch+params.BeaconConfig().MinValidatorWithdrawabilityDelay, v.WithdrawableEpoch())
		root, err := st.VrfRootAtIndex(index)
		require.NoError(t, err)
		require.Equal(t, helpers.LegacyVRFRoot(want.deposit.PublicKey), root)
	}
	_, ok := st.ValidatorIndexByPubkey(key)
	require.Equal(t, false, ok)
}

// A top-up counts at once, whatever the status of its validator.
func TestUpgradeToPQ_LeftoverTopUps(t *testing.T) {
	const compounding, registered, slashed, exiting, unregistered, source, target = 0, 1, 10, 11, 200, 12, 13
	without := hezeState(t, func(s *ethpb.BeaconStateHeze) {
		s.Validators[compounding].WithdrawalCredentials[0] = params.BeaconConfig().CompoundingWithdrawalPrefixByte
		s.Validators[target].WithdrawalCredentials[0] = params.BeaconConfig().CompoundingWithdrawalPrefixByte
		s.Validators[slashed].Slashed = true
		for _, i := range []int{slashed, exiting, source} {
			s.Validators[i].ExitEpoch, s.Validators[i].WithdrawableEpoch = testForkEpoch+1, testForkEpoch+257
		}
		s.PendingConsolidations = []*ethpb.PendingConsolidation{{SourceIndex: source, TargetIndex: target}}
		s.DepositBalanceToConsume = 3
	})
	topUps := []uint64{compounding, registered, slashed, exiting, unregistered, source}
	var deposits []*ethpb.PendingDeposit
	for _, i := range topUps {
		deposits = append(deposits, leftover(i, 1, i, 2000))
	}
	st := upgraded(t, branchWithDeposits(t, without, deposits...), testForkSlot(t))
	base := upgraded(t, without, testForkSlot(t))

	require.Equal(t, testValidators, st.NumValidators())
	carried, err := st.DepositBalanceToConsume()
	require.NoError(t, err)
	require.Equal(t, primitives.Gwei(0), carried)
	for i := range primitives.ValidatorIndex(testValidators) {
		want := balanceAt(t, base, i)
		if slices.Contains(topUps, uint64(i)) {
			want += 2000 * increment
		}
		require.Equal(t, want, balanceAt(t, st, i))
	}
	for index, want := range map[primitives.ValidatorIndex]uint64{
		compounding: 2032, registered: 32, slashed: 32, exiting: 32, unregistered: 32, source: 32, target: 64,
	} {
		v, err := st.ValidatorAtIndexReadOnly(index)
		require.NoError(t, err)
		require.Equal(t, want*increment, v.EffectiveBalance(), "effective balance of %d", index)
	}
	entered, err := st.CoreEntryBalance()
	require.NoError(t, err)
	require.Equal(t, primitives.Gwei(0), entered)
	set, err := st.AttestingSet(testForkEpoch)
	require.NoError(t, err)
	require.Equal(t, true, slices.Contains(set.Core, compounding))
}

// One state upgrades to the same result every time, also while another branch upgrades.
func TestUpgradeToPQ_SameUpgradeSameResult(t *testing.T) {
	db := dbtest.SetupDB(t)
	parent := hezeState(t, withDeposits(leftover(300, 1, 1, 32), leftover(5, 1, 5, 3), leftover(200, 1, 200, 4)))
	parentRoot := stateRoot(t, parent)
	stored := fromDisk(t, db, parent)
	other := branchWithDeposits(t, parent, leftover(301, 1, 1, 32))
	last := testForkSlot(t) + params.BeaconConfig().SlotsPerEpoch + 3 // Without a block, so the epoch after the upgrade is processed too.

	want := stateRoot(t, upgraded(t, upgraded(t, parent, testForkSlot(t)), last))
	otherWant := stateRoot(t, upgraded(t, other, last))
	require.NotEqual(t, want, otherWant)
	for range 5 {
		helpers.ClearCache()
		transition.ClearNextSlotCache()
		var wg sync.WaitGroup
		for _, b := range []struct {
			st   state.BeaconState
			want [32]byte
		}{{parent, want}, {other, otherWant}, {stored, want}, {parent, want}} {
			wg.Go(func() { require.Equal(t, b.want, stateRoot(t, upgraded(t, b.st, last))) })
		}
		wg.Wait()
	}
	require.Equal(t, parentRoot, stateRoot(t, parent))
	require.Equal(t, parentRoot, stateRoot(t, stored))
}
