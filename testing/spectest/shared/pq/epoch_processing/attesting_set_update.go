package epoch_processing

import (
	"path"
	"testing"

	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/pq"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/core/time"
	"github.com/OffchainLabs/prysm/v7/beacon-chain/state"
	"github.com/OffchainLabs/prysm/v7/config/params"
	"github.com/OffchainLabs/prysm/v7/runtime/version"
	"github.com/OffchainLabs/prysm/v7/testing/require"
	"github.com/OffchainLabs/prysm/v7/testing/spectest/utils"
)

func RunAttestingSetUpdateTests(t *testing.T, config string) {
	require.NoError(t, utils.SetConfig(t, config))
	testFolders, testsFolderPath := utils.TestFolders(t, config, version.String(version.PQ), "epoch_processing/attesting_set_update/pyspec_tests")
	for _, folder := range testFolders {
		t.Run(folder.Name(), func(t *testing.T) {
			folderPath := path.Join(testsFolderPath, folder.Name())
			RunEpochOperationTest(t, folderPath, processAttestingSetUpdate)
		})
	}
}

func processAttestingSetUpdate(_ *testing.T, st state.BeaconState) (state.BeaconState, error) {
	epoch := time.CurrentEpoch(st) + params.BeaconConfig().MinSeedLookahead + 1
	indices, err := pq.AttestingCandidates(st, epoch)
	if err != nil {
		return nil, err
	}
	return st, pq.ProcessAttestingSetUpdate(st, indices)
}
