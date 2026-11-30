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

// Deprecated: legacy kubelet checkpointmanager format, remove in HAMi 2.13.
//
// Parts of this file are adapted from k8s.io/kubernetes
// pkg/kubelet/checkpointmanager/checksum (Copyright The Kubernetes Authors,
// Apache-2.0).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"time"

	"github.com/NVIDIA/k8s-dra-driver-gpu/pkg/flock"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/dump"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
)

// legacyCheckpoint is the checksum-wrapped JSON written through the kubelet
// checkpointmanager. Field order and tags must stay as they were: the
// checksums are computed over the re-marshalled structs. Checksum covers the
// checkpoint without V2; V2 carries its own checksum.
type legacyCheckpoint struct {
	Checksum uint64              `json:"checksum"`
	V1       *legacyCheckpointV1 `json:"v1,omitempty"`
	V2       *legacyCheckpointV2 `json:"v2,omitempty"`
}

type legacyCheckpointV1 struct {
	PreparedClaims map[string]legacyPreparedClaimV1 `json:"preparedClaims,omitempty"`
}

type legacyPreparedClaimV1 struct {
	Status          resourceapi.ResourceClaimStatus `json:"status,omitempty"`
	PreparedDevices []*legacyPreparedDeviceGroup    `json:"preparedDevices,omitempty"`
}

type legacyCheckpointV2 struct {
	Checksum       uint64                           `json:"checksum"`
	PreparedClaims map[string]legacyPreparedClaimV2 `json:"preparedClaims,omitempty"`
	NodeBootID     string                           `json:"nodeBootID,omitempty"`
}

type legacyPreparedClaimV2 struct {
	CheckpointState string                          `json:"checkpointState"`
	Status          resourceapi.ResourceClaimStatus `json:"status,omitempty"`
	PreparedDevices []*legacyPreparedDeviceGroup    `json:"preparedDevices,omitempty"`
	Name            string                          `json:"name,omitempty"`
	Namespace       string                          `json:"namespace,omitempty"`
}

type legacyPreparedDeviceGroup struct {
	Devices     []legacyPreparedDevice  `json:"devices"`
	ConfigState legacyDeviceConfigState `json:"configState"`
}

type legacyDeviceConfigState struct {
	MpsControlDaemonID string `json:"mpsControlDaemonID"`
}

type legacyPreparedDevice struct {
	HAMiGpu *legacyPreparedUUIDDevice `json:"hami-gpu"`
	Gpu     *legacyPreparedUUIDDevice `json:"gpu"`
	Mig     *legacyPreparedMigDevice  `json:"mig"`
	Vfio    *legacyPreparedUUIDDevice `json:"vfio,omitempty"`
}

type legacyPreparedUUIDDevice struct {
	Info   *legacyUUIDInfo       `json:"info"`
	Device *kubeletplugin.Device `json:"device"`
}

type legacyUUIDInfo struct {
	UUID string `json:"uuid"`
}

type legacyPreparedMigDevice struct {
	Concrete *legacyMigLiveTuple   `json:"concrete"`
	Device   *kubeletplugin.Device `json:"device"`
}

type legacyMigLiveTuple struct {
	ParentMinor int    `json:"parentMinor"`
	GIID        int    `json:"giId"`
	CIID        int    `json:"ciId"`
	MigUUID     string `json:"migUUID"`
	ParentUUID  string `json:"parentUUID"`
}

func (s *DeviceState) migrateLegacyCheckpoint(ctx context.Context) error {
	release, err := s.cplock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	return migrateLegacyCheckpoint(s.checkpointPath, s.checkpointEncoder)
}

// migrateLegacyCheckpoint rewrites a checkpoint at path that is still in the
// legacy format in the current format. Missing files and files in the current
// format are left alone. A legacy file with a bad checksum is an error and is
// not modified.
func migrateLegacyCheckpoint(path string, encoder runtime.Encoder) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var probe struct {
		APIVersion string           `json:"apiVersion"`
		Checksum   *json.RawMessage `json:"checksum"`
	}
	if err := json.Unmarshal(data, &probe); err != nil || probe.APIVersion != "" || probe.Checksum == nil {
		return nil
	}

	state, err := readLegacyCheckpoint(data)
	if err != nil {
		return fmt.Errorf("read legacy checkpoint %s: %w", path, err)
	}
	klog.Warningf("Checkpoint %s uses the legacy kubelet checkpointmanager format, which is deprecated; support will be removed in HAMi 2.13. Migrating it to the versioned checkpoint format.", path)
	return writeCheckpoint(path, encoder, checkpointStateToAPI(state))
}

func readLegacyCheckpoint(data []byte) (*CheckpointState, error) {
	var cp legacyCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, err
	}

	v1 := legacyCheckpoint{V1: cp.V1}
	out, err := json.Marshal(v1)
	if err != nil {
		return nil, err
	}
	if actual := legacyChecksum(out); actual != cp.Checksum {
		return nil, fmt.Errorf("checkpoint is corrupted: checksum %d, expected %d", actual, cp.Checksum)
	}
	if cp.V2 != nil {
		v2 := *cp.V2
		v2.Checksum = 0
		out, err := json.Marshal(v2)
		if err != nil {
			return nil, err
		}
		if actual := legacyChecksum(out); actual != cp.V2.Checksum {
			return nil, fmt.Errorf("checkpoint v2 is corrupted: checksum %d, expected %d", actual, cp.V2.Checksum)
		}
	}

	state := newCheckpointState()
	switch {
	case cp.V2 != nil:
		state.NodeBootID = cp.V2.NodeBootID
		for uid, c := range cp.V2.PreparedClaims {
			state.PreparedClaims[uid] = PreparedClaim{
				CheckpointState: ClaimCheckpointState(c.CheckpointState),
				Status:          c.Status,
				PreparedDevices: legacyPreparedDevices(c.PreparedDevices),
				Name:            c.Name,
				Namespace:       c.Namespace,
			}
		}
	case cp.V1 != nil:
		for uid, c := range cp.V1.PreparedClaims {
			state.PreparedClaims[uid] = PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareCompleted,
				Status:          c.Status,
				PreparedDevices: legacyPreparedDevices(c.PreparedDevices),
			}
		}
	}
	return state, nil
}

func legacyPreparedDevices(groups []*legacyPreparedDeviceGroup) PreparedDevices {
	var devices PreparedDevices
	for _, g := range groups {
		if g == nil {
			continue
		}
		group := &PreparedDeviceGroup{ConfigState: DeviceConfigState{MpsControlDaemonID: g.ConfigState.MpsControlDaemonID}}
		for _, d := range g.Devices {
			var pd PreparedDevice
			switch {
			case d.HAMiGpu != nil:
				pd.HAMiGpu = &PreparedHAMiGpu{Device: d.HAMiGpu.Device}
				if d.HAMiGpu.Info != nil {
					pd.HAMiGpu.Info = &HAMiGpuInfo{GpuInfo{UUID: d.HAMiGpu.Info.UUID}}
				}
			case d.Gpu != nil:
				pd.Gpu = &PreparedGpu{Device: d.Gpu.Device}
				if d.Gpu.Info != nil {
					pd.Gpu.Info = &GpuInfo{UUID: d.Gpu.Info.UUID}
				}
			case d.Mig != nil:
				pd.Mig = &PreparedMigDevice{Device: d.Mig.Device}
				if c := d.Mig.Concrete; c != nil {
					pd.Mig.Concrete = &MigLiveTuple{ParentMinor: c.ParentMinor, GIID: c.GIID, CIID: c.CIID, MigUUID: c.MigUUID, ParentUUID: c.ParentUUID}
				}
			case d.Vfio != nil:
				pd.Vfio = &PreparedVfioDevice{Device: d.Vfio.Device}
				if d.Vfio.Info != nil {
					pd.Vfio.Info = &VfioDeviceInfo{UUID: d.Vfio.Info.UUID}
				}
			}
			group.Devices = append(group.Devices, pd)
		}
		devices = append(devices, group)
	}
	return devices
}

// legacyChecksum matches checkpointmanager/checksum.New: FNV-32a over the
// spew dump (hashutil.DeepHashObject) of the marshalled checkpoint.
func legacyChecksum(data []byte) uint64 {
	hash := fnv.New32a()
	_, _ = fmt.Fprintf(hash, "%v", dump.ForHash(data)) // hash.Hash.Write never fails
	return uint64(hash.Sum32())
}
