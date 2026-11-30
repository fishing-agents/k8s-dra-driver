/*
 * Copyright 2026 The HAMi Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	checkpointapi "github.com/Project-HAMi/k8s-dra-driver/internal/api/checkpoint"
)

// fixtureCheckpointState is the content of testdata/legacy-checkpoint.json,
// which was written by the kubelet checkpointmanager-based code.
func fixtureCheckpointState() *CheckpointState {
	dev := func(req, name string) *kubeletplugin.Device {
		return &kubeletplugin.Device{Requests: []string{req}, PoolName: "node-a", DeviceName: name, CDIDeviceIDs: []string{"k8s.gpu.nvidia.com/device=" + name}}
	}
	return &CheckpointState{
		NodeBootID: "boot-id-1",
		PreparedClaims: PreparedClaimsByUID{
			"claim-uid-1": {
				CheckpointState: ClaimCheckpointStatePrepareCompleted,
				Name:            "claim-1",
				Namespace:       "default",
				Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{Request: "gpu", Driver: DriverName, Pool: "node-a", Device: "gpu-0"}},
				}}},
				PreparedDevices: PreparedDevices{
					{Devices: PreparedDeviceList{
						{HAMiGpu: &PreparedHAMiGpu{Info: &HAMiGpuInfo{GpuInfo{UUID: "GPU-bbbb"}}, Device: dev("hami", "hami-gpu-1")}},
						{Gpu: &PreparedGpu{Info: &GpuInfo{UUID: "GPU-aaaa"}, Device: dev("gpu", "gpu-0")}},
					}},
					{Devices: PreparedDeviceList{
						{Mig: &PreparedMigDevice{Concrete: &MigLiveTuple{ParentMinor: 1, GIID: 2, CIID: 0, MigUUID: "MIG-cccc", ParentUUID: "GPU-dddd"}, Device: dev("mig", "gpu-1-mig-1g10gb-2")}},
						{Vfio: &PreparedVfioDevice{Info: &VfioDeviceInfo{UUID: "GPU-eeee"}, Device: dev("vfio", "gpu-3-vfio")}},
					}, ConfigState: DeviceConfigState{MpsControlDaemonID: "mps-claim-uid-1"}},
				},
			},
			"claim-uid-2": {
				CheckpointState: ClaimCheckpointStatePrepareStarted,
				Name:            "claim-2",
				Namespace:       "team-a",
			},
		},
	}
}

// fixtureCheckpointStateV1 is the content of testdata/legacy-checkpoint-v1.json:
// the oldest format, which only holds completed claims without names.
func fixtureCheckpointStateV1() *CheckpointState {
	state := fixtureCheckpointState()
	claim := state.PreparedClaims["claim-uid-1"]
	claim.Name, claim.Namespace = "", ""
	return &CheckpointState{PreparedClaims: PreparedClaimsByUID{"claim-uid-1": claim}}
}

func TestReadWriteCheckpointRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), DriverPluginCheckpointFileBasename)
	decoder, encoder := checkpointSerializer()

	checkpoint, err := readCheckpoint(path, decoder)
	require.NoError(t, err)
	assert.Equal(t, new(checkpointapi.Checkpoint), checkpoint)
	assert.Equal(t, newCheckpointState(), checkpointStateFromAPI(checkpoint))

	want := fixtureCheckpointState()
	require.NoError(t, writeCheckpoint(path, encoder, checkpointStateToAPI(want)))
	checkpoint, err = readCheckpoint(path, decoder)
	require.NoError(t, err)
	assert.Equal(t, want, checkpointStateFromAPI(checkpoint))

	require.NoError(t, writeCheckpoint(path, encoder, checkpointStateToAPI(newCheckpointState())))
	checkpoint, err = readCheckpoint(path, decoder)
	require.NoError(t, err)
	assert.Equal(t, newCheckpointState(), checkpointStateFromAPI(checkpoint))
}

func TestReadCheckpointCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), DriverPluginCheckpointFileBasename)
	require.NoError(t, os.WriteFile(path, []byte(`{"apiVersion":"checkpoint.internal.nvidia.project-hami.io/v1","kind":"Checkpoint","preparedClaims":`), 0o600))
	decoder, _ := checkpointSerializer()
	_, err := readCheckpoint(path, decoder)
	assert.Error(t, err)
}

func TestMigrateLegacyCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		want    *CheckpointState
	}{
		{"testdata/legacy-checkpoint.json", fixtureCheckpointState()},
		{"testdata/legacy-checkpoint-v1.json", fixtureCheckpointStateV1()},
	} {
		t.Run(filepath.Base(tc.fixture), func(t *testing.T) {
			legacy, err := os.ReadFile(tc.fixture)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), DriverPluginCheckpointFileBasename)
			require.NoError(t, os.WriteFile(path, legacy, 0o600))
			decoder, encoder := checkpointSerializer()

			require.NoError(t, migrateLegacyCheckpoint(path, encoder))
			migrated, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(migrated), `"apiVersion": "checkpoint.internal.nvidia.project-hami.io/v1"`)
			assert.Contains(t, string(migrated), `"kind": "Checkpoint"`)
			assert.NotContains(t, string(migrated), `"checksum"`)
			checkpoint, err := readCheckpoint(path, decoder)
			require.NoError(t, err)
			assert.Equal(t, tc.want, checkpointStateFromAPI(checkpoint))

			// Second run: the file is in the new format and is left untouched.
			require.NoError(t, migrateLegacyCheckpoint(path, encoder))
			again, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, migrated, again)
			checkpoint, err = readCheckpoint(path, decoder)
			require.NoError(t, err)
			assert.Equal(t, tc.want, checkpointStateFromAPI(checkpoint))
		})
	}
}

func TestMigrateLegacyCheckpointBadChecksum(t *testing.T) {
	legacy, err := os.ReadFile("testdata/legacy-checkpoint.json")
	require.NoError(t, err)
	// Tamper with the V2 section only; the V1 checksum still matches.
	tampered := []byte(strings.Replace(string(legacy), `"nodeBootID":"boot-id-1"`, `"nodeBootID":"boot-id-2"`, 1))
	require.NotEqual(t, legacy, tampered)
	path := filepath.Join(t.TempDir(), DriverPluginCheckpointFileBasename)
	require.NoError(t, os.WriteFile(path, tampered, 0o600))
	_, encoder := checkpointSerializer()

	assert.Error(t, migrateLegacyCheckpoint(path, encoder))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, tampered, after, "a corrupt legacy checkpoint must not be overwritten")
}

func TestMigrateLegacyCheckpointMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), DriverPluginCheckpointFileBasename)
	_, encoder := checkpointSerializer()
	require.NoError(t, migrateLegacyCheckpoint(path, encoder))
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err))
}
