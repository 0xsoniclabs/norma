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

package cloud

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0xsoniclabs/norma/driver/parser"
	"github.com/stretchr/testify/require"
)

func TestNewPlan_SizesAndPricesOneVMPerNode_WhenGivenAnEstimate(t *testing.T) {
	tests := map[string]struct {
		hosts, rpcHosts                        int
		duration                               time.Duration
		nodeMachine, rpcMachine, driverMachine string
		timeout                                time.Duration
		wantNode, wantRPC, wantDriver          string
		wantTimeout                            time.Duration
	}{
		"a small scenario gets the defaults and the minimum timeout": {
			hosts:       1,
			duration:    2 * time.Minute,
			wantNode:    "n2-standard-2",
			wantRPC:     "n2-standard-2",
			wantDriver:  "n2-standard-4",
			wantTimeout: minTimeout,
		},
		"many nodes get a larger driver and twice the duration": {
			hosts:       40,
			duration:    20 * time.Minute,
			wantNode:    "n2-standard-2",
			wantRPC:     "n2-standard-2",
			wantDriver:  "n2-standard-8",
			wantTimeout: 40 * time.Minute,
		},
		"the given machines and timeout are kept": {
			hosts:         3,
			duration:      time.Minute,
			nodeMachine:   "n2-standard-4",
			driverMachine: "n2-standard-32",
			timeout:       15 * time.Minute,
			wantNode:      "n2-standard-4",
			wantRPC:       "n2-standard-4",
			wantDriver:    "n2-standard-32",
			wantTimeout:   15 * time.Minute,
		},
		"the nodes that are not validators get their own machine": {
			hosts:       43,
			rpcHosts:    3,
			duration:    4 * time.Minute,
			rpcMachine:  "n2-standard-4",
			wantNode:    "n2-standard-2",
			wantRPC:     "n2-standard-4",
			wantDriver:  "n2-standard-8",
			wantTimeout: minTimeout,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			est := parser.Estimate{Duration: test.duration, Hosts: test.hosts, RPCHosts: test.rpcHosts}

			plan, err := NewPlan(est, test.nodeMachine, test.rpcMachine, test.driverMachine, test.timeout)

			require.NoError(t, err)
			require.Equal(t, test.hosts, plan.Hosts)
			require.Equal(t, test.rpcHosts, plan.RPCHosts)
			require.Equal(t, test.wantNode, plan.NodeMachine.Name)
			require.Equal(t, test.wantRPC, plan.RPCMachine.Name)
			require.Equal(t, test.wantDriver, plan.DriverMachine.Name)
			require.Equal(t, test.wantTimeout, plan.Timeout)
			require.Equal(t, test.wantTimeout+ttlMargin, plan.TTL)
			validators := test.hosts - test.rpcHosts
			require.Equal(t, plan.DriverMachine.VCPUs+validators*plan.NodeMachine.VCPUs+
				test.rpcHosts*plan.RPCMachine.VCPUs, plan.VCPUs())
			require.Equal(t, localSSDGB*(plan.DriverMachine.LocalSSDs()+validators*plan.NodeMachine.LocalSSDs()+
				test.rpcHosts*plan.RPCMachine.LocalSSDs()), plan.LocalSSDGB())
			hourly := plan.WorstCaseCost / plan.TTL.Hours()
			require.Greater(t, hourly, plan.DriverMachine.Hourly+float64(validators)*plan.NodeMachine.Hourly+
				float64(test.rpcHosts)*plan.RPCMachine.Hourly)
			require.Greater(t, plan.WorstCaseCost, plan.ExpectedCost)
		})
	}
}

func TestNewPlan_Fails_WhenItCannotBePriced(t *testing.T) {
	tests := map[string]struct {
		hosts       int
		nodeMachine string
		timeout     time.Duration
		wantErr     string
	}{
		"a scenario without nodes":       {hosts: 0, wantErr: "the scenario starts no nodes"},
		"a machine type without a price": {hosts: 1, nodeMachine: "e2-micro", wantErr: `no price known for machine type "e2-micro"`},
		"a negative timeout":             {hosts: 1, timeout: -5 * time.Minute, wantErr: "the timeout must be positive, got -5m0s"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := NewPlan(parser.Estimate{Hosts: test.hosts}, test.nodeMachine, "", "", test.timeout)
			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestNewPlan_ExpectsNoMoreThanTheWorstCase_WhenTheTimeoutCutsTheRunShort(t *testing.T) {
	plan, err := NewPlan(parser.Estimate{Hosts: 2, Duration: time.Hour}, "", "", "", time.Minute)
	require.NoError(t, err)

	require.LessOrEqual(t, plan.ExpectedCost, plan.WorstCaseCost)
	require.InDelta(t, plan.WorstCaseCost*(setupTime+time.Minute).Hours()/plan.TTL.Hours(), plan.ExpectedCost, 1e-9)
}

func TestNewPlan_GivesEachScenarioItsOwnTimeout_WhenPricingSeveralScenarios(t *testing.T) {
	est := parser.Estimate{Hosts: 2, Duration: 16 * time.Minute,
		Scenarios: []time.Duration{8 * time.Minute, 8 * time.Minute}}

	plan, err := NewPlan(est, "", "", "", 10*time.Minute)
	require.NoError(t, err)

	require.Equal(t, 20*time.Minute+ttlMargin, plan.TTL)
	require.InDelta(t, plan.WorstCaseCost*(setupTime+16*time.Minute).Hours()/plan.TTL.Hours(), plan.ExpectedCost, 1e-9)
}

func TestEstimateFiles_CountsTheHostsOfTheLargestScenario_WhateverTheirOrder(t *testing.T) {
	fourValidators := writeScenario(t, "  - startNode: val\n    type: validator\n    instances: 4\n")
	validatorAndRPC := writeScenario(t, "  - startNode: val\n    type: validator\n  - startNode: rpc\n    type: rpc\n")
	tests := map[string][]string{
		"four validators first": {fourValidators, validatorAndRPC},
		"four validators last":  {validatorAndRPC, fourValidators},
	}
	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := EstimateFiles(files)

			require.NoError(t, err)
			require.Equal(t, 5, got.Hosts)
			require.Equal(t, 1, got.RPCHosts)
		})
	}
}

func TestEstimateFiles_RefusesAScenario_WhenTheRunnerWouldRefuseIt(t *testing.T) {
	invalid := writeScenario(t, "  - startNode: val\n    type: validator\n  - waitFor: -1h\n")

	_, err := EstimateFiles([]string{invalid})

	require.ErrorContains(t, err, "waitFor requires a positive duration")
}

// writeScenario writes a scenario of the given steps and returns its path.
func writeScenario(t *testing.T, steps string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.yml")
	content := "Name: n\nDescription: d\nDisableEndChecks: true\nScenario:\n" + steps
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestLocalSSDs_IsTheFewestGCPAllows_ForEachSizeOfMachine(t *testing.T) {
	tests := map[string]int{
		"n2-standard-2":   1,
		"n2-standard-8":   1,
		"n2-standard-16":  2,
		"n2-standard-32":  4,
		"n2-standard-48":  8,
		"n2-standard-80":  8,
		"n2-standard-128": 16,
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			machine, err := lookupMachine(name)
			require.NoError(t, err)

			require.Equal(t, want, machine.LocalSSDs())
		})
	}
}

func TestNewPlan_PricesTheLocalSSDsTheMachinesNeed_WhenTheDriverIsLarge(t *testing.T) {
	plan, err := NewPlan(parser.Estimate{Hosts: 49}, "", "", "", time.Hour)
	require.NoError(t, err)
	require.Equal(t, "n2-standard-16", plan.DriverMachine.Name)

	require.Equal(t, (49+2)*localSSDGB, plan.LocalSSDGB())
	disks := (50*bootDiskGB*bootDiskGBMonth + float64(plan.LocalSSDGB())*localSSDGBMonth) / hoursPerMonth
	hourly := plan.DriverMachine.Hourly + 49*plan.NodeMachine.Hourly + disks
	require.InDelta(t, plan.TTL.Hours()*hourly, plan.WorstCaseCost, 1e-9)
}
