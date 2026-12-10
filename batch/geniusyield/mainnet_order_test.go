// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package geniusyield

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
	dexgy "github.com/blinklabs-io/shai/dex/geniusyield"
	"github.com/blinklabs-io/shai/internal/config"
)

// Mainnet order 9e0b60d328b5b2d5b2c4a5fbf33cfe72f261ed41374c61793631ebd1ac3d2fb0#0
// at slot 115390723. Its output holds only a datum hash; the datum travels in
// the transaction witness set. The transaction bytes were read from a mainnet
// relay over block-fetch.
const (
	mainnetOrderTxHash = "9e0b60d328b5b2d5b2c4a5fbf33cfe72f261ed41374c61793631ebd1ac3d2fb0"
	mainnetOrderSlot   = 115390723
	mainnetOrderNFT    = "01cc152f3bcd3418dc7da48d16fe19b939b7a92197c1b415b081c4ec2d6275c9"
)

func loadMainnetOrderTx(t *testing.T) ledger.Transaction {
	t.Helper()
	raw, err := os.ReadFile("testdata/geniusyield-mainnet-order-tx.hex")
	if err != nil {
		t.Fatalf("failed to read mainnet order transaction: %v", err)
	}
	txCbor, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("failed to decode mainnet order transaction hex: %v", err)
	}
	txType, err := ledger.DetermineTransactionType(txCbor)
	if err != nil {
		t.Fatalf("failed to determine transaction type: %v", err)
	}
	tx, err := ledger.NewTransactionFromCbor(txType, txCbor)
	if err != nil {
		t.Fatalf("failed to decode mainnet order transaction: %v", err)
	}
	if got := tx.Hash().String(); got != mainnetOrderTxHash {
		t.Fatalf("testdata transaction hash = %s, want %s", got, mainnetOrderTxHash)
	}
	return tx
}

func newMainnetProfileGeniusYield() *GeniusYield {
	cfg, ok := config.Profiles["mainnet"]["geniusyield"].Config.(config.GeniusYieldProfileConfig)
	if !ok {
		panic("mainnet geniusyield profile has no GeniusYieldProfileConfig")
	}
	gy := newLifecycleTestGeniusYield()
	gy.config = cfg
	for _, addr := range cfg.OrderAddresses {
		gy.orderAddresses = append(gy.orderAddresses, addr.Address)
	}
	return gy
}

func TestMainnetProfileParsesDatumHashOrder(t *testing.T) {
	gy := newMainnetProfileGeniusYield()
	tx := loadMainnetOrderTx(t)
	output := tx.Produced()[0].Output
	if output.Datum() != nil || output.DatumHash() == nil {
		t.Fatal("fixture order output must carry a datum hash, not an inline datum")
	}

	orders, outputs := gy.transactionOrders(
		mainnetOrderTxHash,
		mainnetOrderSlot,
		event.NewTransactionEventFromTx(tx, false),
	)
	if len(orders) != 1 || len(outputs) != 1 {
		t.Fatalf("parsed %d orders, want 1", len(orders))
	}
	order := orders[0].state
	if order.OrderId != "gy_"+mainnetOrderNFT {
		t.Errorf("OrderId = %s, want gy_%s", order.OrderId, mainnetOrderNFT)
	}
	if order.TxHash != mainnetOrderTxHash || order.TxIndex != 0 {
		t.Errorf("order UTxO = %s#%d, want %s#0", order.TxHash, order.TxIndex, mainnetOrderTxHash)
	}
	if order.OfferedAmount != 501000000 {
		t.Errorf("OfferedAmount = %d, want 501000000", order.OfferedAmount)
	}
	if got := lcommon.Blake2b256Hash(order.WitnessDatum).String(); got != output.DatumHash().String() {
		t.Fatalf("witness datum hash = %s, want %s", got, output.DatumHash().String())
	}

	witness, err := orderWitnessDatum(order)
	if err != nil {
		t.Fatalf("orderWitnessDatum: %v", err)
	}
	if witness == nil {
		t.Fatal("datum-hash order produced no witness datum")
	}
}

func TestMainnetProfileSkipsDatumHashOrderWithoutWitness(t *testing.T) {
	gy := newMainnetProfileGeniusYield()
	tx := loadMainnetOrderTx(t)
	output := tx.Produced()[0].Output

	order, err := gy.parseOrderOutput(
		mainnetOrderTxHash,
		0,
		output,
		mainnetOrderSlot,
		map[string][]byte{},
	)
	if err == nil || order != nil {
		t.Fatalf("parseOrderOutput = %v, %v; want an unresolved-datum error", order, err)
	}

	// A well-formed datum whose bytes do not hash to the output's datum hash
	// must not be accepted for it: here the offered amount is lowered by one.
	real := transactionDatums(event.NewTransactionEventFromTx(tx, false))[output.DatumHash().String()]
	altered := bytes.Replace(
		real,
		[]byte{0x1a, 0x1d, 0xdc, 0xa7, 0x40, 0x1a, 0x1d, 0xdc, 0xa7, 0x40},
		[]byte{0x1a, 0x1d, 0xdc, 0xa7, 0x40, 0x1a, 0x1d, 0xdc, 0xa7, 0x3f},
		1,
	)
	if bytes.Equal(real, altered) {
		t.Fatal("fixture datum does not hold the expected offered amounts")
	}
	forged := map[string][]byte{output.DatumHash().String(): altered}
	order, err = gy.parseOrderOutput(mainnetOrderTxHash, 0, output, mainnetOrderSlot, forged)
	if err == nil || order != nil {
		t.Fatalf("parseOrderOutput with mismatched datum = %v, %v; want an error", order, err)
	}
}

func TestStoredDatumHashOrderSurvivesRestart(t *testing.T) {
	gy := newMainnetProfileGeniusYield()
	tx := loadMainnetOrderTx(t)
	orders, _ := gy.transactionOrders(
		mainnetOrderTxHash,
		mainnetOrderSlot,
		event.NewTransactionEventFromTx(tx, false),
	)
	if len(orders) != 1 {
		t.Fatalf("parsed %d orders, want 1", len(orders))
	}
	txId, err := hex.DecodeString(mainnetOrderTxHash)
	if err != nil {
		t.Fatal(err)
	}
	// Same layout as storage.AddUtxo.
	utxoBytes, err := cbor.Encode(&[]any{
		[]any{txId, uint32(0)},
		cbor.RawMessage(orders[0].outputCbor),
	})
	if err != nil {
		t.Fatalf("failed to encode stored UTxO: %v", err)
	}

	stored := map[string][]byte{
		mainnetOrderTxHash + ".0": orders[0].state.WitnessDatum,
	}
	restored := gy.storedOrder(
		orders[0].address,
		utxoBytes,
		func(utxoId string) ([]byte, error) {
			datum, ok := stored[utxoId]
			if !ok {
				return nil, errors.New("not found")
			}
			return datum, nil
		},
	)
	if restored == nil {
		t.Fatal("persisted datum-hash order was not restored")
	}
	if restored.state.OrderId != orders[0].state.OrderId {
		t.Errorf("restored OrderId = %s, want %s", restored.state.OrderId, orders[0].state.OrderId)
	}
	if len(restored.state.WitnessDatum) == 0 {
		t.Error("restored order lost its witness datum")
	}

	missing := gy.storedOrder(
		orders[0].address,
		utxoBytes,
		func(string) ([]byte, error) { return nil, errors.New("not found") },
	)
	if missing != nil {
		t.Fatal("order restored without its datum")
	}
}

// The continuing output of a partial fill has to carry a datum in the layout
// the mainnet script reads, which the oracle model decodes from a real order.
func TestBuildUpdatedOrderDatumMatchesMainnetLayout(t *testing.T) {
	gy := newMainnetProfileGeniusYield()
	tx := loadMainnetOrderTx(t)
	orders, _ := gy.transactionOrders(
		mainnetOrderTxHash,
		mainnetOrderSlot,
		event.NewTransactionEventFromTx(tx, false),
	)
	if len(orders) != 1 {
		t.Fatalf("parsed %d orders, want 1", len(orders))
	}
	order := orders[0].state

	updated, err := buildUpdatedOrderDatum(order, order.OfferedAmount-1000000)
	if err != nil {
		t.Fatalf("buildUpdatedOrderDatum: %v", err)
	}
	encoded, err := cbor.Encode(updated.Value)
	if err != nil {
		t.Fatalf("failed to encode updated datum: %v", err)
	}
	var reference dexgy.PartialOrderDatum
	if _, err := cbor.Decode(encoded, &reference); err != nil {
		t.Fatalf("updated datum does not decode with the mainnet layout: %v", err)
	}
	var original dexgy.PartialOrderDatum
	if _, err := cbor.Decode(order.WitnessDatum, &original); err != nil {
		t.Fatalf("failed to decode original datum: %v", err)
	}
	if reference.OfferedAmount != original.OfferedAmount-1000000 {
		t.Errorf("offered amount = %d, want %d", reference.OfferedAmount, original.OfferedAmount-1000000)
	}
	if reference.PartialFills != original.PartialFills+1 {
		t.Errorf("partial fills = %d, want %d", reference.PartialFills, original.PartialFills+1)
	}
	if reference.TakerLovelaceFlatFee != original.TakerLovelaceFlatFee {
		t.Errorf("taker flat fee = %d, want %d", reference.TakerLovelaceFlatFee, original.TakerLovelaceFlatFee)
	}
	gotStake := reference.OwnerAddr.StakingCredential
	wantStake := original.OwnerAddr.StakingCredential
	if !gotStake.IsPresent || gotStake.Credential == nil ||
		hex.EncodeToString(gotStake.Credential.Hash) != hex.EncodeToString(wantStake.Credential.Hash) {
		t.Errorf("staking credential = %+v, want %+v", gotStake, wantStake)
	}
}
