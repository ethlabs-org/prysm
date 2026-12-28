package pqpool

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/OffchainLabs/go-bitfield"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/altair"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/blocks"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/helpers"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/consensus-types/primitives"
	orbittel "github.com/OffchainLabs/prysm/v7/monitoring/telemetry/orbit"
	ethpb "github.com/OffchainLabs/prysm/v7/proto/prysm/v1alpha1"
	"github.com/OffchainLabs/prysm/v7/time/slots"
	"github.com/sirupsen/logrus"
)

type group struct {
	data          *ethpb.AttestationData
	participation []byte
	flags         map[uint8]bool
	root          [32]byte
	set           *ethpb.AttestingSet
	votes         []vote
	signatures    map[primitives.CommitteeIndex]map[primitives.ValidatorIndex][]byte
	eligibleCore  uint64
	eligibleOrbit uint64
	cut           bool
}

type vote struct {
	index     primitives.ValidatorIndex
	committee primitives.CommitteeIndex
	value     uint64
	orbit     bool
}

// The state is the parent state advanced to the proposal slot.
func Pack(ctx context.Context, st state.ReadOnlyBeaconState, singles []*ethpb.SingleAttestationPQ) ([]ethpb.Att, error) {
	start := time.Now()
	cfg := params.BeaconConfig()
	slot := st.Slot()
	currentEpoch := slots.ToEpoch(slot)
	previousEpoch := currentEpoch
	if currentEpoch > 0 {
		previousEpoch = currentEpoch - 1
	}
	currentParticipation, err := st.CurrentEpochParticipation()
	if err != nil {
		return nil, err
	}
	previousParticipation, err := st.PreviousEpochParticipation()
	if err != nil {
		return nil, err
	}

	source, target, head := helpers.FlagWeights(st.Version())
	weights := [3]uint64{}
	weights[cfg.TimelySourceFlagIndex], weights[cfg.TimelyTargetFlagIndex], weights[cfg.TimelyHeadFlagIndex] = source, target, head
	sets := make(map[primitives.Epoch]*ethpb.AttestingSet)
	groups := make(map[[32]byte]*group)
	for _, single := range singles {
		data := single.Data
		if data.Slot+cfg.MinAttestationInclusionDelayPQ > slot {
			continue
		}
		var participation []byte
		switch data.Target.Epoch {
		case currentEpoch:
			participation = currentParticipation
		case previousEpoch:
			participation = previousParticipation
		default:
			continue
		}
		root, err := data.HashTreeRoot()
		if err != nil {
			return nil, err
		}
		g, ok := groups[root]
		if !ok {
			g = &group{data: data, participation: participation, signatures: make(map[primitives.CommitteeIndex]map[primitives.ValidatorIndex][]byte)}
			groups[root] = g
			g.root = root
			// A vote with a source the block import rejects yields an error here and its group stays without flags.
			g.flags, _ = altair.AttestationParticipationFlagIndices(st, data, slot-data.Slot, st.LatestBlockHeader().Slot)
		}
		index := single.AttesterIndex
		weight := g.newWeight(index, weights)
		if weight == 0 {
			continue
		}
		if sets[data.Target.Epoch] == nil {
			sets[data.Target.Epoch], err = st.AttestingSet(data.Target.Epoch)
			if err != nil {
				return nil, err
			}
		}
		g.set = sets[data.Target.Epoch]
		// Pool.Save keeps one vote per validator per target epoch. Rank in
		// balance increments, avoiding a registry scan for the common reward
		// factor. Fixed point preserves fractional orbit multipliers.
		balance, err := st.EffectiveBalanceAtIndex(index)
		if err != nil {
			return nil, err
		}
		_, orbit := slices.BinarySearch(g.set.Orbit, index)
		value := balance / cfg.EffectiveBalanceIncrement * 1024
		if orbit {
			value = value * g.set.OrbitCandidateCount / uint64(len(g.set.Orbit))
		}
		value *= weight
		if value == 0 {
			continue
		}
		g.votes = append(g.votes, vote{index, single.CommitteeId, value, orbit})
		if g.signatures[single.CommitteeId] == nil {
			g.signatures[single.CommitteeId] = make(map[primitives.ValidatorIndex][]byte)
		}
		g.signatures[single.CommitteeId][single.AttesterIndex] = single.Signature
	}

	ordered := make([]*group, 0, len(groups))
	for _, g := range groups {
		if len(g.votes) > 0 {
			slices.SortFunc(g.votes, func(a, b vote) int {
				return cmp.Or(cmp.Compare(b.value, a.value), cmp.Compare(a.index, b.index))
			})
			ordered = append(ordered, g)
		}
	}

	budget := cfg.MaxAttestationSignaturesPerBlock
	orbitBudget := cfg.MaxOrbitAttestationSignaturesPerBlock
	var atts []ethpb.Att
	var counts orbittel.PackCounts
	for len(ordered) > 0 {
		if uint64(len(atts)) >= cfg.MaxAttestationsPQ || budget == 0 {
			counts.Examined = true
			break
		}
		// Compare reward per signature. When data are scarce, charge each
		// group at least one place's share of the remaining signatures.
		places := cfg.MaxAttestationsPQ - uint64(len(atts))
		var available uint64
		for _, g := range ordered {
			available += uint64(len(g.votes))
		}
		minCost := uint64(1)
		if available <= budget {
			minCost = budget
		} else if uint64(len(ordered)) > places {
			minCost = (budget + places - 1) / places
		}
		best := 0
		var highest uint64
		bestCost := uint64(1)
		for i, candidate := range ordered {
			value, count := candidate.score(budget, orbitBudget, false)
			cost := max(count, minCost)
			if cmp.Or(cmp.Compare(value*bestCost, highest*cost), cmp.Compare(value, highest), slices.Compare(ordered[best].root[:], candidate.root[:])) > 0 {
				best = i
				highest = value
				bestCost = cost
			}
		}
		if highest == 0 {
			counts.Examined = true
			break
		}
		g := ordered[best]
		ordered = slices.Delete(ordered, best, best+1)
		g.score(budget, orbitBudget, true)
		att, orbitVotes, err := g.attestation(ctx, st, budget, orbitBudget)
		if err != nil {
			return nil, err
		}
		counts.Examined = counts.Examined || g.cut
		if att == nil {
			counts.EligibleCore += g.eligibleCore
			counts.EligibleOrbit += g.eligibleOrbit
			continue
		}
		if err := blocks.VerifyAttestationNoVerifySignature(ctx, st, att); err != nil {
			log.WithError(err).WithField("slot", g.data.Slot).Debug("Skipping attestation that does not fit the block")
			continue
		}
		counts.EligibleCore += g.eligibleCore
		counts.EligibleOrbit += g.eligibleOrbit
		budget -= att.AggregationBits.Count()
		orbitBudget -= orbitVotes
		atts = append(atts, att)
	}

	counts.Selected = cfg.MaxAttestationSignaturesPerBlock - budget
	counts.SelectedOrbit = cfg.MaxOrbitAttestationSignaturesPerBlock - orbitBudget
	orbittel.PackingFrom(ctx).Counted(counts)
	packDuration.Observe(time.Since(start).Seconds())
	log.WithFields(logrus.Fields{
		"slot":         slot,
		"attestations": len(atts),
		"signatures":   cfg.MaxAttestationSignaturesPerBlock - budget,
		"orbit":        cfg.MaxOrbitAttestationSignaturesPerBlock - orbitBudget,
		"pooled":       len(singles),
	}).Info("Packed PQ attestations")
	return atts, nil
}

func (g *group) newWeight(index primitives.ValidatorIndex, weights [3]uint64) uint64 {
	if uint64(index) >= uint64(len(g.participation)) {
		return 0
	}
	var weight uint64
	for f, set := range g.flags {
		if set && g.participation[index]>>f&1 == 0 {
			weight += weights[f]
		}
	}
	return weight
}

func (g *group) score(budget, orbitBudget uint64, trim bool) (uint64, uint64) {
	initial := budget
	var value uint64
	for _, v := range g.votes {
		if budget == 0 || (v.orbit && orbitBudget == 0) {
			if trim {
				delete(g.signatures[v.committee], v.index)
				if v.orbit {
					g.eligibleOrbit++
				} else {
					g.eligibleCore++
				}
				g.cut = true
			}
			continue
		}
		value += v.value
		budget--
		if v.orbit {
			orbitBudget--
		}
	}
	return value, initial - budget
}

// Spec: compute_attestation_groups_for_block caps orbit votes so the rest of a backlog is left to the core.
func (g *group) attestation(ctx context.Context, st state.ReadOnlyBeaconState, budget, orbitBudget uint64) (*ethpb.AttestationPQ, uint64, error) {
	set := g.set
	orbitVotes := uint64(0)
	committeeIndices := make([]primitives.CommitteeIndex, 0, len(g.signatures))
	for ci := range g.signatures {
		committeeIndices = append(committeeIndices, ci)
	}
	slices.Sort(committeeIndices)

	activeCount, err := helpers.ActiveValidatorCount(ctx, st, g.data.Target.Epoch)
	if err != nil {
		return nil, 0, err
	}
	committeeCount := helpers.SlotCommitteeCount(activeCount)

	committeeBits := ethpb.NewCommitteeBitsPQ()
	var positions []uint64
	var voters []primitives.ValidatorIndex
	signatures := make(map[primitives.ValidatorIndex][]byte)
	total := uint64(0)
	for _, ci := range committeeIndices {
		if uint64(len(positions)) == budget {
			g.cut = true
			break
		}
		if uint64(ci) >= committeeCount {
			break
		}
		committee, err := helpers.BeaconCommitteeFromState(ctx, st, g.data.Slot, ci)
		if err != nil {
			continue
		}
		taken := false
		for i, index := range committee {
			if uint64(len(positions)) == budget {
				g.cut = true
				break
			}
			sig, ok := g.signatures[ci][index]
			if !ok {
				continue
			}
			if _, inOrbit := slices.BinarySearch(set.Orbit, index); inOrbit {
				g.eligibleOrbit++
				if orbitVotes == orbitBudget {
					continue
				}
				orbitVotes++
			} else {
				g.eligibleCore++
			}
			positions = append(positions, total+uint64(i))
			voters = append(voters, index)
			signatures[index] = sig
			taken = true
		}
		if taken {
			committeeBits.SetBitAt(uint64(ci), true)
			total += uint64(len(committee))
		}
	}
	if len(positions) == 0 {
		return nil, 0, nil
	}
	bits := bitfield.NewBitlist(total)
	for _, p := range positions {
		bits.SetBitAt(p, true)
	}
	// Spec: signatures follow validator index order.
	slices.Sort(voters)
	sigs := make([][]byte, len(voters))
	for i, index := range voters {
		sigs[i] = signatures[index]
	}
	return &ethpb.AttestationPQ{AggregationBits: bits, Data: g.data, CommitteeBits: committeeBits, Signatures: sigs}, orbitVotes, nil
}
