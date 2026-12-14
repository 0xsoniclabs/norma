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

package app_test

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"testing"
	"time"

	"github.com/0xsoniclabs/norma/driver"
	"github.com/0xsoniclabs/norma/driver/network"
	"github.com/0xsoniclabs/norma/driver/network/local"
	"github.com/0xsoniclabs/norma/genesis"
	"github.com/0xsoniclabs/norma/load/app"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

const PrivateKey = "163f5f0f9a621d72fedd85ffca3d08d131ab4e812181e0d30ffd1c885d20aac7" // Fakenet validator 1
const FakeNetworkID = 0xfa3

func TestGenerators(t *testing.T) {

	tests := map[string]struct {
		availableInUpgrades []string
	}{
		"Counter": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"ERC20": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"Store": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"Uniswap": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"SmartAccount": {
			availableInUpgrades: []string{
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"Transient": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"SelfDestructOldContract": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"SelfDestructNewContract": {
			availableInUpgrades: []string{
				"UPGRADES_SONIC",
				"UPGRADES_ALLEGRO",
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"Ecdsa": {
			availableInUpgrades: []string{
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
		"LargeContract": {
			availableInUpgrades: []string{
				"UPGRADES_BRIO",
				"UPGRADES_CANTO",
			},
		},
	}

	for _, upgrade := range []string{
		"UPGRADES_SONIC",
		"UPGRADES_ALLEGRO",
		"UPGRADES_BRIO",
		"UPGRADES_CANTO",
	} {
		t.Run(upgrade, func(t *testing.T) {
			// run local network of one node
			rules := getCumulativeUpgrades(upgrade)
			net, err := local.NewLocalLegacyNetwork(t.Context(), &driver.NetworkConfig{
				Validators:   driver.DefaultValidators(t.Name()),
				NetworkRules: rules,
			})
			require.NoError(t, err, "failed to create new local network")
			t.Cleanup(func() {
				require.NoError(t, net.Shutdown(), "failed to shutdown network")
			})

			primaryAccount, err := app.NewAccount(0, PrivateKey, FakeNetworkID)
			require.NoError(t, err, "failed to create primary account")

			appCtx, err := app.NewContext(context.Background(), net, primaryAccount, rules)
			require.NoError(t, err, "failed to create application context")

			for name, test := range tests {
				if !slices.Contains(test.availableInUpgrades, upgrade) {
					continue
				}
				t.Run(name, func(t *testing.T) {
					application, err := app.NewApplication(name, appCtx, 0, 0)
					require.NoError(t, err, "failed to create application")
					testGenerator(t, application, appCtx)
				})
			}
		})
	}
}

// getCumulativeUpgrades returns a map of upgrades that are enabled
// up to and including the lastSupported upgrade.
// This function is needed because upgrades should be cumulative, not exclusive.
func getCumulativeUpgrades(lastSupported string) driver.NetworkRules {
	sonic := false
	allegro := false
	brio := false
	canto := false

	switch lastSupported {
	case "UPGRADES_SONIC":
		sonic = true
	case "UPGRADES_ALLEGRO":
		sonic = true
		allegro = true
	case "UPGRADES_BRIO":
		sonic = true
		allegro = true
		brio = true
	case "UPGRADES_CANTO":
		sonic = true
		allegro = true
		brio = true
		canto = true
	}

	return driver.NetworkRules{
		Upgrades: &genesis.UpgradesPatch{
			Sonic:   new(sonic),
			Allegro: new(allegro),
			Brio:    new(brio),
			Canto:   new(canto),
		},
	}
}

func TestGenerators_Subsidies(t *testing.T) {
	rules := driver.NetworkRules{
		Upgrades: &genesis.UpgradesPatch{
			GasSubsidies: new(true),
		},
	}
	net, err := local.NewLocalLegacyNetwork(t.Context(), &driver.NetworkConfig{
		Validators:   driver.DefaultValidators(t.Name()),
		NetworkRules: rules,
	})
	require.NoError(t, err, "failed to create new local network")
	t.Cleanup(func() {
		require.NoError(t, net.Shutdown(), "failed to shutdown network")
	})

	primaryAccount, err := app.NewAccount(0, PrivateKey, FakeNetworkID)
	require.NoError(t, err, "failed to create primary account")

	appCtx, err := app.NewContext(context.Background(), net, primaryAccount, rules)
	require.NoError(t, err, "failed to create application context")

	subsidiesApp, err := app.NewSubsidiesApplication(appCtx, 0, 0)
	require.NoError(t, err, "failed to create subsidies application")
	testGenerator(t, subsidiesApp, appCtx)
}

func TestGenerators_Freeze(t *testing.T) {
	rules := driver.NetworkRules{
		Upgrades: &genesis.UpgradesPatch{
			AccountFreeze: new(true),
		},
	}
	net, err := local.NewLocalLegacyNetwork(t.Context(), &driver.NetworkConfig{
		Validators:   driver.DefaultValidators(t.Name()),
		NetworkRules: rules,
	})
	require.NoError(t, err, "failed to create new local network")
	t.Cleanup(func() {
		require.NoError(t, net.Shutdown(), "failed to shutdown network")
	})

	primaryAccount, err := app.NewAccount(0, PrivateKey, FakeNetworkID)
	require.NoError(t, err, "failed to create primary account")
	appCtx, err := app.NewContext(context.Background(), net, primaryAccount, rules)
	require.NoError(t, err, "failed to create application context")

	freezeApp, err := app.NewApplication("freeze", appCtx, 0, 0)
	require.NoError(t, err, "failed to create freeze application")
	users, err := freezeApp.CreateUsers(appCtx, 1)
	require.NoError(t, err, "failed to create users")

	// Sent one at a time, so each sees the freezes before it: recipients 0..3
	// are frozen by transactions 4, 14, 24 and 34, and the holder by 9 and 29
	// and unfrozen by 19 and 39. Moves to or from a frozen account revert; the
	// frozen holder's own transactions are refused, or dropped if the pool
	// had not seen the freeze yet.
	reverted := []int{8, 12, 16, 17, 20, 21, 25, 26, 28, 30, 32, 35, 36, 37}
	refused := []int{13, 18, 33, 38}
	var holder common.Address
	next, stop := iter.Pull2(users[0].Transactions())
	defer stop()
	for i := range 40 {
		tx, err, _ := next()
		require.NoError(t, err, "failed to generate transaction %d", i)
		err = appCtx.GetClient().SendTransaction(t.Context(), tx)
		if slices.Contains(refused, i) {
			var senderErr error
			holder, senderErr = types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			require.NoError(t, senderErr)
			if err != nil {
				require.ErrorContains(t, err, "account is frozen", "transaction %d", i)
			}
			continue
		}
		require.NoError(t, err, "failed to send transaction %d", i)
		receipt, err := appCtx.GetReceipt(tx.Hash())
		require.NoError(t, err, "failed to get receipt of transaction %d", i)
		want := types.ReceiptStatusSuccessful
		if slices.Contains(reverted, i) {
			want = types.ReceiptStatusFailed
		}
		require.Equal(t, want, receipt.Status, "status of transaction %d", i)
	}

	// Executing a refused transaction would have added to this count.
	received, err := freezeApp.GetReceivedTransactions(appCtx.GetClient())
	require.NoError(t, err)
	require.Equal(t, uint64(10), received,
		"token moves 1, 2, 3, 6, 7, 11, 22, 23, 27 and 31 succeed")

	// Including a refused transaction, even as reverted, would have used a
	// nonce of the holder: it only used its approval and transactions 3, 8,
	// 23 and 28.
	nonce, err := appCtx.GetClient().NonceAt(t.Context(), holder, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(5), nonce, "nonce of the holder")
}

func testGenerator(t *testing.T, app app.Application, ctxt app.AppContext) {
	users, err := app.CreateUsers(ctxt, 1)
	require.NoError(t, err, "failed to create users for application")
	require.Len(t, users, 1, "unexpected number of users created")
	user := users[0]

	rpcClient := ctxt.GetClient()
	numTransactions := 10
	transactions := []*types.Transaction{}
	next, stop := iter.Pull2(user.Transactions())
	defer stop()
	for range numTransactions {
		tx, err, _ := next()
		require.NoError(t, err, "failed to generate transaction")
		require.NotNil(t, tx, "generated transaction is nil")

		require.NoError(t, rpcClient.SendTransaction(t.Context(), tx), "failed to send transaction")
		transactions = append(transactions, tx)
	}

	// wait for the transactions to be processed
	for _, tx := range transactions {
		receipt, err := ctxt.GetReceipt(tx.Hash())
		require.NoError(t, err, "failed to get transaction receipt")
		require.Equalf(t, types.ReceiptStatusSuccessful, receipt.Status,
			"transaction failed, receipt status: %v (gas limit %d used %d)", receipt.Status, tx.Gas(), receipt.GasUsed)
		require.LessOrEqualf(t, tx.Gas(), 2*receipt.GasUsed,
			"gas limit unnecessary high: limit %d used %d", tx.Gas(), receipt.GasUsed)
	}

	err = network.Retry(t.Context(), network.DefaultRetryAttempts, 1*time.Second,
		func(ctx context.Context) error {
			received, err := app.GetReceivedTransactions(rpcClient)
			if err != nil {
				return fmt.Errorf("unable to get amount of received txs; %v", err)
			}
			if received != 10 {
				return fmt.Errorf("unexpected amount of txs in chain (%d)", received)
			}
			return nil
		})
	require.NoError(t, err, "transactions were not processed in time")
}
