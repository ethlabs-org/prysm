package gloas_test

import (
	"encoding/binary"
	"slices"
	"sync"
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/electra"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/gloas"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/helpers"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/transition"
	dbtest "github.com/OffchainLabs/prysm/v7/beacon-chain/db/testing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	"github.com/OffchainLabs/prysm/v7/encoding/bytesutil"
	enginev1 "github.com/OffchainLabs/prysm/v7/proto/engine/v1"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/runtime/version"
	"github.com/OffchainLabs/prysm/v7/testing/require"
	"github.com/OffchainLabs/prysm/v7/time/slots"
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

func upgradedState(t *testing.T) state.BeaconState { return upgraded(t, hezeState(t), testForkSlot(t)) }

// lateDeposit is what an accepted late registration leaves in the queue.
func lateDeposit(key, address, amount uint64, sweepThreshold uint16, slot primitives.Slot) *ethpb.PendingDeposit {
	pubkey := registeredKey(key)
	credentials := testCredentials(params.BeaconConfig().CompoundingWithdrawalPrefixByte, address)
	binary.LittleEndian.PutUint16(credentials[1:], sweepThreshold)
	return &ethpb.PendingDeposit{
		PublicKey: pubkey[:], WithdrawalCredentials: credentials, Amount: amount, Slot: slot,
		Signature: bytesutil.PadTo(testXMSSKey(key+1<<32), fieldparams.BLSSignatureLength),
	}
}

func finalize(t *testing.T, st state.BeaconState, epoch primitives.Epoch) {
	require.NoError(t, st.SetFinalizedCheckpoint(&ethpb.Checkpoint{Epoch: epoch, Root: make([]byte, fieldparams.RootLength)}))
}

func processQueue(t *testing.T, st state.BeaconState) {
	require.NoError(t, electra.ProcessPendingDeposits(t.Context(), st, primitives.Gwei(testValidators*32*increment)))
}

// Final entries are applied in order up to the limit, and the first one that is not final stops the rest.
func TestProcessPendingDepositsPQ_Queue(t *testing.T) {
	limit := int(params.BeaconConfig().MaxPendingDepositsPerEpochPQ)
	const finalSlot = testForkEpoch * 32
	queue := func(st state.BeaconState, count int) {
		var deposits []*ethpb.PendingDeposit
		for i := range uint64(count) {
			deposits = append(deposits, lateDeposit(1000+i, 200, 2048*increment, 2048, testForkSlot(t)))
		}
		require.NoError(t, st.SetPendingDeposits(deposits))
	}
	base := upgradedState(t)
	require.Equal(t, primitives.Slot(finalSlot), testForkSlot(t))

	st := base.Copy()
	queue(st, 2*limit+1)
	processQueue(t, st)
	require.Equal(t, testValidators, st.NumValidators())
	require.Equal(t, 2*limit+1, len(pendingDeposits(t, st)))
	finalize(t, st, testForkEpoch)
	for _, want := range []int{limit, 2 * limit, 2*limit + 1, 2*limit + 1} {
		processQueue(t, st)
		require.Equal(t, testValidators+want, st.NumValidators())
		require.Equal(t, 2*limit+1-want, len(pendingDeposits(t, st)))
	}
	for i := range uint64(2*limit + 1) {
		require.Equal(t, registeredKey(1000+i), st.PubkeyAtIndex(primitives.ValidatorIndex(testValidators+i)))
	}

	st = base.Copy()
	queue(st, 4)
	deposits := pendingDeposits(t, st)
	deposits[2].Slot++
	require.NoError(t, st.SetPendingDeposits(deposits))
	finalize(t, st, testForkEpoch)
	processQueue(t, st)
	require.Equal(t, testValidators+2, st.NumValidators())
	require.DeepEqual(t, deposits[2:], pendingDeposits(t, st))
}

// The new validator is activated once its eligibility is final, and enters the core within the entry limit.
func TestProcessPendingDepositsPQ_NewValidator(t *testing.T) {
	cfg := params.BeaconConfig()
	const count = 40
	st := upgradedState(t)
	deposits := []*ethpb.PendingDeposit{lateDeposit(1000, 200, 40*increment+7, 9000, 0), lateDeposit(1001, 201, 40*increment+7, 33, 0)}
	for i := range uint64(count - 2) {
		deposits = append(deposits, lateDeposit(1002+i, 202+i, 32*increment, 64, 0))
	}
	require.NoError(t, st.SetPendingDeposits(deposits))
	finalize(t, st, testForkEpoch)
	processQueue(t, st)
	require.Equal(t, testValidators+count, st.NumValidators())
	for i, want := range [][2]uint64{{8192, 40}, {33, 33}, {64, 32}} {
		index := primitives.ValidatorIndex(testValidators + i)
		v, err := st.ValidatorAtIndexReadOnly(index)
		require.NoError(t, err)
		require.Equal(t, registeredKey(1000+uint64(i)), v.PublicKey())
		require.DeepEqual(t, testAddress(200+uint64(i)), v.GetWithdrawalCredentials()[12:])
		require.Equal(t, want[0]*increment, v.MaxEffectiveBalance())
		require.Equal(t, want[1]*increment, v.EffectiveBalance())
		require.Equal(t, deposits[i].Amount, balanceAt(t, st, index))
		require.Equal(t, false, v.Slashed())
		for _, epoch := range []primitives.Epoch{v.ActivationEligibilityEpoch(), v.ActivationEpoch(), v.ExitEpoch(), v.WithdrawableEpoch()} {
			require.Equal(t, cfg.FarFutureEpoch, epoch)
		}
		vrfRoot, err := st.VrfRootAtIndex(index)
		require.NoError(t, err)
		require.DeepEqual(t, deposits[i].Signature[:fieldparams.VRFNodeLength], vrfRoot[:])
	}

	lateInCore := func(epoch primitives.Epoch) (late int) {
		set, err := st.AttestingSet(epoch)
		require.NoError(t, err)
		for _, i := range set.Core {
			if i >= testValidators {
				late++
			}
		}
		return late
	}
	const eligible = testForkEpoch + 1
	activation := helpers.ActivationExitEpoch(eligible + 1)
	previous := 0
	for epoch := primitives.Epoch(testForkEpoch + 1); epoch < activation+4; epoch++ {
		var err error
		st, err = transition.ProcessSlots(t.Context(), st, cfg.SlotsPerEpoch.Mul(uint64(epoch)))
		require.NoError(t, err)
		require.NoError(t, st.SetLatestBlockHeader(newBlockHeader(st.Slot())))
		finalize(t, st, epoch-1)
		v, err := st.ValidatorAtIndexReadOnly(testValidators)
		require.NoError(t, err)
		require.Equal(t, primitives.Epoch(eligible), v.ActivationEligibilityEpoch())
		if epoch > eligible+1 {
			require.Equal(t, activation, v.ActivationEpoch())
		}
		late := lateInCore(epoch)
		if epoch < activation {
			require.Equal(t, 0, late)
			continue
		}
		require.Equal(t, true, late > previous && late < count, "%d late validators in the core of epoch %d", late, epoch)
		limit := uint64(helpers.ExitChurnLimitForVersion(version.PQ, testRegistered*32*increment))
		require.Equal(t, true, uint64(late)*32*increment <= limit*uint64(epoch-activation+1))
		previous = late
	}
}

func lateRequest(validator, key uint64) *enginev1.ValidatorPQRegistrationRequest {
	return &enginev1.ValidatorPQRegistrationRequest{
		SourceAddress:   testAddress(validator),
		ValidatorPubkey: testBLSKey(validator),
		PqData:          append(testXMSSKey(key), testXMSSKey(key+1<<32)...),
		SweepThreshold:  []byte{64, 0},
	}
}

func register(t *testing.T, st state.BeaconState, requests ...*enginev1.ValidatorPQRegistrationRequest) {
	applyRequests(t, st, &enginev1.ExecutionRequestsPQ{ValidatorPqRegistrations: requests})
}

// requireIgnored checks that a request does nothing, also when a valid one for the same key follows it in the block.
func requireIgnored(t *testing.T, st state.BeaconState, request *enginev1.ValidatorPQRegistrationRequest) {
	without, with, followed := st.Copy(), st.Copy(), st.Copy()
	register(t, without)
	register(t, with, request)
	require.Equal(t, stateRoot(t, without), stateRoot(t, with))

	valid := lateRequest(255, 1255)
	copy(valid.PqData, request.PqData[:fieldparams.XMSSPubkeyLength])
	if _, taken := st.ValidatorIndexByPubkey(stateutil.PadXMSSPubkey(valid.PqData[:fieldparams.XMSSPubkeyLength])); taken || slices.Max(valid.PqData[:32]) == 0 {
		return
	}
	register(t, followed, request, valid)
	require.Equal(t, len(pendingDeposits(t, st))+1, len(pendingDeposits(t, followed)))
}

func TestLateRegistration_RequestChecks(t *testing.T) {
	cfg := params.BeaconConfig()
	const slashed, poor, exiting, exited, payable, withdrawn = 210, 211, 212, 213, 214, 215
	refund := leftover(300, 1, 300, 40)
	st := upgraded(t, hezeState(t, withDeposits(refund), func(s *ethpb.BeaconStateHeze) {
		s.Validators[slashed].Slashed = true
		s.Validators[slashed].ExitEpoch, s.Validators[slashed].WithdrawableEpoch = testForkEpoch+1, 9000
		s.Validators[exiting].ExitEpoch, s.Validators[exiting].WithdrawableEpoch = testForkEpoch+3, testForkEpoch+259
		s.Validators[exited].ExitEpoch, s.Validators[exited].WithdrawableEpoch = testForkEpoch-3, testForkEpoch+253
	}), testForkSlot(t))
	// Set after the upgrade, which sets the withdrawable epoch of unregistered validators itself.
	// Withdrawable at the fork, so ignored. Withdrawable one epoch later, so it counts.
	for index, epoch := range map[primitives.ValidatorIndex]primitives.Epoch{withdrawn: testForkEpoch, payable: testForkEpoch + 1} {
		v, err := st.ValidatorAtIndex(index)
		require.NoError(t, err)
		v.ExitEpoch, v.WithdrawableEpoch = 1, epoch
		require.NoError(t, st.UpdateValidatorAtIndex(index, v))
	}
	require.NoError(t, st.UpdateBalancesAtIndex(poor, cfg.MinActivationBalance-1))

	consolidation := lateRequest(200, 1000)
	consolidation.PqData = append(make([]byte, 32), testBLSKey(5)...)
	otherSender := lateRequest(200, 1000)
	otherSender.SourceAddress = testAddress(201)
	for name, request := range map[string]*enginev1.ValidatorPQRegistrationRequest{
		"consolidation":         consolidation,
		"unknown public key":    lateRequest(400, 1000),
		"registered in time":    lateRequest(5, 1000),
		"sender":                otherSender,
		"slashed":               lateRequest(slashed, 1000),
		"withdrawable":          lateRequest(withdrawn, 1000),
		"balance":               lateRequest(poor, 1000),
		"owner of the leftover": lateRequest(300, 1000),
	} {
		t.Run(name, func(t *testing.T) { requireIgnored(t, st, request) })
	}

	require.NoError(t, st.UpdateBalancesAtIndex(poor, cfg.MinActivationBalance))
	for _, validator := range []uint64{200, poor, exiting, exited, payable} {
		after := st.Copy()
		register(t, after, lateRequest(validator, 1000))
		require.Equal(t, 1, len(pendingDeposits(t, after)))
	}
}

// The sweep threshold must cover the effective balance of the old validator.
func TestLateRegistration_SweepThreshold(t *testing.T) {
	st := upgradedState(t)
	v, err := st.ValidatorAtIndex(200)
	require.NoError(t, err)
	v.EffectiveBalance = 2048 * increment
	require.NoError(t, st.UpdateValidatorAtIndex(200, v))
	require.NoError(t, st.UpdateBalancesAtIndex(200, 2048*increment+5))
	request := lateRequest(200, 1000)
	for _, tooLow := range []uint16{0, 32, 2047} {
		binary.LittleEndian.PutUint16(request.SweepThreshold, tooLow)
		requireIgnored(t, st, request)
	}
	for threshold, maxEffectiveBalance := range map[uint16]uint64{2048: 2048, 2049: 2049, 8192: 8192, 8193: 8192, 65535: 8192} {
		binary.LittleEndian.PutUint16(request.SweepThreshold, threshold)
		after := st.Copy()
		register(t, after, request)
		deposits := pendingDeposits(t, after)
		require.Equal(t, 1, len(deposits))
		require.DeepEqual(t, request.SweepThreshold, deposits[0].WithdrawalCredentials[1:3])
		finalize(t, after, testForkEpoch)
		processQueue(t, after)
		created, err := after.ValidatorAtIndexReadOnly(testValidators)
		require.NoError(t, err)
		require.Equal(t, maxEffectiveBalance*increment, created.MaxEffectiveBalance())
	}
}

// No two validators can hold one key.
func TestLateRegistration_DuplicateKeys(t *testing.T) {
	st := upgradedState(t)
	requireIgnored(t, st, lateRequest(200, 5)) // Of a validator that registered in time.
	register(t, st, lateRequest(200, 1000), lateRequest(201, 1000), lateRequest(202, 1001))
	deposits := pendingDeposits(t, st)
	require.Equal(t, 2, len(deposits))
	require.DeepEqual(t, testAddress(200), deposits[0].WithdrawalCredentials[12:])
	require.DeepEqual(t, testAddress(202), deposits[1].WithdrawalCredentials[12:])
	require.Equal(t, uint64(0), balanceAt(t, st, 200))
	require.NotEqual(t, uint64(0), balanceAt(t, st, 201))

	register(t, st, lateRequest(201, 1000), lateRequest(203, 1001)) // In the queue.
	require.Equal(t, 2, len(pendingDeposits(t, st)))
	finalize(t, st, testForkEpoch)
	processQueue(t, st)
	register(t, st, lateRequest(201, 1000), lateRequest(203, 1001)) // Of a validator that registered late.
	require.Equal(t, 0, len(pendingDeposits(t, st)))
	register(t, st, lateRequest(201, 1002))
	require.Equal(t, 1, len(pendingDeposits(t, st)))
}

// The balance moves, and nothing else of the old validator changes.
func TestLateRegistration_MovesBalance(t *testing.T) {
	st := upgradedState(t)
	const balance = 33*increment + 7
	require.NoError(t, st.UpdateBalancesAtIndex(200, balance))
	require.NoError(t, st.SetSlot(st.Slot()+3))
	before, err := st.ValidatorAtIndex(200)
	require.NoError(t, err)
	register(t, st, lateRequest(200, 1000), lateRequest(200, 1001))
	require.DeepEqual(t, []*ethpb.PendingDeposit{lateDeposit(1000, 200, balance, 64, st.Slot())}, pendingDeposits(t, st))
	require.Equal(t, uint64(0), balanceAt(t, st, 200))
	after, err := st.ValidatorAtIndex(200)
	require.NoError(t, err)
	require.DeepEqual(t, before, after)
	requireIgnored(t, st, lateRequest(200, 1002))
	requireLookups(t, st)
}

// A validator holds a key on one branch, and a new validator holds the same key on the other.
func TestLateRegistration_OneKeyAtTwoIndices(t *testing.T) {
	db := dbtest.SetupDB(t)
	parent := hezeState(t)
	key := registeredKey(1000)
	registered := branchWithDeposits(t, parent, leftover(300, 1, 1, 32), leftover(301, 1, 1, 32))
	registrations, err := registered.ValidatorPQRegistrations()
	require.NoError(t, err)
	require.Equal(t, testRegistered, len(registrations))
	written, err := registered.SetValidatorPQRegistration(hezeRegistration(200, 1000, 0))
	require.NoError(t, err)
	require.Equal(t, true, written)
	missed := branchOf(t, parent)

	requireRegistered := func(st state.BeaconState) {
		index, ok := st.ValidatorIndexByPubkey(key)
		require.Equal(t, true, ok)
		require.Equal(t, primitives.ValidatorIndex(200), index)
		require.Equal(t, leftoverKey(leftover(300, 1, 1, 32)), st.PubkeyAtIndex(testValidators))
		requireIgnored(t, st, lateRequest(200, 1000))
		requireIgnored(t, st, lateRequest(201, 1000))
		requireLookups(t, st)
	}
	requireCreated := func(st state.BeaconState) {
		index, ok := st.ValidatorIndexByPubkey(key)
		require.Equal(t, true, ok)
		require.Equal(t, primitives.ValidatorIndex(testValidators), index)
		require.Equal(t, key, st.PubkeyAtIndex(testValidators))
		require.Equal(t, derivedKey(200), st.PubkeyAtIndex(200))
		requireIgnored(t, st, lateRequest(201, 1000))
		requireLookups(t, st)
	}
	create := func(st state.BeaconState) {
		requireLookups(t, st) // Nobody holds the key yet.
		register(t, st, lateRequest(200, 1000))
		finalize(t, st, testForkEpoch+1)
		processQueue(t, st)
		requireCreated(st)
	}

	// The new validator exists before the other branch is upgraded or loaded.
	x := upgraded(t, missed, testForkSlot(t))
	early := x.Copy()
	create(x)
	for range 2 {
		y := upgraded(t, registered, testForkSlot(t))
		for _, st := range []state.BeaconState{y, fromDisk(t, db, y), fromSSZ(t, y), y.Copy()} {
			requireRegistered(st)
			requireCreated(x)
			requireCreated(fromDisk(t, db, x))
			requireCreated(fromSSZ(t, x))
		}
	}
	// And after it, from states that share a map with x and from states that do not.
	for _, st := range []state.BeaconState{early, fromDisk(t, db, early), fromSSZ(t, early), upgraded(t, missed, testForkSlot(t)+1)} {
		create(st)
		requireCreated(x)
	}
}

// No validator is created while finality is stalled. Then the queue is applied in order, up to the limit per epoch.
func TestLateRegistration_FinalityStall(t *testing.T) {
	st := upgradedState(t)
	cfg := params.BeaconConfig().Copy()
	cfg.MaxPendingDepositsPerEpochPQ = 20 // Fewer than the unregistered validators of the test.
	params.OverrideBeaconConfig(cfg)
	advance := func(finalized primitives.Epoch) {
		epoch := slots.ToEpoch(st.Slot()) + 1
		var err error
		st, err = transition.ProcessSlots(t.Context(), st, cfg.SlotsPerEpoch.Mul(uint64(epoch)))
		require.NoError(t, err)
		require.NoError(t, st.SetLatestBlockHeader(newBlockHeader(st.Slot())))
		finalize(t, st, finalized)
	}
	const perEpoch, epochs = 9, 6
	registered := uint64(0)
	for range epochs {
		for range perEpoch {
			register(t, st, lateRequest(testRegistered+registered, 1000+registered))
			registered++
		}
		advance(testForkEpoch - 1)
		require.Equal(t, testValidators, st.NumValidators())
		require.Equal(t, int(registered), len(pendingDeposits(t, st)))
	}
	// The first two epochs of registrations become final, then all of them.
	for _, want := range []struct {
		finalized primitives.Epoch
		created   int
	}{{testForkEpoch + 1, 0}, {testForkEpoch + 1, 18}, {testForkEpoch + epochs, 18}, {testForkEpoch + epochs, 38}, {testForkEpoch + epochs, 54}, {testForkEpoch + epochs, 54}} {
		advance(want.finalized)
		require.Equal(t, testValidators+want.created, st.NumValidators())
	}
	for i := range registered {
		require.Equal(t, registeredKey(1000+i), st.PubkeyAtIndex(primitives.ValidatorIndex(testValidators+i)))
	}
	requireLookups(t, st)
}
