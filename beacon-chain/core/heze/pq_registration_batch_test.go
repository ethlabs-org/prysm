package heze_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/heze"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	enginev1 "github.com/OffchainLabs/prysm/v7/proto/engine/v1"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/testing/require"
	"github.com/OffchainLabs/prysm/v7/testing/util"
)

// The validators of batchState: validator i has public key batchPubkey(i) and, unless noted,
// compounding credentials with the withdrawal address batchAddress(i).
const (
	batchValidators = 48
	batchSlot       = 1000 // epoch 31
)

func batchPubkey(i int) []byte {
	k := make([]byte, fieldparams.BLSPubkeyLength)
	binary.BigEndian.PutUint16(k[:2], uint16(i+1))
	return k
}

func batchAddress(i int) []byte {
	a := make([]byte, 20)
	binary.BigEndian.PutUint16(a[18:], uint16(i+1))
	return a
}

// batchKey returns PQ data whose PQ public key (the first 40 bytes) is key k.
func batchKey(k byte, rest byte) []byte {
	d := make([]byte, fieldparams.ValidatorPQDataLength)
	d[0], d[39], d[79] = k, k, rest
	return d
}

// batchState returns a state with batchValidators validators. Every seventh validator from 1 has
// exited, every seventh from 2 has BLS credentials, every seventh from 3 is not active yet, every
// seventh from 4 is exiting, and the others are active with execution credentials.
func batchState(t testing.TB, regs []*ethpb.ValidatorPQRegistration) state.BeaconState {
	cfg := params.BeaconConfig()
	st, err := util.NewBeaconStateHeze(func(s *ethpb.BeaconStateHeze) error {
		s.Slot = batchSlot
		for i := range batchValidators {
			wc := make([]byte, 32)
			wc[0] = cfg.CompoundingWithdrawalPrefixByte
			if i%2 == 0 {
				wc[0] = cfg.ETH1AddressWithdrawalPrefixByte
			}
			copy(wc[12:], batchAddress(i))
			v := &ethpb.Validator{PublicKey: batchPubkey(i), WithdrawalCredentials: wc, ExitEpoch: cfg.FarFutureEpoch, WithdrawableEpoch: cfg.FarFutureEpoch}
			switch i % 7 {
			case 1:
				v.ExitEpoch, v.WithdrawableEpoch = 20, 30
			case 2:
				v.WithdrawalCredentials[0] = cfg.BLSWithdrawalPrefixByte
			case 3:
				v.ActivationEpoch = cfg.FarFutureEpoch
			case 4:
				v.ExitEpoch, v.WithdrawableEpoch = 40, 50
			}
			s.Validators = append(s.Validators, v)
		}
		s.Balances = make([]uint64, batchValidators)
		s.ValidatorPqRegistrations = regs
		return nil
	})
	require.NoError(t, err)
	return st
}

func batchSelf(i int, k byte, sweep byte) *enginev1.ValidatorPQRegistrationRequest {
	return &enginev1.ValidatorPQRegistrationRequest{
		SourceAddress:   batchAddress(i),
		ValidatorPubkey: batchPubkey(i),
		PqData:          batchKey(k, sweep),
		SweepThreshold:  []byte{sweep, 0},
	}
}

func batchConsolidation(i, target int) *enginev1.ValidatorPQRegistrationRequest {
	d := make([]byte, fieldparams.ValidatorPQDataLength)
	copy(d[fieldparams.ValidatorPQDataLength-fieldparams.BLSPubkeyLength:], batchPubkey(target))
	return &enginev1.ValidatorPQRegistrationRequest{
		SourceAddress:   batchAddress(i),
		ValidatorPubkey: batchPubkey(i),
		PqData:          d,
		SweepThreshold:  make([]byte, fieldparams.SweepThresholdLength),
	}
}

func selfEntry(i int, k byte) *ethpb.ValidatorPQRegistration {
	return &ethpb.ValidatorPQRegistration{
		ValidatorIndex: primitives.ValidatorIndex(i), PqData: batchKey(k, 0), TargetIndex: primitives.ValidatorIndex(i),
		SweepThreshold: make([]byte, 2), Slot: 7,
	}
}

func consolidationEntry(i, target int) *ethpb.ValidatorPQRegistration {
	return &ethpb.ValidatorPQRegistration{
		ValidatorIndex: primitives.ValidatorIndex(i), PqData: make([]byte, fieldparams.ValidatorPQDataLength),
		TargetIndex: primitives.ValidatorIndex(target), SweepThreshold: make([]byte, 2), Slot: 7,
	}
}

// specProcess is process_validator_pq_registration_request of consensus-specs b7568632
// (specs/heze/beacon-chain.md), transcribed line by line onto a copy of the registration list.
func specProcess(t testing.TB, st state.BeaconState, regs []*ethpb.ValidatorPQRegistration, req *enginev1.ValidatorPQRegistrationRequest) []*ethpb.ValidatorPQRegistration {
	cfg := params.BeaconConfig()
	index := func(pubkey []byte) (primitives.ValidatorIndex, bool) {
		for i := range st.NumValidators() {
			v, err := st.ValidatorAtIndexReadOnly(primitives.ValidatorIndex(i))
			require.NoError(t, err)
			pk := v.PublicKey()
			if bytes.Equal(pk[:], pubkey) {
				return primitives.ValidatorIndex(i), true
			}
		}
		return 0, false
	}
	validatorIndex, ok := index(req.ValidatorPubkey)
	if !ok {
		return regs
	}
	validator, err := st.ValidatorAtIndexReadOnly(validatorIndex)
	require.NoError(t, err)
	if validator.ExitEpoch() != cfg.FarFutureEpoch {
		return regs
	}
	wc := validator.GetWithdrawalCredentials()
	if wc[0] != cfg.ETH1AddressWithdrawalPrefixByte && wc[0] != cfg.CompoundingWithdrawalPrefixByte {
		return regs
	}
	if !bytes.Equal(wc[12:], req.SourceAddress) {
		return regs
	}

	var targetIndex primitives.ValidatorIndex
	var pqData []byte
	if !bytes.Equal(req.PqData[:32], make([]byte, 32)) {
		targetIndex = validatorIndex
		pqData = req.PqData
		for _, r := range regs {
			if r.ValidatorIndex == validatorIndex {
				continue
			}
			if bytes.Equal(r.PqData[:40], req.PqData[:40]) {
				return regs
			}
		}
	} else {
		ti, ok := index(req.PqData[32:])
		if !ok {
			return regs
		}
		targetIndex = ti
		pqData = make([]byte, fieldparams.ValidatorPQDataLength)
		if targetIndex == validatorIndex {
			return regs
		}
		if binary.LittleEndian.Uint16(req.SweepThreshold) != 0 {
			return regs
		}
		target, err := st.ValidatorAtIndexReadOnly(targetIndex)
		require.NoError(t, err)
		epoch := primitives.Epoch(uint64(st.Slot()) / uint64(cfg.SlotsPerEpoch))
		if !(target.ActivationEpoch() <= epoch && epoch < target.ExitEpoch()) {
			return regs
		}
		if target.ExitEpoch() != cfg.FarFutureEpoch {
			return regs
		}
		registered := false
		for _, r := range regs {
			if r.TargetIndex == r.ValidatorIndex && r.ValidatorIndex == targetIndex {
				registered = true
			}
		}
		if !registered {
			return regs
		}
	}

	entry := &ethpb.ValidatorPQRegistration{
		ValidatorIndex: validatorIndex, PqData: bytes.Clone(pqData), TargetIndex: targetIndex,
		SweepThreshold: bytes.Clone(req.SweepThreshold), Slot: st.Slot(),
	}
	for i, r := range regs {
		if r.ValidatorIndex == validatorIndex {
			regs[i] = entry
			return regs
		}
	}
	return append(regs, entry)
}

// checkAgainstSpec applies reqs as one payload, and compares the registration list and the state
// root with the spec's. It returns the state root.
func checkAgainstSpec(t testing.TB, pre []*ethpb.ValidatorPQRegistration, reqs []*enginev1.ValidatorPQRegistrationRequest) [32]byte {
	st := batchState(t, ethpb.CopySlice(pre))
	require.NoError(t, heze.ProcessValidatorPQRegistrationRequests(st, reqs))
	got, err := st.ValidatorPQRegistrations()
	require.NoError(t, err)

	ref := batchState(t, ethpb.CopySlice(pre))
	want := ethpb.CopySlice(pre)
	for _, req := range reqs {
		want = specProcess(t, ref, want, req)
	}
	require.DeepEqual(t, want, got)
	require.NoError(t, ref.SetValidatorPQRegistrations(want))

	gotRoot, err := st.HashTreeRoot(t.Context())
	require.NoError(t, err)
	wantRoot, err := ref.HashTreeRoot(t.Context())
	require.NoError(t, err)
	require.Equal(t, wantRoot, gotRoot)
	return gotRoot
}

func TestProcessValidatorPQRegistrationRequests_InOnePayload(t *testing.T) {
	// Validators 0, 5, 6, 7, 12, 13 and 14 are active with execution credentials.
	tests := []struct {
		name string
		pre  []*ethpb.ValidatorPQRegistration
		reqs []*enginev1.ValidatorPQRegistrationRequest
		want int // registrations after the payload
	}{
		{"same key, two validators", nil, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(0, 1, 0), batchSelf(5, 1, 0)}, 1},
		{"same key, same validator twice", nil, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(0, 1, 0), batchSelf(0, 1, 3)}, 1},
		{"key freed, then taken", []*ethpb.ValidatorPQRegistration{selfEntry(0, 1)}, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(0, 2, 0), batchSelf(5, 1, 0)}, 2},
		{"key taken before it is freed", []*ethpb.ValidatorPQRegistration{selfEntry(0, 1)}, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(5, 1, 0), batchSelf(0, 2, 0)}, 1},
		{"key freed in the payload, then taken", nil, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(0, 1, 0), batchSelf(0, 2, 0), batchSelf(5, 1, 0)}, 2},
		{"target registers before", nil, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(6, 1, 0), batchConsolidation(0, 6)}, 2},
		{"target registers after", nil, []*enginev1.ValidatorPQRegistrationRequest{batchConsolidation(0, 6), batchSelf(6, 1, 0)}, 1},
		{"target became a consolidation before", []*ethpb.ValidatorPQRegistration{selfEntry(6, 1), selfEntry(7, 2)}, []*enginev1.ValidatorPQRegistrationRequest{batchConsolidation(6, 7), batchConsolidation(0, 6)}, 2},
		{"target became a consolidation after", []*ethpb.ValidatorPQRegistration{selfEntry(6, 1), selfEntry(7, 2)}, []*enginev1.ValidatorPQRegistrationRequest{batchConsolidation(0, 6), batchConsolidation(6, 7)}, 3},
		{"consolidation back to self, key of another", []*ethpb.ValidatorPQRegistration{selfEntry(7, 2), consolidationEntry(6, 7)}, []*enginev1.ValidatorPQRegistrationRequest{batchSelf(6, 2, 0), batchSelf(6, 3, 0)}, 2},
		{"ignored requests", []*ethpb.ValidatorPQRegistration{selfEntry(0, 1)}, []*enginev1.ValidatorPQRegistrationRequest{
			{SourceAddress: batchAddress(60), ValidatorPubkey: batchPubkey(60), PqData: batchKey(9, 0), SweepThreshold: make([]byte, 2)}, // unknown validator
			batchSelf(1, 9, 0), // exited
			batchSelf(2, 9, 0), // BLS credentials
			{SourceAddress: batchAddress(6), ValidatorPubkey: batchPubkey(5), PqData: batchKey(9, 0), SweepThreshold: make([]byte, 2)}, // wrong address
			batchConsolidation(5, 5),  // into itself
			batchConsolidation(5, 3),  // target not active
			batchConsolidation(5, 4),  // target exiting
			batchConsolidation(5, 60), // unknown target
			func() *enginev1.ValidatorPQRegistrationRequest {
				r := batchConsolidation(5, 0)
				r.SweepThreshold = []byte{1, 0}
				return r
			}(), // sweep threshold
			batchConsolidation(5, 6), // target not registered
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkAgainstSpec(t, tt.pre, tt.reqs)
			st := batchState(t, ethpb.CopySlice(tt.pre))
			require.NoError(t, heze.ProcessValidatorPQRegistrationRequests(st, tt.reqs))
			regs, err := st.ValidatorPQRegistrations()
			require.NoError(t, err)
			require.Equal(t, tt.want, len(regs))
		})
	}
}

// TestProcessValidatorPQRegistrationRequests_Random compares random payloads with the spec. Keys
// come from a small set, so that many requests collide. With REG_ROOTS_OUT set, it writes each
// payload's state root to that file, to compare builds.
func TestProcessValidatorPQRegistrationRequests_Random(t *testing.T) {
	var out *os.File
	if path := os.Getenv("REG_ROOTS_OUT"); path != "" {
		f, err := os.Create(path)
		require.NoError(t, err)
		defer func() { require.NoError(t, f.Close()) }()
		out = f
	}
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed))
		var pre []*ethpb.ValidatorPQRegistration
		used := map[int]bool{}
		for range rng.Intn(20) {
			i := rng.Intn(batchValidators)
			if used[i] {
				continue
			}
			used[i] = true
			if target := rng.Intn(batchValidators); target != i && rng.Intn(3) == 0 {
				pre = append(pre, consolidationEntry(i, target))
			} else {
				pre = append(pre, selfEntry(i, byte(1+rng.Intn(12))))
			}
		}
		reqs := make([]*enginev1.ValidatorPQRegistrationRequest, rng.Intn(64))
		for j := range reqs {
			i := rng.Intn(batchValidators + 2) // two unknown validators
			switch rng.Intn(4) {
			case 0:
				reqs[j] = batchConsolidation(i, rng.Intn(batchValidators+2))
			default:
				reqs[j] = batchSelf(i, byte(1+rng.Intn(12)), byte(rng.Intn(3)))
			}
			if rng.Intn(20) == 0 {
				reqs[j].SourceAddress = batchAddress(rng.Intn(batchValidators))
			}
		}
		root := checkAgainstSpec(t, pre, reqs)
		if out != nil {
			_, err := fmt.Fprintf(out, "%d %x\n", seed, root)
			require.NoError(t, err)
		}
	}
}
