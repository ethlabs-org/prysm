package gloas_test

import (
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/gloas"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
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
