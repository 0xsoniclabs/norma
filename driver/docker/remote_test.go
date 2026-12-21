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

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xsoniclabs/norma/driver/docker/dindtest"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/require"
)

func TestClient_EnsureImage_CopiesTheLocalImage_WhenTheRemoteDaemonLacksThatBuild(t *testing.T) {
	tests := map[string]struct {
		setup func(t *testing.T, remote *Client, endpoint string)
	}{
		"the tag is missing": {
			setup: func(t *testing.T, _ *Client, endpoint string) {},
		},
		"the tag names an older build": {
			setup: func(t *testing.T, remote *Client, endpoint string) {
				require.NoError(t, remote.copyImageFromLocal(t.Context(), "alpine"))
				require.NoError(t, exec.Command("docker", "-H", endpoint, "run", "--name", "old",
					"alpine", "touch", "/old").Run())
				require.NoError(t, exec.Command("docker", "-H", endpoint, "commit", "old", "alpine").Run())
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, endpoint := dindtest.StartHost(t)
			test.setup(t, newClientAt(t, endpoint), endpoint)
			remote := newClientAt(t, endpoint)

			require.NoError(t, remote.EnsureImage(t.Context(), "alpine"))

			require.Equal(t, imageBuild(t, ""), imageBuild(t, endpoint))
		})
	}
}

func TestSameBuild_TellsBuildsApart_WhateverTheirImageIDs(t *testing.T) {
	build := func(change func(*types.ImageInspect)) types.ImageInspect {
		image := types.ImageInspect{
			ID:      "sha256:classic",
			Created: "2026-12-21T10:00:00Z",
			RootFS:  types.RootFS{Layers: []string{"sha256:a", "sha256:b"}},
			Config:  &container.Config{},
		}
		image.Config.Cmd = []string{"sonicd"}
		change(&image)
		return image
	}
	tests := map[string]struct {
		change func(*types.ImageInspect)
		want   bool
	}{
		"another image store gave it another ID": {
			change: func(i *types.ImageInspect) { i.ID = "sha256:containerd" },
			want:   true,
		},
		"it was built at another time": {
			change: func(i *types.ImageInspect) { i.Created = "2026-12-21T11:00:00Z" },
		},
		"it has other layers": {
			change: func(i *types.ImageInspect) { i.RootFS.Layers = []string{"sha256:a", "sha256:c"} },
		},
		"it runs another command": {
			change: func(i *types.ImageInspect) { i.Config.Cmd = []string{"sh"} },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, sameBuild(build(func(*types.ImageInspect) {}), build(test.change)))
		})
	}
}

func TestClient_Start_ReachesTheContainerAtItsHostsIP_WhenGivenAHostIP(t *testing.T) {
	ip, endpoint := dindtest.StartHost(t)
	remote := newClientAt(t, endpoint)
	require.NoError(t, remote.EnsureImage(t.Context(), "alpine"))
	timeout := time.Second

	cont, err := remote.Start(t.Context(), &ContainerConfig{
		Hostname:        "remote",
		ImageName:       "alpine",
		Entrypoint:      []string{"tail", "-f", "/dev/null"},
		ShutdownTimeout: &timeout,
		HostIP:          ip,
	})

	require.NoError(t, err)
	t.Cleanup(func() { _ = cont.Cleanup(context.Background()) })
	require.Equal(t, ip, cont.IP())
	addresses, err := cont.Exec(t.Context(), []string{"ip", "-4", "-o", "addr"})
	require.NoError(t, err)
	require.Contains(t, addresses, " "+ip+"/", "the container is not on its host's network")
}

func TestClient_WaitReady_ReturnsOnceTheDaemonAnswers_WhenItStartsLate(t *testing.T) {
	tests := map[string]struct {
		failures int64
		wantErr  string
	}{
		"answers at once":         {},
		"answers after two tries": {failures: 2},
		"never answers":           {failures: 1000, wantErr: "does not answer"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := newFakeDaemonClient(t, test.failures)

			err := client.WaitReady(t.Context(), 2*time.Second)

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// newFakeDaemonClient is a client of a daemon that fails its first pings.
func newFakeDaemonClient(t *testing.T, failures int64) *Client {
	t.Helper()
	var pings atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pings.Add(1) <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Api-Version", "1.47")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	client, err := NewClientAt("tcp://" + strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	return client
}

func newClientAt(t *testing.T, endpoint string) *Client {
	t.Helper()
	client, err := NewClientAt(endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// imageID returns the ID of alpine on the daemon at endpoint, or on the
// local one when endpoint is empty.
// imageBuild describes the build of alpine on a daemon as sameBuild compares
// it, which, unlike its ID, is the same whatever image store the daemon uses.
func imageBuild(t *testing.T, endpoint string) string {
	t.Helper()
	args := []string{"image", "inspect", "-f", "{{.Created}} {{json .RootFS.Layers}} {{json .Config}}", "alpine"}
	if endpoint != "" {
		args = append([]string{"-H", endpoint}, args...)
	}
	out, err := exec.Command("docker", args...).Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}
