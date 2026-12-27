package state_native

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/state-native/types"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/runtime/version"
)

// Callers hold the write lock and must not mutate the old slice or its entries, other states may share them.
func (b *BeaconState) replaceSharedField(field types.FieldIndex) {
	b.sharedFieldReferences[field].MinusRef()
	b.sharedFieldReferences[field] = stateutil.NewRef(1)
	b.markFieldAsDirty(field)
}

// ApplyValidatorPQRegistrations inserts or overwrites, in order, the PQ registration of each
// reg.ValidatorIndex. A registration whose target is the validator itself is rejected when another
// validator already registered the same PQ public key. A registration whose target is another
// validator (a consolidation) is rejected when that target has not registered for itself.
// Each registration sees the writes of the ones before it. It goes over the list once and copies
// it at most once, however many registrations there are, and reports which ones were written.
func (b *BeaconState) ApplyValidatorPQRegistrations(regs []*ethpb.ValidatorPQRegistration) ([]bool, error) {
	if b.version < version.Heze {
		return nil, errNotSupported("ApplyValidatorPQRegistrations", b.version)
	}

	for _, reg := range regs {
		if reg == nil {
			return nil, errors.New("nil validator pq registration")
		}

		if len(reg.PqData) != fieldparams.ValidatorPQDataLength {
			return nil, fmt.Errorf("invalid validator pq data length %d", len(reg.PqData))
		}

		if len(reg.SweepThreshold) != fieldparams.SweepThresholdLength {
			return nil, fmt.Errorf("invalid sweep threshold length %d", len(reg.SweepThreshold))
		}
	}

	b.lock.Lock()
	defer b.lock.Unlock()

	// One pass over the list finds what the batch can read: the position of every validator it
	// names, as registrant or as consolidation target, and how many entries hold each key it
	// registers. Validators appear at most once in the list, keys of other validators at most once.
	pos := make(map[primitives.ValidatorIndex]int, 2*len(regs))
	holders := make(map[[fieldparams.PQPubkeyLength]byte]int, len(regs))
	for _, reg := range regs {
		pos[reg.ValidatorIndex] = -1
		if reg.TargetIndex != reg.ValidatorIndex {
			pos[reg.TargetIndex] = -1
		} else {
			holders[pqPubkey(reg)] = 0
		}
	}
	for i, r := range b.validatorPQRegistrations {
		if p, ok := pos[r.ValidatorIndex]; ok && p < 0 {
			pos[r.ValidatorIndex] = i
		}
		if n, ok := holders[pqPubkey(r)]; ok {
			holders[pqPubkey(r)] = n + 1
		}
	}

	written := make([]bool, len(regs))
	list := b.validatorPQRegistrations
	copied := false
	for j, reg := range regs {
		own := pos[reg.ValidatorIndex]
		if reg.TargetIndex != reg.ValidatorIndex {
			t := pos[reg.TargetIndex]
			if t < 0 || list[t].TargetIndex != list[t].ValidatorIndex {
				continue
			}
		} else {
			key := pqPubkey(reg)
			others := holders[key]
			if own >= 0 && pqPubkey(list[own]) == key {
				others--
			}
			if others > 0 {
				continue
			}
		}

		// Other states may share the list and its entries: copy the list once, replace entries.
		if !copied {
			list = slices.Clone(list)
			copied = true
		}
		entry := reg.Copy()
		if own >= 0 {
			if n, ok := holders[pqPubkey(list[own])]; ok {
				holders[pqPubkey(list[own])] = n - 1
			}
			list[own] = entry
		} else {
			pos[reg.ValidatorIndex] = len(list)
			list = append(list, entry)
		}
		if n, ok := holders[pqPubkey(entry)]; ok {
			holders[pqPubkey(entry)] = n + 1
		}
		written[j] = true
	}

	if copied {
		b.validatorPQRegistrations = list
		b.replaceSharedField(types.ValidatorPQRegistrations)
	}
	return written, nil
}

// pqPubkey returns the PQ public key of a registration, the first bytes of its PQ data.
func pqPubkey(r *ethpb.ValidatorPQRegistration) [fieldparams.PQPubkeyLength]byte {
	return [fieldparams.PQPubkeyLength]byte(r.PqData[:fieldparams.PQPubkeyLength])
}

func (b *BeaconState) RemoveValidatorPQRegistration(idx primitives.ValidatorIndex) error {
	if b.version < version.Heze {
		return errNotSupported("RemoveValidatorPQRegistration", b.version)
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	i := slices.IndexFunc(b.validatorPQRegistrations, func(r *ethpb.ValidatorPQRegistration) bool { return r.ValidatorIndex == idx })
	if i < 0 {
		return nil
	}
	// Spec moves the last entry into the gap, the order feeds the state root.
	regs := slices.Clone(b.validatorPQRegistrations)
	last := len(regs) - 1
	regs[i] = regs[last]
	b.validatorPQRegistrations = regs[:last]
	b.replaceSharedField(types.ValidatorPQRegistrations)
	return nil
}

// SetBuilderPQRegistration inserts or overwrites the PQ registration of the builder with the given
// public key, recording slot as the slot of the write. It is rejected when any builder already
// registered the same PQ data. It reports whether the registration was written.
func (b *BeaconState) SetBuilderPQRegistration(pubkey [fieldparams.BLSPubkeyLength]byte, pqData [fieldparams.BuilderPQDataLength]byte, slot primitives.Slot) (bool, error) {
	if b.version < version.Heze {
		return false, errNotSupported("SetBuilderPQRegistration", b.version)
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	own := -1
	for i, r := range b.builderPQRegistrations {
		if bytes.Equal(r.PqData, pqData[:]) {
			return false, nil
		}
		if bytes.Equal(r.BuilderPubkey, pubkey[:]) {
			own = i
		}
	}
	entry := &ethpb.BuilderPQRegistration{BuilderPubkey: pubkey[:], PqData: pqData[:], Slot: slot}
	regs := slices.Clone(b.builderPQRegistrations)
	if own >= 0 {
		regs[own] = entry
	} else {
		regs = append(regs, entry)
	}
	b.builderPQRegistrations = regs
	b.replaceSharedField(types.BuilderPQRegistrations)
	return true, nil
}

func (b *BeaconState) RemoveBuilderPQRegistration(pubkey [fieldparams.BLSPubkeyLength]byte) error {
	if b.version < version.Heze {
		return errNotSupported("RemoveBuilderPQRegistration", b.version)
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	i := slices.IndexFunc(b.builderPQRegistrations, func(r *ethpb.BuilderPQRegistration) bool { return bytes.Equal(r.BuilderPubkey, pubkey[:]) })
	if i < 0 {
		return nil
	}
	// Spec moves the last entry into the gap, the order feeds the state root.
	regs := slices.Clone(b.builderPQRegistrations)
	last := len(regs) - 1
	regs[i] = regs[last]
	b.builderPQRegistrations = regs[:last]
	b.replaceSharedField(types.BuilderPQRegistrations)
	return nil
}

func (b *BeaconState) SetValidatorPQRegistrations(regs []*ethpb.ValidatorPQRegistration) error {
	if b.version < version.Heze {
		return errNotSupported("SetValidatorPQRegistrations", b.version)
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	b.validatorPQRegistrations = regs
	b.replaceSharedField(types.ValidatorPQRegistrations)
	return nil
}

func (b *BeaconState) SetBuilderPQRegistrations(regs []*ethpb.BuilderPQRegistration) error {
	if b.version < version.Heze {
		return errNotSupported("SetBuilderPQRegistrations", b.version)
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	b.builderPQRegistrations = regs
	b.replaceSharedField(types.BuilderPQRegistrations)
	return nil
}
