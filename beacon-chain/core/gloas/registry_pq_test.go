package gloas_test

import (
	"encoding/binary"
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/helpers"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/transition"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/db/iface"
	dbtest "github.com/OffchainLabs/prysm/v7/beacon-chain/db/testing"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	state_native "github.com/OffchainLabs/prysm/v7/beacon-chain/state/state-native"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	"github.com/OffchainLabs/prysm/v7/encoding/bytesutil"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/runtime/version"
	"github.com/OffchainLabs/prysm/v7/testing/require"
	"github.com/OffchainLabs/prysm/v7/testing/util"
	"github.com/OffchainLabs/prysm/v7/time/slots"
)

const (
	testValidators = 256
	testRegistered = 192 // Validators from this index on did not register before the upgrade.
	testForkEpoch  = 6
	increment      = 1_000_000_000
)

type paddedKey = [fieldparams.BLSPubkeyLength]byte

func testBLSKey(i uint64) []byte {
	key := make([]byte, fieldparams.BLSPubkeyLength)
	key[0] = 0xa0
	binary.LittleEndian.PutUint64(key[8:], i)
	return key
}

func testXMSSKey(i uint64) []byte {
	key := make([]byte, fieldparams.XMSSPubkeyLength)
	key[0] = 1
	binary.LittleEndian.PutUint64(key[8:], i)
	return key
}

func testAddress(i uint64) []byte {
	address := make([]byte, fieldparams.FeeRecipientLength)
	binary.LittleEndian.PutUint64(address, i+1)
	return address
}

func testCredentials(prefix byte, address uint64) []byte {
	credentials := make([]byte, fieldparams.RootLength)
	credentials[0] = prefix
	copy(credentials[12:], testAddress(address))
	return credentials
}

func registeredKey(i uint64) paddedKey { return stateutil.PadXMSSPubkey(testXMSSKey(i)) }

func derivedKey(i uint64) paddedKey {
	key := helpers.LegacyXMSSPubkey(testBLSKey(i))
	return stateutil.PadXMSSPubkey(key[:])
}

// Caches tell states apart by their latest block, so each state of a test needs its own.
var testBlocks uint64

func newBlockHeader(slot primitives.Slot) *ethpb.BeaconBlockHeader {
	testBlocks++
	root := bytesutil.PadTo(binary.LittleEndian.AppendUint64(nil, testBlocks), fieldparams.RootLength)
	zero := make([]byte, fieldparams.RootLength)
	return &ethpb.BeaconBlockHeader{Slot: slot, ParentRoot: zero, StateRoot: zero, BodyRoot: root}
}

// hezeState returns the state at the last slot before the upgrade, which finalized epoch 4.
func hezeState(t *testing.T, options ...func(*ethpb.BeaconStateHeze)) state.BeaconState {
	params.SetupTestConfigCleanup(t)
	params.SetGenesisFork(t, params.BeaconConfig(), version.Heze)
	cfg := params.BeaconConfig().Copy()
	cfg.PQForkEpoch = testForkEpoch
	cfg.InitializeForkSchedule()
	params.OverrideBeaconConfig(cfg)
	helpers.ClearCache()
	t.Cleanup(helpers.ClearCache)

	st, err := util.NewBeaconStateHeze(func(s *ethpb.BeaconStateHeze) error {
		s.Slot = testForkSlot(t) - 1
		s.Fork = &ethpb.Fork{PreviousVersion: cfg.GloasForkVersion, CurrentVersion: cfg.HezeForkVersion}
		s.LatestExecutionPayloadBid.Slot = s.Slot
		s.LatestBlockHeader = newBlockHeader(s.Slot)
		s.FinalizedCheckpoint.Epoch = testForkEpoch - 2
		s.CurrentJustifiedCheckpoint.Epoch = testForkEpoch - 1
		s.PreviousJustifiedCheckpoint.Epoch = testForkEpoch - 1
		for i := range uint64(testValidators) {
			s.Validators = append(s.Validators, &ethpb.Validator{
				PublicKey:             testBLSKey(i),
				WithdrawalCredentials: testCredentials(cfg.ETH1AddressWithdrawalPrefixByte, i),
				EffectiveBalance:      cfg.MinActivationBalance,
				ExitEpoch:             cfg.FarFutureEpoch,
				WithdrawableEpoch:     cfg.FarFutureEpoch,
			})
			s.Balances = append(s.Balances, cfg.MinActivationBalance)
			s.InactivityScores = append(s.InactivityScores, 0)
			s.PreviousEpochParticipation = append(s.PreviousEpochParticipation, 7)
			s.CurrentEpochParticipation = append(s.CurrentEpochParticipation, 7)
			if i < testRegistered {
				s.ValidatorPqRegistrations = append(s.ValidatorPqRegistrations, hezeRegistration(i, i, 0))
			}
		}
		for _, option := range options {
			option(s)
		}
		return nil
	})
	require.NoError(t, err)
	return st
}

func hezeRegistration(validator, key uint64, slot primitives.Slot) *ethpb.ValidatorPQRegistration {
	return &ethpb.ValidatorPQRegistration{
		ValidatorIndex: primitives.ValidatorIndex(validator),
		TargetIndex:    primitives.ValidatorIndex(validator),
		PqData:         append(testXMSSKey(key), testXMSSKey(key)...),
		SweepThreshold: make([]byte, fieldparams.SweepThresholdLength),
		Slot:           slot,
	}
}

func testForkSlot(t *testing.T) primitives.Slot {
	slot, err := slots.EpochStart(testForkEpoch)
	require.NoError(t, err)
	return slot
}

// upgraded returns a copy of st at slot, which is at or after the upgrade.
func upgraded(t *testing.T, st state.BeaconState, slot primitives.Slot) state.BeaconState {
	st, err := transition.ProcessSlots(t.Context(), st.Copy(), slot)
	require.NoError(t, err)
	require.Equal(t, version.PQ, st.Version())
	return st
}

func stateRoot(t *testing.T, st state.BeaconState) [32]byte {
	root, err := st.HashTreeRoot(t.Context())
	require.NoError(t, err)
	return root
}

// branchOf returns a copy of st on another block.
func branchOf(t *testing.T, st state.BeaconState) state.BeaconState {
	st = st.Copy()
	require.NoError(t, st.SetLatestBlockHeader(newBlockHeader(st.Slot())))
	return st
}

// fromDisk returns st as saved to and loaded from the database.
func fromDisk(t *testing.T, db iface.HeadAccessDatabase, st state.BeaconState) state.BeaconState {
	root := [32]byte{1}
	require.NoError(t, db.SaveState(t.Context(), st, root))
	loaded, err := db.State(t.Context(), root)
	require.NoError(t, err)
	return loaded
}

// fromSSZ returns st decoded from its SSZ encoding.
func fromSSZ(t *testing.T, st state.BeaconState) state.BeaconState {
	enc, err := st.MarshalSSZ()
	require.NoError(t, err)
	container := &ethpb.BeaconStatePQ{}
	require.NoError(t, container.UnmarshalSSZ(enc))
	loaded, err := state_native.NewUnsafe(container)
	require.NoError(t, err)
	return loaded
}

// requireLookups compares every key lookup with a scan of the registry, which is the lookup of the spec.
func requireLookups(t *testing.T, st state.BeaconState, more ...paddedKey) {
	held := make(map[paddedKey]primitives.ValidatorIndex)
	for i, v := range st.ValidatorsReadOnlySeq() {
		if _, ok := held[v.PublicKey()]; !ok {
			held[v.PublicKey()] = i
		}
	}
	for i := range uint64(testValidators) {
		more = append(more, derivedKey(i), registeredKey(i), registeredKey(1000+i), paddedKey(testBLSKey(i)))
	}
	for _, key := range more {
		want, ok := held[key]
		got, found := st.ValidatorIndexByPubkey(key)
		require.Equal(t, ok, found)
		require.Equal(t, want, got)
	}
}

// Two branches give one key to different validators, and each state resolves keys from its own registry.
func TestUpgradeToPQ_BranchesWithDifferentRegistrations(t *testing.T) {
	db := dbtest.SetupDB(t)
	parent := hezeState(t)
	branch := func(registrations ...*ethpb.ValidatorPQRegistration) state.BeaconState {
		st := branchOf(t, parent)
		for _, registration := range registrations {
			written, err := st.SetValidatorPQRegistration(registration)
			require.NoError(t, err)
			require.Equal(t, true, written)
		}
		return upgraded(t, st, testForkSlot(t))
	}
	branches := []struct {
		st     state.BeaconState
		holder primitives.ValidatorIndex
	}{
		{branch(hezeRegistration(200, 1000, 0)), 200},
		{branch(hezeRegistration(201, 1000, 0)), 201},
		{branch(), testValidators},
	}
	for range 2 {
		for _, b := range branches {
			for _, st := range []state.BeaconState{b.st, b.st.Copy(), fromDisk(t, db, b.st), fromSSZ(t, b.st)} {
				index, ok := st.ValidatorIndexByPubkey(registeredKey(1000))
				require.Equal(t, b.holder != testValidators, ok)
				if ok {
					require.Equal(t, b.holder, index)
				}
				requireLookups(t, st)
				require.Equal(t, stateRoot(t, b.st), stateRoot(t, st))
			}
		}
	}
}

// Only a final registration counts, and a later one hides it.
func TestUpgradeToPQ_LateChangesOfRegistrations(t *testing.T) {
	finalized := params.BeaconConfig().SlotsPerEpoch.Mul(testForkEpoch - 2)
	st := upgraded(t, hezeState(t, func(s *ethpb.BeaconStateHeze) {
		s.ValidatorPqRegistrations[5] = hezeRegistration(5, 1005, finalized)
		s.ValidatorPqRegistrations[6] = hezeRegistration(6, 1006, finalized+1) // Replaced a final one.
		s.ValidatorPqRegistrations = append(s.ValidatorPqRegistrations, hezeRegistration(200, 1200, finalized+1))
	}), testForkSlot(t))
	for index, want := range map[primitives.ValidatorIndex]paddedKey{5: registeredKey(1005), 6: derivedKey(6), 200: derivedKey(200)} {
		require.Equal(t, want, st.PubkeyAtIndex(index))
		v, err := st.ValidatorAtIndexReadOnly(index)
		require.NoError(t, err)
		require.Equal(t, index == 5, v.ExitEpoch() == params.BeaconConfig().FarFutureEpoch)
	}
	requireLookups(t, st)
}

// Every unregistered validator that is not slashed has exited, and all are withdrawable at the same epoch or later.
func TestUpgradeToPQ_UnregisteredValidatorsExit(t *testing.T) {
	cfg := params.BeaconConfig()
	far := cfg.FarFutureEpoch
	delayed := testForkEpoch + cfg.UnregisteredValidatorWithdrawabilityDelay
	cases := map[int]struct {
		slashed                         bool
		exit, withdrawable              primitives.Epoch
		wantExit, wantWithdrawableEpoch primitives.Epoch
	}{
		5:   {false, 9, 265, 9, 265}, // Registered.
		200: {false, far, far, testForkEpoch, delayed},
		201: {false, 9, 265, testForkEpoch, delayed},
		202: {false, 3, 259, 3, delayed},
		203: {false, 3, delayed + 1, 3, delayed + 1},
		204: {false, 1, testForkEpoch - 1, 1, testForkEpoch - 1},
		205: {false, 1, testForkEpoch, 1, delayed},
		206: {true, 9, 8000, 9, 8000},
	}
	st := upgraded(t, hezeState(t, func(s *ethpb.BeaconStateHeze) {
		for i, c := range cases {
			s.Validators[i].Slashed, s.Validators[i].ExitEpoch, s.Validators[i].WithdrawableEpoch = c.slashed, c.exit, c.withdrawable
		}
	}), testForkSlot(t))
	for i, c := range cases {
		v, err := st.ValidatorAtIndexReadOnly(primitives.ValidatorIndex(i))
		require.NoError(t, err)
		require.Equal(t, c.wantExit, v.ExitEpoch(), "exit epoch of %d", i)
		require.Equal(t, c.wantWithdrawableEpoch, v.WithdrawableEpoch(), "withdrawable epoch of %d", i)
	}
}
