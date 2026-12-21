// Copyright 2024 Fantom Foundation
// This file is part of Norma System Testing Infrastructure for Sonic.
//
// Norma is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Norma is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Norma. If not, see <http://www.gnu.org/licenses/>.

package parser

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEstimate_SumsStepTimesAndTracksPeaks_WhenTheScenarioIsValid(t *testing.T) {
	scenario, err := ParseBytes([]byte(`
Name: estimate
DisableEndChecks: true
InitialNetworkRules:
  Epochs:
    MaxEpochDuration: 20s
Scenario:
  - startNode: val
    type: validator
    instances: 3
  - waitFor: 30s
  - waitForEpoch
  - stopNode: val-0
  - startNode: obs
  - waitForBlocks: 10
  - stopSonic: obs
  - checkDb: obs
`))
	require.NoError(t, err)

	got, err := scenario.Estimate()
	require.NoError(t, err)

	want := stepTimes["startNode"] + 30*time.Second + 20*time.Second +
		stepTimes["stopNode"] + stepTimes["startNode"] + 10*blockTime + 2*defaultStepTime
	require.Equal(t, want, got.Duration)
	require.Equal(t, 3, got.PeakNodes)
	require.Equal(t, 0, got.PeakApps)
	require.Equal(t, []string{"checkDb", "stopSonic", "waitForBlocks"}, got.Uncalibrated)
}

func TestEstimate_CountsTheHostsNodesTakePlacedOnePerMachine_WhenNodesComeAndGo(t *testing.T) {
	tests := map[string]struct {
		steps         string
		want, wantRPC int
	}{
		"instances take a host each": {
			steps: "  - startNode: val\n    type: validator\n    instances: 3\n",
			want:  3,
		},
		"nodes that are not validators are counted apart": {
			steps: "  - startNode: val\n    type: validator\n    instances: 2\n" +
				"  - startNode: rpc\n    type: rpc\n    instances: 2\n  - startNode: obs\n",
			want: 5, wantRPC: 3,
		},
		"a node started again keeps its host": {
			steps: "  - startNode: val\n    type: validator\n  - startNode: obs\n" +
				"  - stopNode: obs\n  - startNode: obs\n",
			want: 2, wantRPC: 1,
		},
		"a restarted client stays in its container": {
			steps: "  - startNode: val\n    type: validator\n  - startNode: obs\n" +
				"  - stopSonic: obs\n  - startNode: obs\n",
			want: 2, wantRPC: 1,
		},
		"nodes continuing from one data volume share its host": {
			steps: "  - startNode: val\n    type: validator\n  - startNode: a\n    dataVolume: v\n" +
				"  - stopNode: a\n  - startNode: b\n    dataVolume: v\n",
			want: 2, wantRPC: 1,
		},
		"a node started again on a new data volume keeps its host": {
			steps: "  - startNode: val\n    type: validator\n  - startNode: obs\n" +
				"  - stopNode: obs\n  - startNode: obs\n    dataVolume: v\n",
			want: 2, wantRPC: 1,
		},
		"a node whose host another node took gets a new one": {
			steps: "  - startNode: val\n    type: validator\n  - startNode: a\n    dataVolume: v\n" +
				"  - stopNode: a\n  - startNode: b\n    dataVolume: v\n  - startNode: a\n",
			want: 3, wantRPC: 2,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario, err := ParseBytes([]byte("Name: n\nDescription: d\nDisableEndChecks: true\nScenario:\n" + test.steps))
			require.NoError(t, err)

			got, err := scenario.Estimate()

			require.NoError(t, err)
			require.Equal(t, test.want, got.Hosts)
			require.Equal(t, test.wantRPC, got.RPCHosts)
		})
	}
}

func TestEstimate_WaitsForEpochsOfTheNewDuration_WhenUpdateRulesChangesIt(t *testing.T) {
	update := "  - updateRules:\n      Epochs:\n        MaxEpochDuration: 60s\n"
	tests := map[string]struct {
		steps string
		want  time.Duration
	}{
		"the epoch running at the update ends after the old duration": {
			steps: update + "  - waitForEpoch\n  - waitForEpoch\n",
			want:  stepTimes["startNode"] + defaultStepTime + 20*time.Second + 60*time.Second,
		},
		"a new validator ends the old duration with the seal activating it": {
			steps: update + "  - startNode: new\n    type: validator\n  - waitForEpoch\n",
			want:  stepTimes["startNode"] + defaultStepTime + stepTimes["startNode"] + 60*time.Second,
		},
		"a validator rejoining leaves the old duration running": {
			steps: "  - stopNode: val\n" + update + "  - startNode: val\n    type: validator\n  - waitForEpoch\n",
			want: stepTimes["startNode"] + stepTimes["stopNode"] + defaultStepTime + stepTimes["startNode"] +
				20*time.Second,
		},
		"a node expected to fail is activated only at the next seal": {
			steps: update + "  - startNode: new\n    type: validator\n    failing: true\n  - waitForEpoch\n",
			want:  stepTimes["startNode"] + defaultStepTime + stepTimes["startNode"] + 20*time.Second,
		},
		"an advanced epoch ends the old duration": {
			steps: update + "  - advanceEpoch\n  - waitForEpoch\n",
			want:  stepTimes["startNode"] + defaultStepTime + stepTimes["advanceEpoch"] + 60*time.Second,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario, err := ParseBytes([]byte("Name: n\nDescription: d\nDisableEndChecks: true\n" +
				"InitialNetworkRules:\n  Epochs:\n    MaxEpochDuration: 20s\n" +
				"Scenario:\n  - startNode: val\n    type: validator\n" + test.steps))
			require.NoError(t, err)

			got, err := scenario.Estimate()

			require.NoError(t, err)
			require.Equal(t, test.want, got.Duration)
		})
	}
}

func TestEstimate_Fails_WhenTheNetworkWouldRefuseToPlaceANode(t *testing.T) {
	tests := map[string]struct {
		steps, wantErr string
	}{
		"a data volume on the machine of a running node": {
			steps: "  - startNode: a\n    dataVolume: v\n  - stopNode: a\n  - startNode: a\n" +
				"  - startNode: c\n    dataVolume: v\n",
			wantErr: "on the machine node",
		},
		"a validator on a machine reserved for other nodes": {
			steps: "  - startNode: obs\n    dataVolume: v\n  - stopNode: obs\n" +
				"  - startNode: val\n    type: validator\n    dataVolume: v\n",
			wantErr: "reserve for that kind",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario, err := ParseBytes([]byte("Name: n\nDescription: d\nDisableEndChecks: true\n" +
				"Scenario:\n  - startNode: v0\n    type: validator\n" + test.steps))
			require.NoError(t, err)

			_, err = scenario.Estimate()

			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestEstimate_WaitsForEachObservationWindow_WhenAChecksStepObservesTheNetwork(t *testing.T) {
	tests := map[string]struct {
		checks string
		want   time.Duration
	}{
		"the default window":     {checks: "      - blocksProduced\n", want: 10 * time.Second},
		"a window in samples":    {checks: "      - blocksHalted:\n          tolerance: 30\n", want: 30 * time.Second},
		"a window as a duration": {checks: "      - blocksProduced:\n          duration: 20m\n", want: 20 * time.Minute},
		"windows one after another": {
			checks: "      - blocksProduced:\n          duration: 1m\n      - blocksHalted\n",
			want:   time.Minute + 10*time.Second,
		},
		"a check that observes nothing": {checks: "      - blockHashes\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario, err := ParseBytes([]byte("Name: n\nDescription: d\nDisableEndChecks: true\n" +
				"Scenario:\n  - startNode: val\n    type: validator\n  - checks:\n" + test.checks))
			require.NoError(t, err)

			got, err := scenario.Estimate()

			require.NoError(t, err)
			require.Equal(t, stepTimes["startNode"]+stepTimes["checks"]+test.want, got.Duration)
		})
	}
}

// The hosts these scenarios took when run with `norma run --hosts`.
func TestEstimate_CountsTheHostsRealRunsTook_WhenGivenRepositoryScenarios(t *testing.T) {
	tests := map[string]int{
		"../../scenarios/examples/validators_are_really_validators.yml":                   4,
		"../../scenarios/release_testing/features/genesis/genesis_self_compatibility.yml": 3,
		"../../scenarios/examples/rejoin_upgraded_with_data_volume.yml":                   4,
	}
	for path, want := range tests {
		t.Run(path, func(t *testing.T) {
			scenario, err := ParseFile(path)
			require.NoError(t, err)

			got, err := scenario.Estimate()

			require.NoError(t, err)
			require.Equal(t, want, got.Hosts)
		})
	}
}
