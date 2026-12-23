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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0xsoniclabs/norma/driver/checking"

	"github.com/0xsoniclabs/norma/analysis/report"
	"github.com/0xsoniclabs/norma/driver"
	"github.com/0xsoniclabs/norma/driver/executor"
	"github.com/0xsoniclabs/norma/driver/monitoring"
	_ "github.com/0xsoniclabs/norma/driver/monitoring/app"
	_ "github.com/0xsoniclabs/norma/driver/monitoring/transactions"
	_ "github.com/0xsoniclabs/norma/driver/monitoring/user"
	"github.com/0xsoniclabs/norma/driver/network/local"
	"github.com/0xsoniclabs/norma/driver/parser"
	"github.com/0xsoniclabs/norma/driver/steps/nodelifetime"
	"github.com/urfave/cli/v2"
)

// Run with `go run ./driver/norma run <scenario.yml>`

var runCommand = cli.Command{
	Action: run,
	Name:   "run",
	Usage:  "runs a scenario",
	Flags: []cli.Flag{
		&evalLabel,
		&skipChecks,
		&skipReportRendering,
		&outputDirectory,
		&openReport,
		&scenarioTimeout,
		&tuiFlag,
		&hostsFlag,
	},
}

var (
	evalLabel = cli.StringFlag{
		Name:  "label",
		Usage: "define a label for to be added to the monitoring data for this run. If empty, a random label is used.",
		Value: "",
	}
	outputDirectory = cli.StringFlag{
		Name:    "output-directory",
		Usage:   "define a directory at which the monitoring artifact will be saved.",
		Value:   "",
		Aliases: []string{"o"},
	}
	skipChecks = cli.BoolFlag{
		Name:  "skip-checks",
		Usage: "disables the final network consistency checks",
	}
	skipReportRendering = cli.BoolFlag{
		Name:  "skip-report-rendering",
		Usage: "disables the rendering of the final summary report",
	}
	openReport = cli.BoolFlag{
		Name:  "open-report",
		Usage: "automatically open the rendered report in the default browser after rendering",
	}
	hostsFlag = cli.StringFlag{
		Name: "hosts",
		Usage: "JSON file listing machines, each running one node on its own Docker daemon, " +
			`as [{"name": ..., "ip": ..., "docker": "tcp://<ip>:2375"}]; without it, nodes run on the local Docker`,
	}
	scenarioTimeout = cli.DurationFlag{
		Name:  "timeout",
		Usage: "maximum time the scenario may run before being aborted, e.g. 25m",
		Value: executor.DefaultScenarioTimeout,
	}
)

func run(ctx *cli.Context) (err error) {
	args := ctx.Args()
	if args.Len() < 1 {
		return fmt.Errorf("requires scenario file as an argument")
	}

	outputDir := ctx.String(outputDirectory.Name)
	skipChecks := ctx.Bool(skipChecks.Name)
	skipReportRendering := ctx.Bool(skipReportRendering.Name)
	openReport := ctx.Bool(openReport.Name)
	timeout := ctx.Duration(scenarioTimeout.Name)
	if timeout <= 0 {
		return fmt.Errorf("--%s must be positive, got %s", scenarioTimeout.Name, timeout)
	}

	hosts, err := readHosts(ctx.String(hostsFlag.Name))
	if err != nil {
		return err
	}

	path := args.First()

	files, err := collectScenarioFiles(path)
	if err != nil {
		return fmt.Errorf("failed to collect scenario files: %w", err)
	}

	// When the argument is a directory, scenarios are collected recursively
	// from its subfolders. Print the folder name whenever execution moves
	// into a new subfolder so the output is easy to follow.
	info, statErr := os.Stat(path)
	printFolders := statErr == nil && info.IsDir()

	runAll := func(runCtx context.Context, ui *tui) error {
		lastFolder := ""
		for _, file := range files {
			if runCtx.Err() != nil {
				return runCtx.Err()
			}
			if printFolders {
				if folder := filepath.Dir(file); folder != lastFolder {
					lastFolder = folder
					_, _ = fmt.Fprintf(stdout, "=== scenarios in %s ===\n", folder)
				}
			}
			label := ctx.String(evalLabel.Name)
			if label == "" {
				label = fmt.Sprintf("eval_%d", time.Now().Unix())
			}
			if err := runScenario(
				runCtx, file, outputDir, label,
				skipChecks, skipReportRendering, openReport, timeout, hosts, ui,
			); err != nil {
				return fmt.Errorf("failed to run scenario %q: %w", file, err)
			}
		}
		return nil
	}

	if ctx.Bool(tuiFlag.Name) {
		return runWithTUI(ctx, runAll)
	}
	return runAll(ctx.Context, nil)
}

// runScenario runs the scenario in the file at path, showing its progress in
// ui unless ui is nil.
func runScenario(
	ctx context.Context,
	path, outputDir, label string,
	skipChecks, skipReportRendering, openReport bool,
	timeout time.Duration,
	hosts []driver.Host,
	ui *tui,
) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A scenario that cannot run is refused before anything is created.
	slog.Info("reading scenario file", "path", path)
	parsed, err := parser.CheckFile(path)
	if err != nil {
		return err
	}
	scenario := &parsed

	// if not configured, default to /tmp/norma_data_<label>_<timestamp> else /configured/path/norma_data_<l>_<t>
	outputDir, err = os.MkdirTemp(outputDir, fmt.Sprintf("norma_data_%s_", label))
	if err != nil {
		return fmt.Errorf("couldn't create temp dir for output; %w", err)
	}

	slog.Info("starting evaluation", "label", label)
	slog.Info("running scenario", "path", path, "name", scenario.Name)

	scenarioFilePath := path
	if absPath, err := filepath.Abs(path); err == nil {
		scenarioFilePath = absPath
	}

	if err := linkLatest(outputDir, label); err != nil {
		return err
	}

	slog.Info("monitoring data is written", "output", outputDir)

	// Copy scenario yml to outputDir as well to provide context
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outputDir, filepath.Base(path)), data, 0644); err != nil {
		return err
	}

	// Log initial rules.
	_, _ = fmt.Fprintln(stdout, scenario.InitialRules.PrettyPrint()) // multi line print

	// Startup network. Genesis is configured from the first startNode step,
	// which must be a validator. The step is NOT removed — nodes are started
	// explicitly by the runner so they appear in the report timeline.
	validators, genesisIds, err := extractBootstrapValidators(scenario)
	if err != nil {
		return err
	}
	net, err := local.NewLocalNetwork(ctx, &driver.NetworkConfig{
		Validators:   validators,
		NetworkRules: scenario.InitialRules,
		OutputDir:    outputDir,
		ClientImages: collectClientImages(scenario),
		Hosts:        hosts,
	})
	if err != nil {
		return err
	}
	defer func() {
		slog.Info("shutting down network ...")
		if err := net.Shutdown(); err != nil {
			slog.Error("error during network shutdown", "error", err)
		}
		// Checked after the shutdown, which stops the applications, so that
		// their last submissions count as well.
		if unanswered := net.UnansweredSubmissions(); unanswered > 0 {
			err = errors.Join(err, fmt.Errorf("%d transaction submissions got no answer from their node; "+
				"the nodes may have taken them unseen, so the monitoring data may be incomplete", unanswered))
		}
	}()

	// Initialize monitoring environment.
	monitor, err := monitoring.NewMonitor(net, monitoring.MonitorConfig{
		EvaluationLabel: label,
		OutputDir:       outputDir,
	})
	if err != nil {
		return err
	}
	var stepExecutions []executor.EventExecution
	defer func() {
		slog.Info("shutting down data monitor ...")
		if err := monitor.Shutdown(); err != nil {
			slog.Error("error during monitor shutdown", "error", err)
		}
		if err := appendScenarioStepTimings(
			monitor.GetMeasurementFileName(),
			label,
			stepExecutions,
		); err != nil {
			slog.Warn("failed to export scenario step execution timings", "error", err)
		}
		slog.Info("monitoring data was written", "output", outputDir)
		slog.Info("raw data was exported", "file", monitor.GetMeasurementFileName())

		renderReport(monitor.GetMeasurementFileName(), outputDir, scenario,
			scenarioFilePath, skipReportRendering || ctx.Err() != nil, openReport)
	}()

	// Install monitoring sensory.
	if err := monitoring.InstallAllRegisteredSources(monitor); err != nil {
		return err
	}

	var checks map[string]checking.Checker
	if !skipChecks {
		checks = checking.InitNetworkChecks(net, monitor)
	}

	// Run the scenario.
	slog.Info("running scenario", "path", path)
	logger := startProgressLogger(monitor, net)
	defer logger.shutdown()
	// The scenario runs under its own deadline so that the outer context stays
	// usable for dumping node logs after a timeout.
	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()

	if ui != nil {
		defer ui.show(scenario, monitor)()
	}

	stepExecutions, err = executor.RunAndCaptureEventExecution(
		runCtx,
		net,
		scenario,
		checks,
		genesisIds,
	)
	if err != nil {
		dumpNodeLogs(ctx, net)
		return err
	}
	slog.Info("execution completed successfully")

	return nil
}

// extractBootstrapValidators reads only the first scenario step to configure
// the network genesis validator set. The first step must be startNode.
func extractBootstrapValidators(scenario *parser.Scenario) (driver.Validators, map[string]int, error) {
	if len(scenario.Steps) == 0 {
		return nil, nil, fmt.Errorf("scenario has no steps")
	}

	step, ok := scenario.Steps[0].(*nodelifetime.StartNode)
	if !ok {
		return nil, nil, fmt.Errorf(`first step must be "startNode", got %q`, scenario.Steps[0].Name())
	}
	if !step.IsValidator() {
		return nil, nil, fmt.Errorf("first startNode must be validator, got %q", step.Type)
	}

	instances := step.InstanceCount()
	image := driver.ResolveClientImageName(step.ImageName)

	var stake uint64
	if step.Stake != nil {
		stake = *step.Stake
	}

	validators := driver.Validators{{
		Name:      step.Target(),
		Instances: instances,
		ImageName: image,
		Stake:     stake,
	}}

	// The genesis label→validatorId map uses the labels the step gives its
	// instances when it starts them.
	genesisIds := make(map[string]int)
	for j := range instances {
		genesisIds[step.InstanceName(j)] = j + 1
	}

	return validators, genesisIds, nil
}

// collectClientImages returns the client image of every node the scenario
// starts, resolved the way node startup resolves it. The genesis file is
// generated before the first node runs, and its version-dependent parts have to
// suit every client that reads it, including the ones started later.
func collectClientImages(scenario *parser.Scenario) []string {
	images := make([]string, 0, len(scenario.Steps))
	for _, step := range scenario.Steps {
		if start, ok := step.(*nodelifetime.StartNode); ok {
			images = append(images, driver.ResolveClientImageName(start.ImageName))
		}
	}
	return images
}

func openBrowser(s string) error {

	path, err := exec.LookPath("xdg-open")
	if err != nil {
		return fmt.Errorf("xdg-open not found: %w", err)
	}

	cmd := exec.Command(path, s)
	return cmd.Start()
}

// logDumpTimeout bounds each node log read, since StreamLog follows the
// container and never reaches EOF for a running node. Var so tests can shorten it.
var logDumpTimeout = 20 * time.Second

// dumpNodeLogs prints the logs of all active nodes to help diagnose failures.
func dumpNodeLogs(ctx context.Context, net driver.Network) {
	nodes := net.GetActiveNodes()
	var wg sync.WaitGroup
	for _, node := range nodes {
		wg.Add(1)
		go func(node driver.Node) {
			defer wg.Done()

			logCtx, cancel := context.WithTimeout(ctx, logDumpTimeout)
			defer cancel()

			reader, err := node.StreamLog(logCtx)
			if err != nil {
				slog.Error("failed to stream log", "node", node.GetLabel(), "error", err)
				return
			}
			data, err := io.ReadAll(io.LimitReader(reader, 1<<20))
			_ = reader.Close()

			if len(data) > 0 {
				label := node.GetLabel()
				log := strings.TrimRight(string(data), "\n")
				slog.Info("node log", "node", label, "log", log)
			}
			if err != nil && logCtx.Err() == nil {
				slog.Error("failed to read log", "node", node.GetLabel(), "error", err)
			}
		}(node)
	}
	wg.Wait()
}

func appendScenarioStepTimings(
	measurementFile string,
	label string,
	events []executor.EventExecution,
) (err error) {
	if len(events) == 0 {
		return nil
	}

	file, err := os.OpenFile(measurementFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	for _, e := range events {
		start := e.Start.UTC().UnixNano()
		duration := e.End.Sub(e.Start).Nanoseconds()
		record := monitoring.CsvRecord{
			Network: "network",
			App:     e.Name,
			Time:    &start,
			Value:   fmt.Sprintf("%d", duration),
			Metric:  "ScenarioStepExecutionDuration",
			Run:     label,
		}

		if _, err := record.WriteTo(file); err != nil {
			return err
		}
	}

	return nil
}

// readHosts reads the machines listed in the file at path; an empty path
// lists none.
func readHosts(path string) ([]driver.Host, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var hosts []driver.Host
	if err := json.Unmarshal(data, &hosts); err != nil {
		return nil, fmt.Errorf("failed to read hosts from %s: %w", path, err)
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%s lists no hosts", path)
	}
	for _, h := range hosts {
		if h.Name == "" || h.IP == "" || h.Docker == "" {
			return nil, fmt.Errorf("host %+v in %s needs a name, an ip and a docker endpoint", h, path)
		}
	}
	return hosts, nil
}

// linkLatest points norma_data_<label>_latest, next to outputDir, at
// outputDir.
func linkLatest(outputDir, label string) error {
	symlink := filepath.Join(filepath.Dir(outputDir), fmt.Sprintf("norma_data_%s_latest", label))
	if _, err := os.Lstat(symlink); err == nil {
		if err := os.Remove(symlink); err != nil {
			return fmt.Errorf("failed to remove existing _latest symlink: %w", err)
		}
	}
	if err := os.Symlink(outputDir, symlink); err != nil {
		return fmt.Errorf("failed to create _latest symlink: %w", err)
	}
	return nil
}

// renderReport renders the summary report of a run into outputDir, unless
// skip is set, and opens it in the browser if open is set.
func renderReport(
	measurements, outputDir string,
	scenario *parser.Scenario,
	scenarioFilePath string,
	skip, open bool,
) {
	if skip {
		slog.Info("report rendering skipped")
		slog.Info(fmt.Sprintf("To render report run `norma render %s`", measurements))
		return
	}
	slog.Info("rendering summary report ...")
	file, err := report.SingleEvalReport.Render(
		measurements, outputDir, scenario.Name, scenario.Description, scenarioFilePath,
	)
	if err != nil {
		slog.Error("report generation failed", "error", err)
		return
	}
	slog.Info("summary report was exported", "file", fmt.Sprintf("file://%s/%s", outputDir, file))
	if open {
		if err := openBrowser(filepath.Join(outputDir, file)); err != nil {
			slog.Warn("failed to open report in browser", "error", err)
		}
	}
}
