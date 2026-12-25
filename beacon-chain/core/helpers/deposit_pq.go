package helpers

import (
	"bytes"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/state/stateutil"
	fieldparams "github.com/OffchainLabs/prysm/v7/config/fieldparams"
	"github.com/OffchainLabs/prysm/v7/crypto/hash"
)

const (
	legacyXMSSPubkeyDomain = 0x00
	legacyVRFRootDomain    = 0x01
	legacyDepositDomain    = 0x02
)

// Spec: the derived public key of process_legacy_deposits, returned in the padded form the state holds
func LegacyDepositPubkey(pubkey, withdrawalCredentials []byte) [fieldparams.BLSPubkeyLength]byte {
	derived := legacyDigest(append(append(bytes.Clone(pubkey), withdrawalCredentials...), legacyDepositDomain))
	return stateutil.PadXMSSPubkey(derived[:])
}

// Spec: compute_legacy_xmss_pubkey
func LegacyXMSSPubkey(pubkey []byte) [fieldparams.VRFNodeLength]byte {
	return legacyDigest(append(bytes.Clone(pubkey), legacyXMSSPubkeyDomain))
}

// Spec: compute_legacy_vrf_root
func LegacyVRFRoot(pubkey []byte) [fieldparams.VRFNodeLength]byte {
	return legacyDigest(append(bytes.Clone(pubkey), legacyVRFRootDomain))
}

func legacyDigest(data []byte) [fieldparams.VRFNodeLength]byte {
	var out [fieldparams.VRFNodeLength]byte
	digest := hash.Keccak256(data)
	copy(out[:], digest[:])
	return out
}
