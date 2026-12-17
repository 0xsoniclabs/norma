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

// Package dindtest gives tests machines of their own to run nodes on: Docker
// daemons in Docker containers, reached at the container's IP as a remote
// host is reached at its own.
package dindtest

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

const image = "docker:29-dind"

// StartHost starts a Docker daemon in a privileged container, removed when
// the test ends, and returns the IP it is reached at and its endpoint. The
// container carries norma's label, so `norma purge` removes it if the test
// is killed.
func StartHost(t testing.TB) (ip, endpoint string) {
	t.Helper()
	id := docker(t, "run", "-d", "--rm", "--privileged", "--label", "norma=true",
		"-e", "DOCKER_TLS_CERTDIR=", image, "--host=tcp://0.0.0.0:2375")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", id).Run() })
	ip = docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", id)
	endpoint = "tcp://" + ip + ":2375"

	deadline := time.Now().Add(time.Minute)
	for exec.Command("docker", "-H", endpoint, "version").Run() != nil {
		if time.Now().After(deadline) {
			t.Fatalf("the docker daemon in container %s does not answer at %s", id, endpoint)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return ip, endpoint
}

func docker(t testing.TB, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		var stderr []byte
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = exitErr.Stderr
		}
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, stderr)
	}
	return strings.TrimSpace(string(out))
}
