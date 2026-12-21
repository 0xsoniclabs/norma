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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xsoniclabs/norma/driver"
	"github.com/0xsoniclabs/norma/driver/docker"
	"github.com/0xsoniclabs/norma/driver/network"
	"github.com/0xsoniclabs/norma/driver/network/rpc"
	"github.com/0xsoniclabs/norma/driver/node"
	rpcdriver "github.com/0xsoniclabs/norma/driver/rpc"
	"github.com/0xsoniclabs/norma/genesis"
	"github.com/0xsoniclabs/norma/load/app"
	"github.com/0xsoniclabs/norma/load/controller"
	"github.com/0xsoniclabs/norma/load/shaper"
	"github.com/0xsoniclabs/sonic/opera"
	"github.com/ethereum/go-ethereum/core/types"
)

// LocalNetwork is a Docker based network running each individual node
// within its own, dedicated Docker Container.
type LocalNetwork struct {
	ctx            context.Context
	docker         *docker.Client
	network        *docker.Network
	config         driver.NetworkConfig
	primaryAccount *app.Account

	// nodes provide a register for all nodes in the network, including
	// validator nodes created during startup.
	nodes map[driver.NodeID]*node.OperaNode

	// suspended tracks nodes whose client process is known to be down
	// (SuspendNode was called, e.g. after a killSonic step). Peer
	// operations skip these nodes instead of retrying their dead RPC
	// endpoint for minutes. Guarded by nodesMutex.
	suspended map[driver.Node]bool

	// nodesMutex synchronizes access to the list of nodes and the
	// suspended set.
	nodesMutex sync.Mutex

	// id names the network's Docker objects, so concurrent runs stay apart.
	id string

	// hosts are the machines nodes run on, one each, when the network is
	// configured with hosts. placement records the host each node label
	// and each "volume <name>" took, and occupant the label of the node
	// on each host from its placement until its removal. Guarded by
	// nodesMutex.
	hosts     []*host
	placement map[string]*host
	occupant  map[*host]string

	// volumes holds the Docker volumes created for the data volumes of the
	// scenario, and the daemon each is on, removed on Shutdown. Guarded by
	// nodesMutex.
	volumes map[string]*docker.Client

	// bootstrapped is set once the first node has joined and never resets:
	// the chain has history from then on, so a later (re)join must not be
	// treated as a fresh bootstrap even if all nodes have been removed in
	// the meantime. Guarded by nodesMutex.
	bootstrapped bool

	// apps maintains a list of all applications created on the network.
	apps []driver.Application

	// appsMutex synchronizes access to the list of applications.
	appsMutex sync.Mutex

	// nextAppId is the id to use for next created applications.
	nextAppId atomic.Uint32

	// listeners is the set of registered NetworkListeners.
	listeners map[driver.NetworkListener]bool

	// listenerMutex is synching access to listeners
	listenerMutex sync.Mutex

	rpcWorkerPool *rpc.RpcWorkerPool

	// a context for app management operations on the network
	appContext app.AppContext

	// appContextMu guards lazy initialization of appContext.
	appContextMu sync.Mutex

	// systemRpcLabel is the node that transactions from the shared system
	// account are sent through. See DialSystemRpc for why they must not be
	// spread over several nodes. Guarded by systemRpcMu.
	systemRpcLabel string

	// systemRpcMu guards systemRpcLabel.
	systemRpcMu sync.Mutex

	// temporary host directory used while preparing genesis artifacts
	genesisTmpDir string
	// host path to the generated genesis.json file
	genesisJsonPath string
}

// NewLocalLegacyNetwork creates a network and starts all validators
// defined in the configuration. It also eagerly initializes the app
// context. Use this for the legacy (time-based) executor and tests
// that expect nodes to be running immediately after construction.
func NewLocalLegacyNetwork(
	ctx context.Context,
	config *driver.NetworkConfig,
) (*LocalNetwork, error) {
	net, err := NewLocalNetwork(ctx, config)
	if err != nil {
		return nil, err
	}

	if err := net.startGenesisValidators(ctx); err != nil {
		return nil, errors.Join(err, net.Shutdown())
	}

	if err := net.ensureAppContext(); err != nil {
		return nil, errors.Join(err, net.Shutdown())
	}

	return net, nil
}

func NewLocalNetwork(ctx context.Context, config *driver.NetworkConfig) (*LocalNetwork, error) {
	if err := checkHosts(config.Hosts); err != nil {
		return nil, err
	}
	client, err := docker.NewClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client; %v", err)
	}

	// Nodes on hosts use their host's network instead of a bridge.
	var dn *docker.Network
	var hosts []*host
	for _, h := range config.Hosts {
		hostClient, err := docker.NewClientAt(h.Docker)
		if err != nil {
			return nil, fmt.Errorf("failed to create docker client of host %s; %v", h.Name, err)
		}
		hosts = append(hosts, &host{Host: h, client: hostClient})
	}
	if len(hosts) == 0 {
		if dn, err = client.CreateBridgeNetwork(ctx); err != nil {
			return nil, fmt.Errorf("failed to create bridge network; %v", err)
		}
	}

	// Create chain account, which will be used for the initialization
	primaryAccount, err := app.NewAccount(0, treasureAccountPrivateKey, fakeNetworkID)
	if err != nil {
		return nil, fmt.Errorf("failed to create primary account; %v", err)
	}

	// Create the empty network.
	net := &LocalNetwork{
		ctx:            ctx,
		docker:         client,
		network:        dn,
		id:             fmt.Sprintf("norma_%d", rand.Int()),
		hosts:          hosts,
		placement:      map[string]*host{},
		occupant:       map[*host]string{},
		config:         *config,
		primaryAccount: primaryAccount,
		nodes:          map[driver.NodeID]*node.OperaNode{},
		suspended:      map[driver.Node]bool{},
		volumes:        map[string]*docker.Client{},
		apps:           []driver.Application{},
		listeners:      map[driver.NetworkListener]bool{},
		rpcWorkerPool:  rpc.NewRpcWorkerPool(ctx),
	}

	if err := net.prepareGenesis(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to prepare genesis: %w", err), net.Shutdown())
	}

	// Let the RPC pool to start RPC workers when a node start.
	net.RegisterListener(net.rpcWorkerPool)

	return net, nil
}

// startGenesisValidators boots all validators defined in the network
// configuration sequentially, matching the genesis validator IDs.
func (n *LocalNetwork) startGenesisValidators(
	ctx context.Context,
) error {
	var idx int
	for _, validator := range n.config.Validators {
		for j := range validator.Instances {
			label := fmt.Sprintf("validator-%d", j)
			if len(validator.Name) != 0 {
				label = fmt.Sprintf("%s-%d", validator.Name, j)
			}
			validatorId := idx + 1
			cfg := node.OperaNodeConfig{
				ValidatorId:     &validatorId,
				Failing:         validator.Failing,
				Image:           validator.ImageName,
				NetworkConfig:   &n.config,
				Label:           label,
				GenesisJsonPath: &n.genesisJsonPath,
				ExtraArguments:  validator.ExtraArguments,
			}
			if _, err := n.createNode(ctx, &cfg); err != nil {
				return fmt.Errorf(
					"validator %q (idx=%d, image=%s): %w",
					label, idx, validator.ImageName, err,
				)
			}
			idx++
		}
	}
	return nil
}

// addNodeIntoNetwork connects the node with other nodes in the network, adds it into the list of nodes.
// It is best-effort: if some existing nodes are unreachable, the new node will
// still join the network as long as at least one peer connection succeeds.
//
// Peering runs outside nodesMutex, since a peer that has crashed takes minutes
// of retries to give up on. The node is listed before its peers are chosen, so
// of two nodes added at once the later one always peers with the earlier. It
// stays listed if it fails to join, so that Shutdown still tears it down.
func (n *LocalNetwork) addNodeIntoNetwork(ctx context.Context, node *node.OperaNode) error {
	id, err := node.GetNodeID(ctx)
	if err != nil {
		// Keyed by label, like a node that never had peers.
		n.nodesMutex.Lock()
		n.nodes[driver.NodeID(node.GetLabel())] = node
		n.nodesMutex.Unlock()
		return fmt.Errorf("failed to get node id; %v", err)
	}

	n.nodesMutex.Lock()
	n.nodes[id] = node
	peers := n.peersOf(node)
	n.nodesMutex.Unlock()

	var succeeded, failed atomic.Int32
	var wg sync.WaitGroup
	for _, other := range peers {
		wg.Go(func() {
			ctx, cancel := n.whileListed(ctx, other)
			defer cancel()
			err := other.AddPeer(ctx, id)
			if err == nil {
				succeeded.Add(1)
				return
			}
			if !n.isListed(other) {
				return // removed meanwhile, so there is nothing to peer with
			}
			failed.Add(1)
			label := other.GetLabel()
			if checkErr := other.CheckRunning(ctx); checkErr != nil {
				slog.Error("node has crashed", "node", label, "status", checkErr)
			} else {
				slog.Warn("failed to add peer to node", "node", label, "error", err)
			}
		})
	}
	wg.Wait()

	if failed.Load() > 0 && succeeded.Load() == 0 {
		return fmt.Errorf("failed to add peer; no existing node was reachable")
	}
	n.nodesMutex.Lock()
	n.bootstrapped = true
	n.nodesMutex.Unlock()
	return nil
}

// whileListed returns a context that also ends once the given node leaves the
// network, so that peering with it stops instead of retrying for minutes.
func (n *LocalNetwork) whileListed(ctx context.Context, node *node.OperaNode) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !n.isListed(node) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// isListed reports whether the given node is still part of the network.
func (n *LocalNetwork) isListed(node *node.OperaNode) bool {
	n.nodesMutex.Lock()
	defer n.nodesMutex.Unlock()
	for _, listed := range n.nodes {
		if listed == node {
			return true
		}
	}
	return false
}

// peersOf returns the nodes the given node is to be peered with: all others
// but the suspended ones, whose client is known to be down and re-peers itself
// when resumed. The caller must hold nodesMutex.
func (n *LocalNetwork) peersOf(self *node.OperaNode) []*node.OperaNode {
	var peers []*node.OperaNode
	for _, other := range n.nodes {
		if other == self {
			continue
		}
		if n.suspended[other] {
			slog.Info("skipping suspended node while peering", "node", other.GetLabel())
			continue
		}
		peers = append(peers, other)
	}
	return peers
}

// ReconnectNode re-establishes peer connections between the given node
// and the rest of the network. It removes the stale enode entry (if
// any) and re-adds the node under its current enode ID.
func (n *LocalNetwork) ReconnectNode(
	ctx context.Context,
	driverNode driver.Node,
) error {
	opera, ok := driverNode.(*node.OperaNode)
	if !ok {
		return fmt.Errorf("ReconnectNode: unsupported node type")
	}

	n.nodesMutex.Lock()
	// Remove any stale entry for this OperaNode (old enode ID).
	for id, existing := range n.nodes {
		if existing == opera {
			delete(n.nodes, id)
			break
		}
	}
	n.nodesMutex.Unlock()

	// The node is listed again whether or not it rejoins, so Shutdown still
	// stops and cleans up the container.
	return n.addNodeIntoNetwork(ctx, opera)
}

// createNode is an internal version of CreateNode enabling the creation
// of validator and non-validator nodes in the network.
func (n *LocalNetwork) createNode(ctx context.Context, nodeConfig *node.OperaNodeConfig) (*node.OperaNode, error) {
	n.nodesMutex.Lock()
	nodeConfig.NetworkBootstrap = !n.bootstrapped
	n.nodesMutex.Unlock()
	// Direct the client's output into the run's output directory so it
	// survives the teardown that follows a failed scenario.
	nodeConfig.LogsDir = n.config.OutputDir
	// One directory shared by every node, kept with the run's output.
	if n.config.OutputDir != "" {
		nodeConfig.SharedFilesDir = filepath.Join(n.config.OutputDir, "shared")
	}
	client, err := n.place(nodeConfig)
	if err != nil {
		return nil, err
	}
	if nodeConfig.HostIP != "" {
		if err := client.WaitReady(ctx, hostReadyTimeout); err != nil {
			n.release(nodeConfig.Label)
			return nil, err
		}
	}
	// A node bootstrapped from a g-file is left stopped and suspended;
	// starting its client later peers it and announces it to monitoring.
	if nodeConfig.GenesisFile != "" {
		prepared, err := node.CreateOperaDockerNode(ctx, client, n.network, nodeConfig)
		if err != nil {
			n.release(nodeConfig.Label)
			return nil, err
		}
		// Keyed by label until ReconnectNode re-keys it by enode ID.
		n.nodesMutex.Lock()
		n.nodes[driver.NodeID(nodeConfig.Label)] = prepared
		n.suspended[prepared] = true
		n.nodesMutex.Unlock()
		return prepared, nil
	}

	node, err := node.StartOperaDockerNode(ctx, client, n.network, nodeConfig)
	if err != nil {
		n.release(nodeConfig.Label)
		return nil, fmt.Errorf("failed to start opera docker; %v", err)
	}
	if err := n.addNodeIntoNetwork(ctx, node); err != nil {
		return nil, fmt.Errorf("failed to connect node; %w", err)
	}
	n.listenerMutex.Lock()
	for listener := range n.listeners {
		listener.AfterNodeCreation(node)
	}
	n.listenerMutex.Unlock()
	return node, nil
}

// CreateNode creates nodes in the network during run.
func (n *LocalNetwork) CreateNode(ctx context.Context, config *driver.NodeConfig) (driver.Node, error) {
	if config.Cheater {
		_, err := n.createNode(ctx, &node.OperaNodeConfig{
			Label:          "cheater-" + config.Name,
			Failing:        config.Failing,
			Image:          config.Image,
			NetworkConfig:  &n.config,
			ValidatorId:    config.ValidatorId,
			ExtraArguments: config.ExtraArguments,
		})
		if err != nil {
			return nil, err
		}
	}

	var volume *string
	if config.DataVolume != nil {
		volume = new(string)
		*volume = n.id + "_" + *config.DataVolume
	}

	return n.createNode(ctx, &node.OperaNodeConfig{
		Label:           config.Name,
		Failing:         config.Failing,
		Image:           config.Image,
		NetworkConfig:   &n.config,
		ValidatorId:     config.ValidatorId,
		GenesisJsonPath: &n.genesisJsonPath,
		DataVolume:      volume,
		ExtraArguments:  config.ExtraArguments,
		Pure:            config.Pure,
		GenesisFile:     config.GenesisFile,
	})
}

// prepareGenesis generates the genesis.json file for the network based on the
// configuration provided at startup and stores it in a temporary directory.
// The path to the generated genesis.json file is stored in the LocalNetwork
// struct for later use during node creation.
func (n *LocalNetwork) prepareGenesis(ctx context.Context) error {
	clientVersions, err := docker.ClientVersions(ctx, n.config.GetClientImages())
	if err != nil {
		return fmt.Errorf("failed to read the client versions of the network: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "norma-genesis-*")
	if err != nil {
		return fmt.Errorf("failed to create genesis temp dir: %w", err)
	}

	rules := opera.FakeNetRules(opera.GetSonicUpgrades())
	if err := genesis.ApplyNetworkRulesPatch(&rules, n.config.NetworkRules); err != nil {
		return errors.Join(fmt.Errorf("failed to apply network rules to genesis: %w", err), os.RemoveAll(tmpDir))
	}

	genesisPath := filepath.Join(tmpDir, "genesis.json")
	if err := genesis.GenerateJsonGenesis(
		genesisPath,
		driver.GetValidatorStakes(n.config.Validators),
		&rules,
		clientVersions,
	); err != nil {
		return errors.Join(fmt.Errorf("failed to generate genesis file: %w", err), os.RemoveAll(tmpDir))
	}

	n.genesisTmpDir = tmpDir
	n.genesisJsonPath = genesisPath
	return nil
}
func (n *LocalNetwork) RemoveNode(ctx context.Context, node driver.Node) error {
	// Listeners already saw a suspended node go, or, if prepared, never saw it.
	n.nodesMutex.Lock()
	announced := !n.suspended[node]
	n.nodesMutex.Unlock()
	if announced {
		n.listenerMutex.Lock()
		for listener := range n.listeners {
			listener.BeforeNodeRemoval(node)
		}
		n.listenerMutex.Unlock()
	}

	n.nodesMutex.Lock()
	// Looked up by pointer rather than GetNodeID, which needs a running client:
	// a node whose client is stopped, killed or was never started is removable.
	var id driver.NodeID
	for key, existing := range n.nodes {
		if driver.Node(existing) == node {
			id = key
			break
		}
	}
	removed := n.nodes[id]
	delete(n.nodes, id)
	delete(n.suspended, node)
	if len(n.hosts) > 0 {
		n.releaseLocked(node.GetLabel())
	}
	// A prepared node is still keyed by its label: it never had peers.
	if id == "" || id == driver.NodeID(node.GetLabel()) {
		n.nodesMutex.Unlock()
		return nil
	}
	peers := n.peersOf(removed)
	n.nodesMutex.Unlock()

	// Unpeered outside nodesMutex, like peering in addNodeIntoNetwork.
	errs := make([]error, len(peers))
	var wg sync.WaitGroup
	for i, other := range peers {
		wg.Go(func() {
			ctx, cancel := n.whileListed(ctx, other)
			defer cancel()
			// A peer removed meanwhile has dropped the connection anyway.
			if err := other.RemovePeer(ctx, id); err != nil && n.isListed(other) {
				errs[i] = fmt.Errorf("failed to remove peer from %s; %v", other.GetLabel(), err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// UnansweredSubmissions returns the number of transaction submissions that
// failed without an answer of their node. The node may have taken such a
// transaction without the monitoring seeing it.
func (n *LocalNetwork) UnansweredSubmissions() int64 {
	return n.rpcWorkerPool.Unanswered()
}

func (n *LocalNetwork) SendTransaction(
	ctx context.Context,
	tx *types.Transaction,
	source driver.TransactionSource,
) error {
	return n.rpcWorkerPool.SendTransaction(ctx, tx, source)
}

func (n *LocalNetwork) RegisterTransactionObserver(observer driver.TransactionObserver) {
	n.rpcWorkerPool.RegisterObserver(observer)
}

func (n *LocalNetwork) DialRandomRpc() (rpcdriver.Client, error) {
	client, _, err := n.dialAnyRpc(n.ctx)
	return client, err
}

// dialAnyRpc dials a randomly chosen reachable node, reporting which one it
// settled on so callers that need to keep using it can remember the label.
// Pure validators are never chosen, as they are not sent transactions.
func (n *LocalNetwork) dialAnyRpc(ctx context.Context) (rpcdriver.Client, string, error) {
	all := n.GetActiveNodes()
	if len(all) == 0 {
		return nil, "", driver.ErrEmptyNetwork
	}
	nodes := slices.DeleteFunc(all, driver.Node.IsPure)
	if len(nodes) == 0 {
		return nil, "", errors.New("every active node is a pure validator; start an observer to send transactions through")
	}
	reliable := make([]driver.Node, 0, len(nodes))
	for _, node := range nodes {
		if !node.IsExpectedFailure() {
			reliable = append(reliable, node)
		}
	}
	if len(reliable) == 0 {
		reliable = nodes // use failing nodes if there are no reliable nodes
	}
	// Shuffle and try nodes in order, skipping unresponsive ones.
	perm := rand.Perm(len(reliable))
	for _, i := range perm {
		chosen := reliable[i]
		client, err := chosen.DialRpc(ctx)
		if err != nil {
			slog.Warn("node unreachable in DialRandomRpc, skipping",
				"node", chosen.GetLabel(), "error", err)
			continue
		}
		if probeErr := probeRpc(ctx, client); probeErr != nil {
			slog.Warn("node not responding in DialRandomRpc, skipping",
				"node", chosen.GetLabel(), "error", probeErr)
			client.Close()
			continue
		}
		return client, string(chosen.GetLabel()), nil
	}
	return nil, "", fmt.Errorf("no reachable node found among %d active nodes", len(reliable))
}

// DialSystemRpc returns a client for the node that carries transactions sent
// from the shared system account (fakenet key 1) — epoch advances and rule
// updates — and validator registrations, which read the ID of the last
// registered validator.
//
// Those transactions form a single nonce sequence, and their nonce is read from
// the pending state of whichever node they are submitted through. Nodes observe
// a block a moment apart, so submitting two of them through different nodes lets
// the second read a nonce the first has already spent. Such a transaction can
// never be included, is eventually dropped from the pool, and surfaces as a
// receipt timeout reporting the transaction as "not present".
//
// Pinning them to one node rules that out: each waits for its own receipt from
// this node, so by the time the next one asks, the node has the block and
// reports the nonce following it. The pin is only re-chosen when the node it
// names has become unreachable, which is also the one moment the hazard can
// return — unavoidable, since the sequence has to continue somewhere.
func (n *LocalNetwork) DialSystemRpc(ctx context.Context) (rpcdriver.Client, error) {
	n.systemRpcMu.Lock()
	defer n.systemRpcMu.Unlock()

	if n.systemRpcLabel != "" {
		client, err := n.dialRpcByLabel(ctx, n.systemRpcLabel)
		if err == nil {
			return client, nil
		}
		slog.Warn("pinned system-transaction node is not answering, choosing another",
			"node", n.systemRpcLabel, "error", err)
	}

	client, label, err := n.dialAnyRpc(ctx)
	if err != nil {
		return nil, err
	}
	n.systemRpcLabel = label
	return client, nil
}

// dialRpcByLabel dials the named node, failing if it is not active or does not
// answer.
func (n *LocalNetwork) dialRpcByLabel(ctx context.Context, label string) (rpcdriver.Client, error) {
	for _, node := range n.GetActiveNodes() {
		if string(node.GetLabel()) != label {
			continue
		}
		client, err := node.DialRpc(ctx)
		if err != nil {
			return nil, err
		}
		if err := probeRpc(ctx, client); err != nil {
			client.Close()
			return nil, fmt.Errorf("node %q is not answering: %w", label, err)
		}
		return client, nil
	}
	return nil, fmt.Errorf("node %q is no longer active", label)
}

// rpcProbeTimeout bounds the call used to tell a live RPC from a socket that
// merely accepts connections.
const rpcProbeTimeout = 2 * time.Second

// probeRpc reports whether a dialled client actually answers. A node can accept
// a connection while its RPC serves nothing, so dialling alone does not
// establish that it is usable.
func probeRpc(ctx context.Context, client rpcdriver.Client) error {
	ctx, cancel := context.WithTimeout(ctx, rpcProbeTimeout)
	defer cancel()
	_, err := client.BlockNumber(ctx)
	return err
}

func (n *LocalNetwork) ApplyNetworkRules(ctx context.Context, rules driver.NetworkRules) error {
	client, err := n.DialSystemRpc(ctx)
	if err != nil {
		return fmt.Errorf("failed to connect to network: %w", err)
	}
	defer client.Close()

	return network.ApplyNetworkRules(ctx, client, rules)
}

func (n *LocalNetwork) AdvanceEpoch(ctx context.Context, epochIncrement int) error {
	client, err := n.DialSystemRpc(ctx)
	if err != nil {
		return fmt.Errorf("failed to connect to network: %w", err)
	}
	defer client.Close()

	return network.AdvanceEpoch(ctx, client, epochIncrement)
}

func (n *LocalNetwork) WaitForEpochChange(ctx context.Context) error {
	nodes := n.GetActiveNodes()
	if len(nodes) == 0 {
		return driver.ErrEmptyNetwork
	}
	clients, err := network.DialNodes(ctx, nodes)
	if err != nil {
		return fmt.Errorf("failed to connect to network: %w", err)
	}
	defer network.CloseAll(clients)

	return network.WaitForEpochChange(ctx, clients)
}

// treasureAccountPrivateKey is an account with tokens that can be used to
// initiate test applications and accounts.
const treasureAccountPrivateKey = "163f5f0f9a621d72fedd85ffca3d08d131ab4e812181e0d30ffd1c885d20aac7" // Fakenet validator 1

const fakeNetworkID = 0xfa3

type localApplication struct {
	name       string
	controller *controller.AppController
	config     *driver.ApplicationConfig
	cancel     context.CancelFunc
	done       *sync.WaitGroup
}

func (a *localApplication) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	a.cancel = cancel

	a.done.Go(func() {
		err := a.controller.Run(ctx)
		if err != nil {
			slog.Error("failed to run load app", "error", err)
		}
	})
	return nil
}

func (a *localApplication) Stop() error {
	if a.cancel != nil {
		a.cancel()
	}
	a.cancel = nil
	slog.Info("waiting for application to stop", "app", a.name)
	a.done.Wait()
	slog.Info("application has stopped", "app", a.name)
	return nil
}

func (a *localApplication) Config() *driver.ApplicationConfig {
	return a.config
}

func (a *localApplication) GetNumberOfUsers() int {
	return a.controller.GetNumberOfUsers()
}

func (a *localApplication) GetSentTransactions(user int) (uint64, error) {
	return a.controller.GetTransactionsSentBy(user)
}

func (a *localApplication) GetReceivedTransactions() (uint64, error) {
	return a.controller.GetReceivedTransactions()
}

// ensureAppContext initializes the appContext lazily on first use.
// It requires at least one node to be running (for RPC connectivity).
func (n *LocalNetwork) ensureAppContext() error {
	n.appContextMu.Lock()
	defer n.appContextMu.Unlock()
	if n.appContext != nil {
		return nil
	}
	appCtx, err := app.NewContext(n.ctx, n, n.primaryAccount, n.config.NetworkRules)
	if err != nil {
		return fmt.Errorf("failed to create app context: %w", err)
	}
	n.appContext = appCtx
	return nil
}

func (n *LocalNetwork) CreateApplication(ctx context.Context, config *driver.ApplicationConfig) (driver.Application, error) {
	if err := n.ensureAppContext(); err != nil {
		return nil, fmt.Errorf("failed to initialize app context: %w", err)
	}

	rpcClient, err := n.DialRandomRpc()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to RPC to initialize the application; %v", err)
	}
	defer rpcClient.Close()

	n.rpcWorkerPool.RestrictApp(config.Name, config.Nodes)

	appId := n.nextAppId.Add(1)
	application, err := app.NewApplication(config.Type, n.appContext, 0, appId)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize on-chain app; %v", err)
	}

	sh, err := shaper.ParseRate(config.Rate)
	if err != nil {
		return nil, fmt.Errorf("failed to parse shaper; %v", err)
	}

	appController, err := controller.NewAppController(config.Name, application, sh, config.Users, n.appContext, n)
	if err != nil {
		return nil, err
	}

	app := &localApplication{
		name:       config.Name,
		controller: appController,
		config:     config,
		done:       &sync.WaitGroup{},
	}

	n.appsMutex.Lock()
	n.apps = append(n.apps, app)
	n.appsMutex.Unlock()

	n.listenerMutex.Lock()
	for listener := range n.listeners {
		listener.AfterApplicationCreation(app)
	}
	n.listenerMutex.Unlock()

	return app, nil
}

func (n *LocalNetwork) GetActiveNodes() []driver.Node {
	n.nodesMutex.Lock()
	defer n.nodesMutex.Unlock()
	res := make([]driver.Node, 0, len(n.nodes))
	for _, node := range n.nodes {
		// The container outlives a stopped client, so suspension is checked too.
		if node.IsRunning() && !n.suspended[node] {
			res = append(res, node)
		}
	}
	return res
}

func (n *LocalNetwork) GetActiveApplications() []driver.Application {
	n.appsMutex.Lock()
	defer n.appsMutex.Unlock()
	return n.apps
}

func (n *LocalNetwork) RegisterListener(listener driver.NetworkListener) {
	n.listenerMutex.Lock()
	n.listeners[listener] = true
	n.listenerMutex.Unlock()
}

func (n *LocalNetwork) UnregisterListener(listener driver.NetworkListener) {
	n.listenerMutex.Lock()
	delete(n.listeners, listener)
	n.listenerMutex.Unlock()
}

func (n *LocalNetwork) SuspendNode(node driver.Node) {
	n.nodesMutex.Lock()
	n.suspended[node] = true
	n.nodesMutex.Unlock()

	n.listenerMutex.Lock()
	for listener := range n.listeners {
		listener.BeforeNodeRemoval(node)
	}
	n.listenerMutex.Unlock()
}

func (n *LocalNetwork) ResumeNode(node driver.Node) {
	n.nodesMutex.Lock()
	delete(n.suspended, node)
	n.nodesMutex.Unlock()

	n.listenerMutex.Lock()
	for listener := range n.listeners {
		listener.AfterNodeCreation(node)
	}
	n.listenerMutex.Unlock()
}

func (n *LocalNetwork) Shutdown() error {
	var errs []error

	// cleanups shall be completed, even after execution context is canceled.
	ctx := context.Background()

	// First stop all generators.
	for _, app := range n.apps {
		// TODO: shutdown apps in parallel.
		if err := app.Stop(); err != nil {
			errs = append(errs, err)
		}
	}
	n.apps = n.apps[:0]

	if n.appContext != nil {
		n.appContext.Close()
	}

	// Second, shut down the nodes.
	n.nodesMutex.Lock()
	nodes := n.nodes
	n.nodes = map[driver.NodeID]*node.OperaNode{}
	n.nodesMutex.Unlock()
	for _, node := range nodes {
		// TODO: shutdown nodes in parallel.
		if err := node.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
		if err := node.Cleanup(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Third, remove the data volumes, now that no container uses them.
	n.nodesMutex.Lock()
	volumes := n.volumes
	n.volumes = map[string]*docker.Client{}
	n.nodesMutex.Unlock()
	for volume, client := range volumes {
		if err := client.RemoveVolume(ctx, volume); err != nil {
			errs = append(errs, err)
		}
	}

	// Fourth, shut down the docker network.
	if n.network != nil {
		if err := n.network.Cleanup(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	errs = append(errs, n.rpcWorkerPool.Close())
	for _, h := range n.hosts {
		errs = append(errs, h.client.Close())
	}
	errs = append(errs, n.docker.Close())
	if n.genesisTmpDir != "" {
		errs = append(errs, os.RemoveAll(n.genesisTmpDir))
		n.genesisTmpDir = ""
		n.genesisJsonPath = ""
	}

	return errors.Join(errs...)
}

// GetDockerNetwork returns the underlying docker network.
func (n *LocalNetwork) GetDockerNetwork() *docker.Network {
	return n.network
}

// host is a machine of the network and the client of its Docker daemon.
type host struct {
	driver.Host
	client *docker.Client
}

// freeHost returns the first host no node took that may run a validator, or
// a node that is not one, or nil if there is none. A host reserved for that
// kind of node comes before an unreserved one, which either kind may need.
func (n *LocalNetwork) freeHost(validator bool) *host {
	taken := map[*host]bool{}
	for _, h := range n.placement {
		taken[h] = true
	}
	for h := range n.occupant {
		taken[h] = true
	}
	var unreserved *host
	for _, h := range n.hosts {
		switch {
		case taken[h]:
		case h.Validator == nil:
			if unreserved == nil {
				unreserved = h
			}
		case *h.Validator == validator:
			return h
		}
	}
	return unreserved
}

// release frees the host of the node with the given label for other nodes.
func (n *LocalNetwork) release(label string) {
	n.nodesMutex.Lock()
	defer n.nodesMutex.Unlock()
	n.releaseLocked(label)
}

// releaseLocked is release for a caller holding nodesMutex.
func (n *LocalNetwork) releaseLocked(label string) {
	for h, occupant := range n.occupant {
		if occupant == label {
			delete(n.occupant, h)
		}
	}
}

// checkHosts refuses a machine listed twice, by its IP or its Docker
// endpoint: each entry counts as a host of its own, so two nodes would share
// the machine's network and their fixed ports.
func checkHosts(hosts []driver.Host) error {
	ips, endpoints := map[string]string{}, map[string]string{}
	for _, h := range hosts {
		if other, ok := ips[h.IP]; ok {
			return fmt.Errorf("hosts %s and %s have the same ip %s", other, h.Name, h.IP)
		}
		if other, ok := endpoints[h.Docker]; ok {
			return fmt.Errorf("hosts %s and %s have the same docker endpoint %s", other, h.Name, h.Docker)
		}
		ips[h.IP], endpoints[h.Docker] = h.Name, h.Name
	}
	return nil
}

// hostReadyTimeout bounds the wait for a host's Docker daemon, which a fresh
// cloud VM may still be installing when the run starts.
const hostReadyTimeout = 10 * time.Minute

// place chooses the daemon a node runs on and records the node's data
// volume on it. On hosts, each node gets one to itself, and keeps it: a node
// that restarts, or a later node continuing from the same data volume, goes
// back to the host that has its data. A host runs one node at a time, so a
// node whose data is on a host another node runs on is refused, and a node
// whose earlier host another node took gets a free one. A node that already
// runs is refused, so that its failed start does not free its host.
func (n *LocalNetwork) place(config *node.OperaNodeConfig) (*docker.Client, error) {
	// The label the node is removed by, as CreateOperaDockerNode sets it.
	config.Label = node.NormalizeLabel(config.Label)
	n.nodesMutex.Lock()
	defer n.nodesMutex.Unlock()
	client := n.docker
	if len(n.hosts) > 0 {
		for h, occupant := range n.occupant {
			if occupant == config.Label {
				return nil, fmt.Errorf("node %s already runs on host %s", config.Label, h.Name)
			}
		}
		validator := config.ValidatorId != nil && *config.ValidatorId > 0
		busy := func(h *host) bool {
			_, ok := n.occupant[h]
			return ok
		}
		var h *host
		if config.DataVolume != nil {
			h = n.placement["volume "+*config.DataVolume]
			if h != nil && busy(h) {
				return nil, fmt.Errorf("node %s needs data volume %s on host %s, where node %s runs",
					config.Label, *config.DataVolume, h.Name, n.occupant[h])
			}
		}
		if h == nil {
			h = n.placement[config.Label]
			if h != nil && busy(h) {
				h = nil
			}
		}
		if h == nil {
			if h = n.freeHost(validator); h == nil {
				return nil, fmt.Errorf("node %s needs a host, but all %d are taken", config.Label, len(n.hosts))
			}
			slog.Info("placing node", "node", config.Label, "host", h.Name, "ip", h.IP)
		}
		if h.Validator != nil && *h.Validator != validator {
			return nil, fmt.Errorf("node %s has its data on host %s, which is reserved for the other kind of node",
				config.Label, h.Name)
		}
		n.placement[config.Label] = h
		n.occupant[h] = config.Label
		if config.DataVolume != nil {
			n.placement["volume "+*config.DataVolume] = h
		}
		client = h.client
		config.HostIP = h.IP
	}
	if config.DataVolume != nil {
		n.volumes[*config.DataVolume] = client
	}
	return client, nil
}
