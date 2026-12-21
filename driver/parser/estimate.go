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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/0xsoniclabs/norma/driver/steps"
	"github.com/0xsoniclabs/norma/driver/steps/network"
	"github.com/0xsoniclabs/norma/driver/steps/nodelifetime"
	"github.com/0xsoniclabs/norma/driver/steps/wait"
	"github.com/0xsoniclabs/sonic/inter"
)

// stepTimes is the typical wall time of a step, including the wait for block
// production after it, taken from the `duration=` that runs log for every
// step. It is the calibration knob of Estimate.
var stepTimes = map[string]time.Duration{
	"startNode":    8 * time.Second,
	"runApp":       14 * time.Second,
	"advanceEpoch": 15 * time.Second,
	"checks":       5 * time.Second,
	"stopNode":     5 * time.Second,
	"stopApp":      time.Second,
}

const (
	// defaultStepTime is assumed for steps stepTimes has no data on.
	defaultStepTime = 30 * time.Second
	// blockTime is assumed for waitForBlocks; it depends on the load.
	blockTime = time.Second
)

// Estimate is what a scenario is expected to take to run.
type Estimate struct {
	Duration  time.Duration
	PeakNodes int
	PeakApps  int
	// Hosts is the number of machines the scenario needs when every node
	// runs on one of its own: one per node, but nodes continuing from the
	// same data volume share the volume's machine.
	Hosts int
	// RPCHosts is how many of the Hosts run nodes that are not validators.
	RPCHosts int
	// Uncalibrated lists the steps whose time is a guess rather than measured.
	Uncalibrated []string
}

// Estimate walks the steps over a model of the network, as DryRun does, and
// sums their expected durations. It needs no network.
func (s *Scenario) Estimate() (Estimate, error) {
	var res Estimate
	epoch := time.Duration(inter.Timestamp(*s.InitialRules.Epochs.MaxEpochDuration))
	// A new epoch duration takes effect once the current epoch ends.
	var nextEpoch *time.Duration
	endEpoch := func() {
		if nextEpoch != nil {
			epoch, nextEpoch = *nextEpoch, nil
		}
	}
	model := steps.NewModel()
	hosts := newHostModel()
	for i, step := range s.Steps {
		before := maps.Clone(model.Nodes)
		if err := step.UpdateModel(model); err != nil {
			return Estimate{}, fmt.Errorf("step %d (%s): %w", i+1, strings.TrimSpace(step.Name()+" "+steps.TargetOf(step)), err)
		}
		res.PeakNodes = max(res.PeakNodes, len(model.Nodes))
		res.PeakApps = max(res.PeakApps, len(model.Apps))
		for label := range before {
			if _, running := model.Nodes[label]; !running {
				hosts.remove(label)
			}
		}
		for _, label := range slices.Sorted(maps.Keys(model.Nodes)) {
			if _, existed := before[label]; !existed {
				hosts.place(label, dataVolumeOf(step), model.Nodes[label].Validator)
			}
		}

		switch step := step.(type) {
		case *wait.WaitFor:
			res.Duration += step.Duration
		case *wait.WaitForEpoch:
			res.Duration += epoch
			endEpoch()
		case *wait.WaitForBlocks:
			res.Duration += time.Duration(step.Blocks) * blockTime
			res.Uncalibrated = append(res.Uncalibrated, step.Name())
		default:
			if update, ok := step.(*network.UpdateRules); ok && update.Rules.Epochs != nil &&
				update.Rules.Epochs.MaxEpochDuration != nil {
				nextEpoch = new(time.Duration(inter.Timestamp(*update.Rules.Epochs.MaxEpochDuration)))
			}
			if _, ok := step.(*network.AdvanceEpoch); ok {
				endEpoch()
			}
			d, ok := stepTimes[step.Name()]
			if !ok {
				d = defaultStepTime
				res.Uncalibrated = append(res.Uncalibrated, step.Name())
			}
			res.Duration += d
		}
	}
	slices.Sort(res.Uncalibrated)
	res.Uncalibrated = slices.Compact(res.Uncalibrated)
	res.Hosts = len(hosts.validator)
	for _, validator := range hosts.validator {
		if !validator {
			res.RPCHosts++
		}
	}
	return res, nil
}

// dataVolumeOf returns the data volume the nodes a step starts continue
// from, if any.
func dataVolumeOf(step steps.Step) string {
	if start, ok := step.(*nodelifetime.StartNode); ok {
		return start.DataVolume
	}
	return ""
}

// hostModel places nodes on machines by the rules the network places them
// with when it runs on hosts: a node goes to the machine of its data volume,
// else back to the machine it ran on unless another node runs there now,
// else to a new machine.
type hostModel struct {
	// hostOf is the machine each "label <name>" and "volume <name>" took.
	hostOf map[string]int
	// occupant is the label of the node running on each machine.
	occupant map[int]string
	// validator tells, for each machine, whether its first node was a
	// validator, which reserves it for validators.
	validator []bool
}

func newHostModel() *hostModel {
	return &hostModel{hostOf: map[string]int{}, occupant: map[int]string{}}
}

func (m *hostModel) place(label, volume string, validator bool) {
	h, ok := -1, false
	if volume != "" {
		h, ok = m.hostOf["volume "+volume]
	}
	if !ok {
		h, ok = m.hostOf["label "+label]
		if occupant, busy := m.occupant[h]; ok && busy && occupant != label {
			ok = false
		}
	}
	if !ok {
		h = len(m.validator)
		m.validator = append(m.validator, validator)
	}
	m.hostOf["label "+label] = h
	if volume != "" {
		m.hostOf["volume "+volume] = h
	}
	m.occupant[h] = label
}

func (m *hostModel) remove(label string) {
	for h, occupant := range m.occupant {
		if occupant == label {
			delete(m.occupant, h)
		}
	}
}
