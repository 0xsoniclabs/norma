// Copyright 2026 Sonic Operations Ltd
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

package app

import (
	"context"
	"fmt"
	"iter"
	"math/big"
	"time"

	"github.com/0xsoniclabs/norma/driver/rpc"
	contract "github.com/0xsoniclabs/norma/load/contracts/abi"
	"github.com/0xsoniclabs/sonic/gossip/blockproc/freeze/registry"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func init() {
	RegisterApplication("freeze", NewFreezeApplication)
}

// freezeRecipients are the accounts the freeze application's users pay and
// keep freezing and unfreezing.
var freezeRecipients = []common.Address{{0xf0, 1}, {0xf0, 2}, {0xf0, 3}, {0xf0, 4}}

// freezeCycle is the number of transactions after which a freeze user toggles
// a freeze; the ones in between move funds, one of each kind.
const freezeCycle = 5

// FreezeApplication exercises the account freeze. Its users move native S and
// ERC-20 tokens to freezeRecipients, spend the tokens of a holder account of
// their own and let that holder send tokens, while they keep freezing and
// unfreezing the recipients and their holder. Whenever the AccountFreeze
// upgrade is on, a share of the moves reverts and a frozen holder's
// transactions are refused by the pool or skipped by blocks.
type FreezeApplication struct {
	erc20          *abi.ABI
	registry       *abi.ABI
	token          common.Address
	accountFactory *AccountFactory
}

func NewFreezeApplication(ctxt AppContext, feederId, appId uint32) (Application, error) {
	_, receipt, err := DeployContract(ctxt, func(
		opts *bind.TransactOpts, backend bind.ContractBackend,
	) (common.Address, *types.Transaction, *contract.ERC20, error) {
		return contract.DeployERC20(opts, backend, "Freeze Token", "FRZ")
	})
	if err != nil {
		return nil, fmt.Errorf("failed to deploy ERC20 contract; %w", err)
	}
	erc20Abi, err := contract.ERC20MetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	registryAbi, err := registry.RegistryMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	accountFactory, err := NewAccountFactory(ctxt.GetTreasure().chainID, feederId, appId)
	if err != nil {
		return nil, err
	}
	return &FreezeApplication{
		erc20:          erc20Abi,
		registry:       registryAbi,
		token:          receipt.ContractAddress,
		accountFactory: accountFactory,
	}, nil
}

func (f *FreezeApplication) CreateUsers(appContext AppContext, numUsers int) ([]User, error) {
	client := appContext.GetClient()
	users := make([]*FreezeUser, numUsers)
	var accounts []common.Address
	for i := range numUsers {
		sender, err := f.accountFactory.CreateAccount(client)
		if err != nil {
			return nil, err
		}
		holder, err := f.accountFactory.CreateAccount(client)
		if err != nil {
			return nil, err
		}
		users[i] = &FreezeUser{app: f, sender: sender, holder: holder, client: client}
		accounts = append(accounts, sender.address, holder.address)
	}

	funds := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	if err := appContext.FundAccounts(accounts, funds); err != nil {
		return nil, fmt.Errorf("failed to fund accounts; %w", err)
	}
	token, err := contract.NewERC20(f.token, client)
	if err != nil {
		return nil, err
	}
	_, err = appContext.Run(func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return token.MintForAll(opts, accounts, big.NewInt(1e18))
	})
	if err != nil {
		return nil, fmt.Errorf("failed to mint ERC-20 for all accounts; %w", err)
	}

	// Every holder lets its user spend its tokens.
	approvals := make([]*types.Transaction, numUsers)
	for i, user := range users {
		data, err := f.erc20.Pack("approve", user.sender.address, abi.MaxUint256)
		if err != nil {
			return nil, err
		}
		approvals[i], err = createTx(user.holder, f.token, big.NewInt(0), data, 60_000)
		if err != nil {
			return nil, err
		}
		if err := client.SendTransaction(context.Background(), approvals[i]); err != nil {
			return nil, fmt.Errorf("failed to send approval; %w", err)
		}
	}
	for _, tx := range approvals {
		receipt, err := appContext.GetReceipt(tx.Hash())
		if err != nil {
			return nil, fmt.Errorf("failed to get approval receipt; %w", err)
		}
		if receipt.Status != types.ReceiptStatusSuccessful {
			return nil, fmt.Errorf("approval %v failed", tx.Hash())
		}
	}

	result := make([]User, numUsers)
	for i, user := range users {
		result[i] = user
	}
	return result, nil
}

// GetReceivedTransactions returns the tokens the recipients hold, one per
// ERC-20 move the freeze let through.
func (f *FreezeApplication) GetReceivedTransactions(rpcClient rpc.Client) (uint64, error) {
	token, err := contract.NewERC20(f.token, rpcClient)
	if err != nil {
		return 0, err
	}
	total := uint64(0)
	for _, recipient := range freezeRecipients {
		balance, err := token.BalanceOf(nil, recipient)
		if err != nil {
			return 0, err
		}
		total += balance.Uint64()
	}
	return total, nil
}

// FreezeUser sends, by the index k of its transaction, to recipient k:
//
//   - k%freezeCycle == 0: 1 wei native S;
//   - 1: 1 token;
//   - 2: 1 token of its holder, as the holder's approved spender;
//   - 3: from its holder, signed by the holder, 1 token;
//   - 4: toggle t = k/freezeCycle of a freeze: for even t, recipient t/2
//     in turn, frozen in the first round through the recipients, unfrozen in
//     the second and so on; for odd t, its holder, frozen and unfrozen in turn.
//
// The user itself is never frozen. Its holder is, so the holder's nonce is
// read from the chain, as its transactions may be refused, dropped or skipped.
type FreezeUser struct {
	app    *FreezeApplication
	sender *Account
	holder *Account
	client rpc.Client
	built  uint64
}

func (u *FreezeUser) Transactions() iter.Seq2[*types.Transaction, error] {
	return repeat(u.generateTx)
}

func (u *FreezeUser) generateTx() (*types.Transaction, error) {
	k := u.built
	recipient := freezeRecipients[k%uint64(len(freezeRecipients))]
	var tx *types.Transaction
	var err error
	switch k % freezeCycle {
	case 0:
		tx, err = createTx(u.sender, recipient, big.NewInt(1), nil, 21_000)
	case 1:
		tx, err = u.call(u.sender, u.app.token, u.app.erc20, 52_000, "transfer", recipient, big.NewInt(1))
	case 2:
		tx, err = u.call(u.sender, u.app.token, u.app.erc20, 60_000,
			"transferFrom", u.holder.address, recipient, big.NewInt(1))
	case 3:
		// Bounded, so a node that stops answering cannot block the generator
		// from stopping.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		u.holder.nonce, err = u.client.NonceAt(ctx, u.holder.address, nil)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("failed to get holder nonce; %w", err)
		}
		tx, err = u.call(u.holder, u.app.token, u.app.erc20, 52_000, "transfer", recipient, big.NewInt(1))
	default:
		toggle := k / freezeCycle
		target, frozen := u.holder.address, (toggle/2)%2 == 0
		if toggle%2 == 0 {
			i := toggle / 2
			recipients := uint64(len(freezeRecipients))
			target, frozen = freezeRecipients[i%recipients], (i/recipients)%2 == 0
		}
		tx, err = u.call(u.sender, registry.GetAddress(), u.app.registry, 120_000, "setFrozen", target, frozen)
	}
	if err == nil {
		u.built++
	}
	return tx, err
}

// call creates a transaction of from calling method of the contract at to.
func (u *FreezeUser) call(
	from *Account, to common.Address, contractAbi *abi.ABI, gas uint64,
	method string, args ...any,
) (*types.Transaction, error) {
	data, err := contractAbi.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	return createTx(from, to, big.NewInt(0), data, gas)
}
