package gloas

import (
	"bytes"
	"encoding/binary"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/helpers"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/encoding/bytesutil"
	enginev1 "github.com/OffchainLabs/prysm/v7/proto/engine/v1"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/time/slots"
	"github.com/pkg/errors"
)

// Spec: process_validator_pq_registration_request, with one pass over the deposit queue for all requests
func processValidatorPQRegistrationRequests(st state.BeaconState, requests []*enginev1.ValidatorPQRegistrationRequest) error {
	if len(requests) == 0 {
		return nil
	}
	queued := make(map[[fieldparams.BLSPubkeyLength]byte]bool, len(requests))
	for _, request := range requests {
		if request == nil || len(request.PqData) != fieldparams.ValidatorPQDataLength || len(request.SweepThreshold) != fieldparams.SweepThresholdLength {
			return errors.New("invalid validator pq registration request")
		}
		queued[stateutil.PadXMSSPubkey(request.PqData[:fieldparams.XMSSPubkeyLength])] = false
	}
	if err := st.ForEachPendingDeposit(func(deposit *ethpb.PendingDeposit) error {
		key := bytesutil.ToBytes48(deposit.PublicKey)
		if _, ok := queued[key]; ok {
			queued[key] = true
		}
		return nil
	}); err != nil {
		return errors.Wrap(err, "could not read pending deposits")
	}
	for _, request := range requests {
		key := stateutil.PadXMSSPubkey(request.PqData[:fieldparams.XMSSPubkeyLength])
		if queued[key] {
			continue
		}
		moved, err := moveBalanceToDeposit(st, request, key)
		if err != nil {
			return err
		}
		queued[key] = moved
	}
	return nil
}

// moveBalanceToDeposit returns false for a request that the registry and the balances show to be ignored.
func moveBalanceToDeposit(st state.BeaconState, request *enginev1.ValidatorPQRegistrationRequest, key [fieldparams.BLSPubkeyLength]byte) (bool, error) {
	cfg := params.BeaconConfig()
	// A request is a consolidation if the first 32 bytes of its PQ data are zero.
	if bytesutil.ToBytes32(request.PqData) == cfg.ZeroHash {
		return false, nil
	}
	legacyKey := helpers.LegacyXMSSPubkey(request.ValidatorPubkey)
	index, ok := st.ValidatorIndexByPubkey(stateutil.PadXMSSPubkey(legacyKey[:]))
	if !ok {
		return false, nil
	}
	if _, ok := st.ValidatorIndexByPubkey(key); ok {
		return false, nil
	}
	val, err := st.ValidatorAtIndexReadOnly(index)
	if err != nil {
		return false, errors.Wrap(err, "could not get validator")
	}
	address := val.GetWithdrawalCredentials()[12:]
	if !bytes.Equal(address, request.SourceAddress) {
		return false, nil
	}
	if val.Slashed() {
		return false, nil
	}
	if slots.ToEpoch(st.Slot()) >= val.WithdrawableEpoch() {
		return false, nil
	}
	balance, err := st.BalanceAtIndex(index)
	if err != nil {
		return false, errors.Wrap(err, "could not get balance")
	}
	if balance < cfg.MinActivationBalance {
		return false, nil
	}
	// Verify the sweep cannot withdraw effective balance.
	if uint64(binary.LittleEndian.Uint16(request.SweepThreshold))*cfg.EffectiveBalanceIncrement < val.EffectiveBalance() {
		return false, nil
	}

	if err := st.UpdateBalancesAtIndex(index, 0); err != nil {
		return false, errors.Wrap(err, "could not move balance")
	}
	credentials := make([]byte, fieldparams.RootLength)
	credentials[0] = cfg.CompoundingWithdrawalPrefixByte
	copy(credentials[1:], request.SweepThreshold)
	copy(credentials[12:], address)
	signature := make([]byte, fieldparams.BLSSignatureLength)
	copy(signature, request.PqData[fieldparams.XMSSPubkeyLength:])
	return true, errors.Wrap(st.AppendPendingDeposit(&ethpb.PendingDeposit{
		PublicKey:             key[:],
		WithdrawalCredentials: credentials,
		Amount:                balance,
		Signature:             signature,
		Slot:                  st.Slot(),
	}), "could not append pending deposit")
}
