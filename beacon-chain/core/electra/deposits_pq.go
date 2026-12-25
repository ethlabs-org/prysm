package electra

import (
	"encoding/binary"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	"github.com/OffchainLabs/prysm/v7/encoding/bytesutil"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/time/slots"
	"github.com/pkg/errors"
)

// Spec: get_validator_from_deposit
func validatorFromDepositPQ(pubkey, withdrawalCredentials []byte, amount uint64) (*ethpb.Validator, uint64) {
	cfg := params.BeaconConfig()
	creds := bytesutil.ToBytes32(withdrawalCredentials)
	sweepThreshold := uint64(binary.LittleEndian.Uint16(creds[1:3])) * cfg.EffectiveBalanceIncrement
	if sweepThreshold < cfg.MinActivationBalance || sweepThreshold > cfg.MaxEffectiveBalanceIzar {
		sweepThreshold = cfg.MaxEffectiveBalanceIzar
	}
	address := stateutil.ExecutionAddressCredentials(creds[12:])
	return &ethpb.Validator{
		PublicKey:                  pubkey,
		WithdrawalCredentials:      address[:],
		EffectiveBalance:           min(amount-amount%cfg.EffectiveBalanceIncrement, sweepThreshold),
		ActivationEligibilityEpoch: cfg.FarFutureEpoch,
		ActivationEpoch:            cfg.FarFutureEpoch,
		ExitEpoch:                  cfg.FarFutureEpoch,
		WithdrawableEpoch:          cfg.FarFutureEpoch,
	}, sweepThreshold
}

// Every pending deposit is from a late registration of an unused public key, so it creates a validator.
func applyPendingDepositPQ(st state.BeaconState, deposit *ethpb.PendingDeposit) error {
	pubkey, vrfRoot := bytesutil.ToBytes48(deposit.PublicKey), [fieldparams.VRFNodeLength]byte(deposit.Signature)
	return AddValidatorToRegistryPQ(st, pubkey, vrfRoot, deposit.WithdrawalCredentials, deposit.Amount, params.BeaconConfig().FarFutureEpoch)
}

// Spec: add_validator_to_registry
func AddValidatorToRegistryPQ(
	st state.BeaconState, pubkey [fieldparams.BLSPubkeyLength]byte, vrfRoot [fieldparams.VRFNodeLength]byte,
	withdrawalCredentials []byte, amount uint64, exitEpoch primitives.Epoch,
) error {
	val, maxEffectiveBalance := validatorFromDepositPQ(pubkey[:], withdrawalCredentials, amount)
	if exitEpoch != params.BeaconConfig().FarFutureEpoch {
		val.ExitEpoch = exitEpoch
		val.WithdrawableEpoch = exitEpoch + params.BeaconConfig().MinValidatorWithdrawabilityDelay
	}
	if err := st.AppendValidatorPQ(val, vrfRoot, maxEffectiveBalance); err != nil {
		return err
	}
	if err := st.AppendBalance(amount); err != nil {
		return err
	}
	if err := st.AppendInactivityScore(0); err != nil {
		return err
	}
	if err := st.AppendPreviousParticipationBits(0); err != nil {
		return err
	}
	return st.AppendCurrentParticipationBits(0)
}

// Spec: process_pending_deposits
func processPendingDepositsPQ(st state.BeaconState) error {
	finalizedSlot, err := slots.EpochStart(st.FinalizedCheckpoint().Epoch)
	if err != nil {
		return errors.Wrap(err, "could not get finalized slot")
	}
	deposits, err := st.PendingDeposits()
	if err != nil {
		return err
	}
	processed := 0
	for _, deposit := range deposits[:min(uint64(len(deposits)), params.BeaconConfig().MaxPendingDepositsPerEpochPQ)] {
		if deposit.Slot > finalizedSlot {
			break
		}
		if err := applyPendingDepositPQ(st, deposit); err != nil {
			return errors.Wrap(err, "could not apply pending deposit")
		}
		processed++
	}
	if processed == 0 {
		return nil
	}
	return st.SetPendingDeposits(deposits[processed:])
}
