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
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xsoniclabs/norma/driver/parser"
	"github.com/stretchr/testify/require"
)

func TestRun_DeletesEverything_WhenTheRunEnds(t *testing.T) {
	tests := map[string]struct {
		env           map[string]string
		destroyFails  int
		cancelAfter   time.Duration
		wantErr       string
		wantDestroys  int
		wantCollected bool
	}{
		"the scenario passes": {
			wantDestroys:  1,
			wantCollected: true,
		},
		"the scenario fails": {
			env:           map[string]string{"FAKE_RUN_RC": "3"},
			wantErr:       "the scenario failed on the VM",
			wantDestroys:  1,
			wantCollected: true,
		},
		"the run is interrupted": {
			env:           map[string]string{"FAKE_RUN_SLEEP": "30"},
			cancelAfter:   2 * time.Second,
			wantErr:       "the scenario failed on the VM",
			wantDestroys:  1,
			wantCollected: true,
		},
		"the VM never answers": {
			env:          map[string]string{"FAKE_READY_SLEEP": "30"},
			wantErr:      "the driver VM: not ready after 1s",
			wantDestroys: 1,
		},
		"terraform destroy fails once": {
			destroyFails:  1,
			wantDestroys:  2,
			wantCollected: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, allPermissions())
			for k, v := range test.env {
				t.Setenv(k, v)
			}
			if test.destroyFails > 0 {
				require.NoError(t, os.WriteFile(filepath.Join(fake, "destroy-fails"), []byte{byte('0' + test.destroyFails)}, 0o644))
			}
			ctx := t.Context()
			if test.cancelAfter > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.cancelAfter)
				defer cancel()
			}
			cfg := testConfig(t)
			start := time.Now()

			collected, err := Run(ctx, cfg)

			require.Less(t, time.Since(start), 10*time.Second, "a hanging call held up the run")
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			require.NoFileExists(t, filepath.Join(fake, "exists"), "resources are left")
			calls := fakeCalls(t, fake)
			require.Equal(t, test.wantDestroys, countPrefix(calls, "terraform", " destroy "))
			hosts, err := filepath.Glob(filepath.Join(cfg.Root, "cloud-runs", "*", "hosts.json"))
			require.NoError(t, err)
			require.Len(t, hosts, 1)
			data, err := os.ReadFile(hosts[0])
			require.NoError(t, err)
			require.JSONEq(t, `[{"name": "node-0", "ip": "10.0.0.3", "docker": "tcp://10.0.0.3:2375", "validator": true},
				{"name": "node-1", "ip": "10.0.0.4", "docker": "tcp://10.0.0.4:2375", "validator": false}]`, string(data))
			tfvars, err := os.ReadFile(filepath.Join(filepath.Dir(hosts[0]), "tf", "terraform.tfvars"))
			require.NoError(t, err)
			require.Contains(t, string(tfvars), `node_machine_types  = ["n2-standard-2", "n2-standard-4"]`)
			require.Contains(t, string(tfvars), `node_local_ssds     = [1, 1]`)
			if test.wantCollected {
				require.Len(t, collected, 1)
				require.FileExists(t, filepath.Join(cfg.OutputDir, "norma_data_eval_1_42", "measurements.csv"))
			}
		})
	}
}

func TestTfvars_AttachesTheLocalSSDsEachMachineRequires_WhenMachinesAreLarge(t *testing.T) {
	plan, err := NewPlan(parser.Estimate{Hosts: 3, RPCHosts: 1}, "n2-standard-32", "n2-standard-2",
		"n2-standard-16", time.Hour)
	require.NoError(t, err)
	r := &run{cfg: Config{Project: "p", Zone: "us-central1-a", Plan: plan}, id: "id"}

	got := string(r.tfvars())

	require.Contains(t, got, `driver_machine_type = "n2-standard-16"`)
	require.Contains(t, got, `driver_local_ssds   = 2`)
	require.Contains(t, got, `node_machine_types  = ["n2-standard-32", "n2-standard-32", "n2-standard-2"]`)
	require.Contains(t, got, `node_local_ssds     = [4, 4, 1]`)
}

func TestRun_ReportsLeftovers_WhenDestroyKeepsFailing(t *testing.T) {
	fake := useFakeCloud(t, allPermissions())
	require.NoError(t, os.WriteFile(filepath.Join(fake, "destroy-fails"), []byte("9"), 0o644))

	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "LEFTOVER resources")
	require.ErrorContains(t, err, "instances norma-run-x")
	require.Equal(t, 3, countPrefix(fakeCalls(t, fake), "terraform", " destroy "))
}

func TestRun_CreatesNothing_WhenTheRunIsRefused(t *testing.T) {
	tests := map[string]struct {
		granted   []string
		adcDenied string
		outputDir string
		cost      float64
		cpuLimit  string
		wantErr   string
	}{
		"a permission is missing": {
			granted: allPermissions()[1:],
			wantErr: "missing permissions in project test-project for the account of `gcloud auth login`: " +
				"iap.tunnelInstances.accessViaIAP",
		},
		"Terraform's account lacks a permission the gcloud account has": {
			granted:   allPermissions(),
			adcDenied: "compute.networks.delete",
			wantErr: "missing permissions in project test-project for the account of " +
				"`gcloud auth application-default login`: compute.networks.delete",
		},
		"the results could not be written": {
			granted:   allPermissions(),
			outputDir: "/nonexistent/results",
			wantErr:   "cannot write the results to /nonexistent/results",
		},
		"the worst-case cost is too high": {
			granted: allPermissions(),
			cost:    6,
			wantErr: "the worst-case cost of $6.00 exceeds the maximum of $5.00",
		},
		"the region lacks CPUs for the VMs": {
			granted:  allPermissions(),
			cpuLimit: "6",
			wantErr:  "region us-central1 lacks quota for 2 node VMs: N2_CPUS needs 10, 6 of 6 are free",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, test.granted)
			if test.cpuLimit != "" {
				t.Setenv("FAKE_CPU_LIMIT", test.cpuLimit)
			}
			t.Setenv("FAKE_ADC_DENIED", test.adcDenied)
			cfg := testConfig(t)
			cfg.Plan.WorstCaseCost = test.cost
			if test.outputDir != "" {
				cfg.OutputDir = test.outputDir
			}

			_, err := Run(t.Context(), cfg)

			require.ErrorContains(t, err, test.wantErr)
			for _, call := range fakeCalls(t, fake) {
				require.False(t, strings.HasPrefix(call, "terraform") || strings.HasPrefix(call, "ssh"),
					"unexpected call: %s", call)
			}
			require.NoDirExists(t, filepath.Join(cfg.Root, "cloud-runs"))
		})
	}
}

func TestRun_PassesTheRunFlagsOn_WhenTheyNeedQuoting(t *testing.T) {
	prefix := "ssh cd /opt/norma && sudo ./build/norma run --skip-report-rendering -o /opt/norma/out --timeout 10m0s " +
		"--hosts /opt/norma/hosts.json "
	tests := map[string]struct {
		flags []string
		tty   bool
		want  string
	}{
		"no flags": {
			want: prefix + "/opt/norma/scenario/s.yml",
		},
		"a value with spaces and quotes": {
			flags: []string{"--label", "it's mine"},
			want:  prefix + `--label 'it'\''s mine' /opt/norma/scenario/s.yml`,
		},
		"a terminal": {
			flags: []string{"--tui"},
			tty:   true,
			want:  prefix + "--tui /opt/norma/scenario/s.yml [tty]",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, allPermissions())
			cfg := testConfig(t)
			cfg.RunFlags, cfg.TTY = test.flags, test.tty

			_, err := Run(t.Context(), cfg)

			require.NoError(t, err)
			var runs []string
			for _, call := range fakeCalls(t, fake) {
				if strings.Contains(call, "norma run") {
					runs = append(runs, call)
				}
			}
			require.Equal(t, []string{test.want}, runs)
		})
	}
}

func TestRun_CreatesNothing_WhenNormaDoesNotBuild(t *testing.T) {
	fake := useFakeCloud(t, allPermissions())
	t.Setenv("FAKE_GO_FAILS", "1")

	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "failed to build norma")
	require.ErrorContains(t, err, "does not compile")
	for _, call := range fakeCalls(t, fake) {
		require.True(t, strings.HasPrefix(call, "go build"), "unexpected call: %s", call)
	}
}

func TestRun_BuildsNormaInALinuxContainer_WhenTheCallerIsNotLinuxAmd64(t *testing.T) {
	fake := useFakeCloud(t, allPermissions())
	buildInContainer = true
	cfg := testConfig(t)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Root, "go.mod"), []byte("module m\n\ngo 1.27.0\n"), 0o644))

	_, err := Run(t.Context(), cfg)

	require.NoError(t, err)
	calls := fakeCalls(t, fake)
	require.Equal(t, 1, countPrefix(calls, "docker run", "--platform linux/amd64"))
	require.Equal(t, 1, countPrefix(calls, "docker run", " golang:1.27-trixie go build "))
	require.Zero(t, countPrefix(calls, "go build", ""), "norma is built natively")
}

func TestRun_RemovesTheBuildContainer_WhenTheRunIsCancelledDuringTheBuild(t *testing.T) {
	fake := useFakeCloud(t, allPermissions())
	buildInContainer = true
	t.Setenv("FAKE_BUILD_SLEEP", "30")
	cfg := testConfig(t)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Root, "go.mod"), []byte("module m\n\ngo 1.27.0\n"), 0o644))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	start := time.Now()
	_, err := Run(ctx, cfg)

	require.Error(t, err)
	require.Less(t, time.Since(start), 20*time.Second, "Run waited for the build")
	calls := fakeCalls(t, fake)
	require.Equal(t, 1, countPrefix(calls, "docker run", "--name norma-run-"))
	require.Equal(t, 1, countPrefix(calls, "docker rm -f norma-run-", "-build"))
	require.Zero(t, countPrefix(calls, "terraform", ""), "VMs were created after the build was cancelled")
}

func TestRun_CollectsAbsolutePathsWithTheLatestRunLast_WhenALabelRanTwice(t *testing.T) {
	useFakeCloud(t, allPermissions())
	t.Setenv("FAKE_TWO_RUNS", "1")
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("results", 0o755))
	cfg := testConfig(t)
	cfg.OutputDir = "results"

	collected, err := Run(t.Context(), cfg)

	require.NoError(t, err)
	abs, err := filepath.Abs("results")
	require.NoError(t, err)
	require.Equal(t, []string{
		filepath.Join(abs, "norma_data_eval_2_07"),
		filepath.Join(abs, "norma_data_eval_1_42"),
	}, collected)
}

func TestRun_DeletesTheVMs_WhenCollectingTheResultsHangs(t *testing.T) {
	fake := useFakeCloud(t, allPermissions())
	t.Setenv("FAKE_COLLECT_SLEEP", "30")
	old := collectTimeout
	collectTimeout = time.Second
	t.Cleanup(func() { collectTimeout = old })

	start := time.Now()
	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "failed to collect the results")
	require.Less(t, time.Since(start), 20*time.Second)
	require.Equal(t, 1, countPrefix(fakeCalls(t, fake), "terraform", " destroy "))
	require.NoFileExists(t, filepath.Join(fake, "exists"))
}

func TestPipe_Returns_WhenTheReceiverExitsEarly(t *testing.T) {
	from := exec.Command("yes")
	to := exec.Command("sh", "-c", "exit 3")
	done := make(chan error, 1)

	go func() { done <- pipe(from, to) }()

	select {
	case err := <-done:
		require.ErrorContains(t, err, "exit status 3")
	case <-time.After(10 * time.Second):
		t.Fatal("pipe blocked on a sender nobody reads")
	}
}

// testConfig is a run of one scenario from a minimal Norma tree.
func testConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	scenario := filepath.Join(t.TempDir(), "s.yml")
	require.NoError(t, os.WriteFile(scenario, []byte("Name: s\n"), 0o644))
	return Config{
		Project: "test-project",
		Zone:    "us-central1-a",
		Plan: Plan{
			Hosts:         2,
			RPCHosts:      1,
			NodeMachine:   Machine{Name: "n2-standard-2", VCPUs: 2},
			RPCMachine:    Machine{Name: "n2-standard-4", VCPUs: 4},
			DriverMachine: Machine{Name: "n2-standard-4", VCPUs: 4},
			Timeout:       10 * time.Minute,
			TTL:           40 * time.Minute,
			WorstCaseCost: 0.2,
		},
		MaxCost:   5,
		Scenario:  scenario,
		OutputDir: t.TempDir(),
		Root:      root,
	}
}

// useFakeCloud puts fake terraform, gcloud and go first on PATH, serves the
// permission check with granted, and returns the directory the fakes record
// their calls in.
func useFakeCloud(t *testing.T, granted []string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "terraform"), []byte(fakeTerraform), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gcloud"), []byte(fakeGcloud), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte(fakeGo), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0o755))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", t.TempDir())

	// Grants the permissions, except FAKE_ADC_DENIED to the Application
	// Default Credentials, and quotas with room for everything unless
	// FAKE_CPU_LIMIT lowers the N2 CPUs of the region.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/iam/") {
			permissions := granted
			if r.Header.Get("Authorization") == "Bearer adc-token" {
				permissions = slices.DeleteFunc(slices.Clone(granted), func(p string) bool {
					return p == os.Getenv("FAKE_ADC_DENIED")
				})
			}
			_ = json.NewEncoder(w).Encode(map[string][]string{"permissions": permissions})
			return
		}
		cpus, err := strconv.ParseFloat(cmp.Or(os.Getenv("FAKE_CPU_LIMIT"), "1000"), 64)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(map[string]any{"quotas": []map[string]any{
			{"metric": "CPUS", "limit": 0, "usage": 0},
			{"metric": "N2_CPUS", "limit": cpus, "usage": 0},
			{"metric": "LOCAL_SSD_TOTAL_GB", "limit": 100000, "usage": 0},
		}})
	}))
	t.Cleanup(server.Close)
	oldIAM, oldRegion, oldTimeout, oldInterval := iamURL, regionURL, readyTimeout, pollInterval
	oldContainer := buildInContainer
	iamURL, regionURL = server.URL+"/iam/%s", server.URL+"/regions/%s/%s"
	readyTimeout, pollInterval = time.Second, 10*time.Millisecond
	buildInContainer = false
	t.Cleanup(func() {
		iamURL, regionURL, readyTimeout, pollInterval = oldIAM, oldRegion, oldTimeout, oldInterval
		buildInContainer = oldContainer
	})
	return dir
}

func fakeCalls(t *testing.T, dir string) []string {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(calls)), "\n")
}

func countPrefix(calls []string, prefix, contains string) int {
	n := 0
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) && strings.Contains(call, contains) {
			n++
		}
	}
	return n
}

// fakeTerraform records its calls; apply creates the resources, which a
// destroy removes unless "destroy-fails" says how many destroys still fail,
// and the output lists two node IPs.
const fakeTerraform = `#!/bin/sh
echo "terraform $*" >> "$FAKE_DIR/calls"
case " $* " in
  *" apply "*) touch "$FAKE_DIR/exists" ;;
  *" output "*) echo '["10.0.0.3","10.0.0.4"]' ;;
  *" destroy "*)
    n=$(cat "$FAKE_DIR/destroy-fails" 2>/dev/null || echo 0)
    if [ "$n" -gt 0 ]; then echo $((n - 1)) > "$FAKE_DIR/destroy-fails"; echo "destroy failed"; exit 1; fi
    rm -f "$FAKE_DIR/exists" ;;
esac
`

// fakeGo records its calls and writes the binary it is asked for, unless
// FAKE_GO_FAILS is set.
const fakeGo = `#!/bin/sh
echo "go $*" >> "$FAKE_DIR/calls"
if [ -n "$FAKE_GO_FAILS" ]; then echo "does not compile"; exit 1; fi
prev=""
for a in "$@"; do
  [ "$prev" = "-o" ] && echo binary > "$a"
  prev="$a"
done
`

// fakeDocker records its calls and writes the norma binary into the
// directory mounted at /out, after FAKE_BUILD_SLEEP seconds if set.
const fakeDocker = `#!/bin/sh
echo "docker $*" >> "$FAKE_DIR/calls"
[ "$1" = run ] && [ -n "$FAKE_BUILD_SLEEP" ] && sleep "$FAKE_BUILD_SLEEP"
prev=""
for a in "$@"; do
  case "$prev:$a" in -v:*:/out) echo binary > "${a%:/out}/norma" ;; esac
  prev="$a"
done
`

// fakeGcloud records the commands run over ssh, plays a VM that hangs for
// FAKE_READY_SLEEP seconds when asked whether it is ready, runs the scenario
// (exiting with FAKE_RUN_RC, or sleeping FAKE_RUN_SLEEP seconds) and produces
// one norma_data directory, and lists the VM while it exists.
const fakeGcloud = `#!/bin/sh
if [ "$1" = auth ]; then
  if [ "$2" = application-default ]; then echo adc-token; else echo gcloud-token; fi
  exit 0
fi
if [ "$2" = ssh ]; then
  cmd=""; tty=""; prev=""
  for a in "$@"; do
    [ "$prev" = "--command" ] && cmd="$a"
    [ "$a" = "-t" ] && tty=" [tty]"
    prev="$a"
  done
  echo "ssh $cmd$tty" >> "$FAKE_DIR/calls"
  case "$cmd" in
    "test -f /ready")
      if [ -n "$FAKE_READY_SLEEP" ]; then exec sleep "$FAKE_READY_SLEEP"; fi ;;
    *"norma run"*)
      if [ -n "$FAKE_RUN_SLEEP" ]; then exec sleep "$FAKE_RUN_SLEEP"; fi
      exit "${FAKE_RUN_RC:-0}" ;;
    *"sudo tar -czf"*)
      if [ -n "$FAKE_COLLECT_SLEEP" ]; then exec sleep "$FAKE_COLLECT_SLEEP"; fi
      mkdir -p "$FAKE_DIR/remote/norma_data_eval_1_42"
      echo csv > "$FAKE_DIR/remote/norma_data_eval_1_42/measurements.csv"
      if [ -n "$FAKE_TWO_RUNS" ]; then
        mkdir -p "$FAKE_DIR/remote/norma_data_eval_2_07"
        ln -s /opt/norma/out/norma_data_eval_1_42 "$FAKE_DIR/remote/norma_data_eval_latest"
      fi
      exec tar -C "$FAKE_DIR/remote" -czf - . ;;
    *"sudo tar -C"*) cat > /dev/null ;;
    *"df -h"*) echo usage ;;
  esac
  exit 0
fi
echo "gcloud $*" >> "$FAKE_DIR/calls"
if [ "$2" = instances ] && [ "$3" = list ] && [ -f "$FAKE_DIR/exists" ]; then echo norma-run-x; fi
`

// allPermissions are the permissions of both identities a run acts as.
func allPermissions() []string {
	return append(slices.Clone(gcloudPermissions), terraformPermissions...)
}
