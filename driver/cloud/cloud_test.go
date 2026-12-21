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
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
		wantStop      bool
	}{
		"the scenario passes": {
			wantDestroys:  1,
			wantCollected: true,
		},
		"the scenario fails": {
			env:           map[string]string{"FAKE_RUN_RC": "3"},
			wantErr:       "the scenario failed on the VM: exit status 3",
			wantDestroys:  1,
			wantCollected: true,
		},
		"the run is interrupted": {
			env:           map[string]string{"FAKE_RUN_SLEEP": "30"},
			cancelAfter:   2 * time.Second,
			wantErr:       "the scenario failed on the VM",
			wantDestroys:  1,
			wantCollected: true,
			wantStop:      true,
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
			fake := useFakeCloud(t, requiredPermissions)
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
			require.Equal(t, test.wantStop, countPrefix(calls, "ssh", "tmux send-keys -t norma C-c") == 1)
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
			if test.wantCollected {
				require.Len(t, collected, 1)
				require.FileExists(t, filepath.Join(cfg.OutputDir, "norma_data_eval_1_42", "measurements.csv"))
			}
		})
	}
}

func TestRun_ReportsLeftovers_WhenDestroyKeepsFailing(t *testing.T) {
	fake := useFakeCloud(t, requiredPermissions)
	require.NoError(t, os.WriteFile(filepath.Join(fake, "destroy-fails"), []byte("9"), 0o644))

	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "LEFTOVER resources")
	require.ErrorContains(t, err, "instances norma-run-x")
	require.Equal(t, 3, countPrefix(fakeCalls(t, fake), "terraform", " destroy "))
}

func TestRun_CreatesNothing_WhenTheRunIsRefused(t *testing.T) {
	tests := map[string]struct {
		granted  []string
		cost     float64
		cpuLimit string
		wantErr  string
	}{
		"a permission is missing": {
			granted: requiredPermissions[1:],
			wantErr: "missing permissions in project test-project: iap.tunnelInstances.accessViaIAP",
		},
		"the worst-case cost is too high": {
			granted: requiredPermissions,
			cost:    6,
			wantErr: "the worst-case cost of $6.00 exceeds the maximum of $5.00",
		},
		"the region lacks CPUs for the VMs": {
			granted:  requiredPermissions,
			cpuLimit: "6",
			wantErr:  "region us-central1 lacks quota for 2 node VMs: CPUS needs 10, 6 of 6 are free",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, test.granted)
			if test.cpuLimit != "" {
				t.Setenv("FAKE_CPU_LIMIT", test.cpuLimit)
			}
			cfg := testConfig(t)
			cfg.Plan.WorstCaseCost = test.cost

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
	prefix := "tmux cd /opt/norma && sudo ./build/norma run --skip-report-rendering -o /opt/norma/out " +
		"--timeout 10m0s --hosts /opt/norma/hosts.json "
	toLog := " > /opt/norma/run.log 2>&1; echo $? > /opt/norma/exit-code"
	tests := map[string]struct {
		flags []string
		tty   bool
		want  string
	}{
		"no flags": {
			want: prefix + "/opt/norma/scenario/s.yml" + toLog,
		},
		"a value with spaces and quotes": {
			flags: []string{"--label", "it's mine"},
			want:  prefix + `--label 'it'\''s mine' /opt/norma/scenario/s.yml` + toLog,
		},
		"a terminal": {
			flags: []string{"--tui"},
			tty:   true,
			want:  prefix + "--tui /opt/norma/scenario/s.yml; echo $? > /opt/norma/exit-code",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, requiredPermissions)
			cfg := testConfig(t)
			cfg.RunFlags, cfg.TTY = test.flags, test.tty

			_, err := Run(t.Context(), cfg)

			require.NoError(t, err)
			var runs []string
			for _, call := range fakeCalls(t, fake) {
				if strings.HasPrefix(call, "tmux ") {
					runs = append(runs, call)
				}
			}
			require.Equal(t, []string{test.want}, runs)
		})
	}
}

func TestRun_ShowsTheWholeOutput_WhenTheConnectionDrops(t *testing.T) {
	tests := map[string]struct {
		tty         bool
		drops       int
		checkFails  int
		wantOut     string
		wantAttachs int
	}{
		"it never drops": {
			wantOut: "output of the run\n",
		},
		"it drops twice": {
			drops:   2,
			wantOut: "output of the run\n",
		},
		"the VM is out of reach for a while": {
			drops:      1,
			checkFails: 2,
			wantOut:    "output of the run\n",
		},
		"the TUI drops": {
			tty:         true,
			drops:       2,
			wantOut:     "tui\n",
			wantAttachs: 3,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fake := useFakeCloud(t, requiredPermissions)
			t.Setenv("FAKE_RUN_SLEEP", "0.3")
			require.NoError(t, os.WriteFile(filepath.Join(fake, "drops"), []byte(strconv.Itoa(test.drops)), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(fake, "check-fails"),
				[]byte(strconv.Itoa(test.checkFails)), 0o644))
			cfg := testConfig(t)
			var out strings.Builder
			cfg.TTY, cfg.Stdout = test.tty, &out

			collected, err := Run(t.Context(), cfg)

			require.NoError(t, err)
			require.Equal(t, test.wantOut, out.String())
			require.Len(t, collected, 1)
			require.Equal(t, test.wantAttachs, countPrefix(fakeCalls(t, fake), "ssh sudo tmux attach", "[tty]"))
		})
	}
}

func TestRun_GivesUp_WhenTheVMStaysOutOfReach(t *testing.T) {
	fake := useFakeCloud(t, requiredPermissions)
	t.Setenv("FAKE_RUN_SLEEP", "30")
	require.NoError(t, os.WriteFile(filepath.Join(fake, "drops"), []byte("1000"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fake, "check-fails"), []byte("1000"), 0o644))

	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "lost the connection to the driver VM")
	require.NoFileExists(t, filepath.Join(fake, "exists"), "resources are left")
}

func TestRun_CreatesNothing_WhenNormaDoesNotBuild(t *testing.T) {
	fake := useFakeCloud(t, requiredPermissions)
	t.Setenv("FAKE_GO_FAILS", "1")

	_, err := Run(t.Context(), testConfig(t))

	require.ErrorContains(t, err, "failed to build norma")
	require.ErrorContains(t, err, "does not compile")
	for _, call := range fakeCalls(t, fake) {
		require.True(t, strings.HasPrefix(call, "go build"), "unexpected call: %s", call)
	}
}

func TestRun_BuildsNormaInALinuxContainer_WhenTheCallerIsNotLinuxAmd64(t *testing.T) {
	fake := useFakeCloud(t, requiredPermissions)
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

	// Grants the permissions, and quotas with room for everything unless
	// FAKE_CPU_LIMIT lowers the CPUs of the region.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/iam/") {
			_ = json.NewEncoder(w).Encode(map[string][]string{"permissions": granted})
			return
		}
		cpus, err := strconv.ParseFloat(cmp.Or(os.Getenv("FAKE_CPU_LIMIT"), "1000"), 64)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(map[string]any{"quotas": []map[string]any{
			{"metric": "CPUS", "limit": cpus, "usage": 0},
			{"metric": "LOCAL_SSD_TOTAL_GB", "limit": 100000, "usage": 0},
		}})
	}))
	t.Cleanup(server.Close)
	oldIAM, oldRegion, oldTimeout, oldInterval := iamURL, regionURL, readyTimeout, pollInterval
	oldReconnect, oldStop, oldContainer := reconnectTimeout, stopTimeout, buildInContainer
	buildInContainer = false
	iamURL, regionURL = server.URL+"/iam/%s", server.URL+"/regions/%s/%s"
	readyTimeout, pollInterval = time.Second, 10*time.Millisecond
	reconnectTimeout, stopTimeout = 300*time.Millisecond, 5*time.Second
	t.Cleanup(func() {
		iamURL, regionURL, readyTimeout, pollInterval = oldIAM, oldRegion, oldTimeout, oldInterval
		reconnectTimeout, stopTimeout, buildInContainer = oldReconnect, oldStop, oldContainer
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
// directory mounted at /out.
const fakeDocker = `#!/bin/sh
echo "docker $*" >> "$FAKE_DIR/calls"
prev=""
for a in "$@"; do
  case "$prev:$a" in -v:*:/out) echo binary > "${a%:/out}/norma" ;; esac
  prev="$a"
done
`

// fakeGcloud records the commands run over ssh and plays the VM. It hangs
// for FAKE_READY_SLEEP seconds when asked whether it is ready. It runs the
// scenario in the background, which writes run.log and ends after
// FAKE_RUN_SLEEP seconds with FAKE_RUN_RC, and produces one norma_data
// directory. Following the run fails as often as "drops" says, and checking
// on it as often as "check-fails" says. It lists the VM while it exists.
const fakeGcloud = `#!/bin/sh
take() { n=$(cat "$FAKE_DIR/$1" 2>/dev/null || echo 0); [ "$n" -gt 0 ] && echo $((n - 1)) > "$FAKE_DIR/$1"; }
if [ "$1" = auth ]; then echo token; exit 0; fi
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
    *"tmux new-session"*)
      eval "set -- $cmd"; for a; do run="$a"; done
      echo "tmux $run" >> "$FAKE_DIR/calls"
      printf 'output of the run\n' > "$FAKE_DIR/run.log"
      (sleep "${FAKE_RUN_SLEEP:-0}"; echo "${FAKE_RUN_RC:-0}" > "$FAKE_DIR/exit-code") > /dev/null 2>&1 &
      echo $! | tee "$FAKE_DIR/run.pid" ;;
    *"tail -c"*)
      off=${cmd#*tail -c +}; off=${off%% *}
      if take drops; then tail -c +"$off" "$FAKE_DIR/run.log" | head -c 4; exit 255; fi
      while [ ! -f "$FAKE_DIR/exit-code" ]; do sleep 0.05; done
      exec tail -c +"$off" "$FAKE_DIR/run.log" ;;
    *"tmux attach"*)
      if take drops; then exit 255; fi
      while [ ! -f "$FAKE_DIR/exit-code" ]; do sleep 0.05; done
      echo tui ;;
    *"exit-code 2>/dev/null"*)
      if take check-fails; then exit 255; fi
      cat "$FAKE_DIR/exit-code" 2>/dev/null || echo running ;;
    *"send-keys"*)
      kill "$(cat "$FAKE_DIR/run.pid")" 2>/dev/null
      echo 130 > "$FAKE_DIR/exit-code" ;;
    *"tar --exclude"*)
      mkdir -p "$FAKE_DIR/remote/norma_data_eval_1_42"
      echo csv > "$FAKE_DIR/remote/norma_data_eval_1_42/measurements.csv"
      exec tar -C "$FAKE_DIR/remote" -czf - . ;;
    *"sudo tar -C"*) cat > /dev/null ;;
    *"df -h"*) echo usage ;;
  esac
  exit 0
fi
echo "gcloud $*" >> "$FAKE_DIR/calls"
if [ "$2" = instances ] && [ "$3" = list ] && [ -f "$FAKE_DIR/exists" ]; then echo norma-run-x; fi
`
