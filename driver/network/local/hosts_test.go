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

package local

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/0xsoniclabs/norma/driver"
	"github.com/0xsoniclabs/norma/driver/docker"
	"github.com/0xsoniclabs/norma/driver/docker/dindtest"
	"github.com/0xsoniclabs/norma/driver/node"
	"github.com/stretchr/testify/require"
)

func TestLocalNetwork_Place_GivesEachNodeAHostOfItsOwn_WhenHostsAreConfigured(t *testing.T) {
	// A placement with remove set removes the node instead of placing it.
	type placement struct {
		label, volume string
		remove        bool
		wantIP        string
		wantErr       string
	}
	tests := map[string][]placement{
		"nodes take the hosts in order": {
			{label: "a", wantIP: "10.0.0.1"},
			{label: "b", wantIP: "10.0.0.2"},
		},
		"a node keeps its host when it starts again": {
			{label: "a", wantIP: "10.0.0.1"},
			{label: "b", wantIP: "10.0.0.2"},
			{label: "a", remove: true},
			{label: "a", wantIP: "10.0.0.1"},
		},
		"a data volume brings a later node to its host": {
			{label: "a", volume: "v", wantIP: "10.0.0.1"},
			{label: "b", wantIP: "10.0.0.2"},
			{label: "a", remove: true},
			{label: "c", volume: "v", wantIP: "10.0.0.1"},
		},
		"a node keeps its host when it starts again on a new data volume": {
			{label: "a", wantIP: "10.0.0.1"},
			{label: "b", wantIP: "10.0.0.2"},
			{label: "a", remove: true},
			{label: "a", volume: "v", wantIP: "10.0.0.1"},
		},
		"a node without a free host is refused": {
			{label: "a", wantIP: "10.0.0.1"},
			{label: "b", wantIP: "10.0.0.2"},
			{label: "c", wantIP: "10.0.0.3"},
			{label: "d", wantErr: "node d needs a host, but all 3 are taken"},
		},
		"a node is refused its data volume while another node runs on its host": {
			{label: "a", volume: "v", wantIP: "10.0.0.1"},
			{label: "c", volume: "v", wantErr: "node c needs data volume v on host 10.0.0.1, where node a runs"},
		},
		"a node that already runs is refused and keeps its host": {
			{label: "a", volume: "v", wantIP: "10.0.0.1"},
			{label: "a", wantErr: "node a already runs on host 10.0.0.1"},
			{label: "c", volume: "v", wantErr: "where node a runs"},
		},
		"a node frees its host by the label it is removed by": {
			{label: "rpc_1", volume: "v", wantIP: "10.0.0.1"},
			{label: "rpc-1", remove: true},
			{label: "c", volume: "v", wantIP: "10.0.0.1"},
		},
		"a node takes a free host when another node runs on its earlier one": {
			{label: "a", volume: "v", wantIP: "10.0.0.1"},
			{label: "a", remove: true},
			{label: "b", volume: "v", wantIP: "10.0.0.1"},
			{label: "a", wantIP: "10.0.0.2"},
		},
	}
	for name, placements := range tests {
		t.Run(name, func(t *testing.T) {
			net := newPlacementTestNetwork("10.0.0.1", "10.0.0.2", "10.0.0.3")
			for _, p := range placements {
				if p.remove {
					net.release(p.label)
					continue
				}
				config := &node.OperaNodeConfig{Label: p.label}
				if p.volume != "" {
					config.DataVolume = &p.volume
				}

				client, err := net.place(config)

				if p.wantErr != "" {
					require.ErrorContains(t, err, p.wantErr)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, p.wantIP, config.HostIP)
				require.Same(t, net.hostAt(p.wantIP).client, client)
			}
		})
	}
}

func TestLocalNetwork_Place_TakesAHostReservedForTheKindOfNode_WhenHostsAreReserved(t *testing.T) {
	// A placement with remove set removes the node instead of placing it.
	type placement struct {
		label, volume string
		validator     bool
		remove        bool
		wantIP        string
		wantErr       string
	}
	// reservations holds the Validator field of each host, nil for a host
	// either kind of node may use.
	type fixture struct {
		reservations []*bool
		placements   []placement
	}
	reserved := []*bool{new(true), new(false), new(true)}
	tests := map[string]fixture{
		"each kind takes its own hosts in order": {
			reservations: reserved,
			placements: []placement{
				{label: "rpc", wantIP: "10.0.0.2"},
				{label: "val-0", validator: true, wantIP: "10.0.0.1"},
				{label: "val-1", validator: true, wantIP: "10.0.0.3"},
			},
		},
		"a kind without a free host is refused": {
			reservations: reserved,
			placements: []placement{
				{label: "rpc-0", wantIP: "10.0.0.2"},
				{label: "rpc-1", wantErr: "node rpc-1 needs a host, but all 3 are taken"},
			},
		},
		"a validator is refused the data of a node on a host it may not use": {
			reservations: reserved,
			placements: []placement{
				{label: "rpc", volume: "v", wantIP: "10.0.0.2"},
				{label: "rpc", remove: true},
				{label: "val", volume: "v", validator: true, wantErr: "node val has its data on host"},
			},
		},
		"a node takes a host reserved for its kind before an unreserved one": {
			reservations: []*bool{nil, new(true), nil},
			placements: []placement{
				{label: "val", validator: true, wantIP: "10.0.0.2"},
				{label: "rpc", wantIP: "10.0.0.1"},
				{label: "val-1", validator: true, wantIP: "10.0.0.3"},
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			net := newPlacementTestNetwork("10.0.0.1", "10.0.0.2", "10.0.0.3")
			for i, reservation := range test.reservations {
				net.hosts[i].Validator = reservation
			}
			for _, p := range test.placements {
				if p.remove {
					net.release(p.label)
					continue
				}
				config := &node.OperaNodeConfig{Label: p.label}
				if p.volume != "" {
					config.DataVolume = &p.volume
				}
				if p.validator {
					config.ValidatorId = new(1)
				}

				_, err := net.place(config)

				if p.wantErr != "" {
					require.ErrorContains(t, err, p.wantErr)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, p.wantIP, config.HostIP)
			}
		})
	}
}

func TestCheckHosts_RefusesAMachineListedTwice_WhenHostsShareAnIPOrEndpoint(t *testing.T) {
	a := driver.Host{Name: "a", IP: "10.0.0.1", Docker: "tcp://10.0.0.1:2375"}
	b := driver.Host{Name: "b", IP: "10.0.0.2", Docker: "tcp://10.0.0.2:2375"}
	tests := map[string]struct {
		hosts   []driver.Host
		wantErr string
	}{
		"each machine once": {
			hosts: []driver.Host{a, b},
		},
		"the same ip": {
			hosts:   []driver.Host{a, {Name: "b", IP: a.IP, Docker: b.Docker}},
			wantErr: "hosts a and b have the same ip 10.0.0.1",
		},
		"the same docker endpoint": {
			hosts:   []driver.Host{a, {Name: "b", IP: b.IP, Docker: a.Docker}},
			wantErr: "hosts a and b have the same docker endpoint tcp://10.0.0.1:2375",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := checkHosts(test.hosts)

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLocalNetwork_Place_UsesTheLocalDaemon_WhenNoHostsAreConfigured(t *testing.T) {
	local := &docker.Client{}
	net := newPlacementTestNetwork()
	net.docker = local
	volume := "v"
	config := &node.OperaNodeConfig{Label: "a", DataVolume: &volume}

	client, err := net.place(config)

	require.NoError(t, err)
	require.Same(t, local, client)
	require.Empty(t, config.HostIP)
	require.Same(t, local, net.volumes[volume])
}

func TestLocalNetwork_RunsEachNodeOnAHostOfItsOwn_WhenHostsAreConfigured(t *testing.T) {
	var hosts []driver.Host
	for i := range 3 {
		ip, endpoint := dindtest.StartHost(t)
		hosts = append(hosts, driver.Host{Name: fmt.Sprintf("host-%d", i), IP: ip, Docker: endpoint})
	}
	net, err := NewLocalLegacyNetwork(t.Context(), &driver.NetworkConfig{
		Validators: driver.NewDefaultTestValidators(t.Name(), 2),
		OutputDir:  t.TempDir(),
		Hosts:      hosts,
	})
	require.NoError(t, err)
	shutDown := false
	t.Cleanup(func() {
		if !shutDown {
			_ = net.Shutdown()
		}
	})
	dataVolume := "data"
	_, err = net.CreateNode(t.Context(), &driver.NodeConfig{
		Name:       t.Name() + "-rpc",
		DataVolume: &dataVolume,
		Image:      driver.DefaultClientDockerImageName,
	})
	require.NoError(t, err)

	for _, h := range hosts {
		containers := dockerAt(t, h.Docker, "ps", "-q", "--filter", "label=norma=true")
		require.Len(t, strings.Fields(containers), 1, "host %s should run one node", h.Name)
	}
	nodes := net.GetActiveNodes()
	require.Len(t, nodes, 3)
	for _, node := range nodes {
		client, err := node.DialRpc(t.Context())
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			height, err := client.BlockNumber(t.Context())
			return err == nil && height >= 3
		}, time.Minute, time.Second, "node %s produces or receives no blocks", node.GetLabel())
		client.Close()
	}
	volume := net.id + "_" + dataVolume
	require.Contains(t, dockerAt(t, hosts[2].Docker, "volume", "ls", "-q"), volume)

	shutDown = true
	require.NoError(t, net.Shutdown())

	require.NotContains(t, dockerAt(t, hosts[2].Docker, "volume", "ls", "-q"), volume)
}

func newPlacementTestNetwork(ips ...string) *LocalNetwork {
	net := &LocalNetwork{
		placement: map[string]*host{},
		occupant:  map[*host]string{},
		volumes:   map[string]*docker.Client{},
	}
	for _, ip := range ips {
		net.hosts = append(net.hosts, &host{Host: driver.Host{Name: ip, IP: ip}, client: &docker.Client{}})
	}
	return net
}

func (n *LocalNetwork) hostAt(ip string) *host {
	for _, h := range n.hosts {
		if h.IP == ip {
			return h
		}
	}
	return nil
}

func dockerAt(t *testing.T, endpoint string, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", append([]string{"-H", endpoint}, args...)...).Output()
	require.NoError(t, err)
	return string(out)
}
