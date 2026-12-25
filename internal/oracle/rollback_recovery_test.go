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

package oracle

import (
	"strings"
	"testing"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/shai/dex/butane"
	"github.com/blinklabs-io/shai/dex/geniusyield"
	"github.com/blinklabs-io/shai/internal/config"
)

func TestButaneRollbackInterruptedMidJournalCompletesOnRestart(t *testing.T) {
	profile := config.Profiles["mainnet"]["butane"]
	storage := newTestOracleStorage(t)
	o := New(nil, &profile, NewButaneParser())
	o.storage = storage

	seedHash := strings.Repeat("a", 64)
	seedID := butane.GenerateCDPId(seedHash, 0)
	seedState := &CDPState{
		CDPId:        seedID,
		Network:      "mainnet",
		Protocol:     "butane",
		MintedAmount: 5_000_000,
		Slot:         profile.InterceptSlot,
		TxHash:       seedHash,
		BlockHash:    profile.InterceptHash,
	}
	o.cdps[seedID] = seedState
	if err := storage.SaveCDPState(seedState); err != nil {
		t.Fatalf("failed to seed CDP: %v", err)
	}

	// Two transitions in different slots leave two journal entries, so a
	// rollback stopped after the first leaves the intermediate CDP current.
	middleHash := strings.Repeat("b", 64)
	newestHash := strings.Repeat("c", 64)
	transitions := []struct {
		hash      string
		slot      uint64
		spentHash string
	}{
		{hash: middleHash, slot: profile.InterceptSlot + 1, spentHash: seedHash},
		{hash: newestHash, slot: profile.InterceptSlot + 2, spentHash: middleHash},
	}
	for _, transition := range transitions {
		err := o.handleTransaction(
			event.Event{Context: event.TransactionContext{
				TransactionHash: transition.hash,
				SlotNumber:      transition.slot,
			}},
			event.TransactionEvent{
				BlockHash: strings.Repeat("d", 64),
				Inputs: []ledger.TransactionInput{
					mustTestInput(t, transition.spentHash, 0),
				},
				Outputs: []ledger.TransactionOutput{
					newTestButaneCDPOutput(t, liveMainnetButaneCDPAddress),
				},
			},
		)
		if err != nil {
			t.Fatalf("failed to apply transition %s: %v", transition.hash, err)
		}
	}

	// A crash after the rollback was recorded and one journal entry was
	// reversed: the intermediate CDP is current and the seed is missing.
	firstInvalidSlot := firstRolledBackSlot(profile.InterceptSlot)
	if _, err := storage.beginRollback("mainnet", "butane", firstInvalidSlot); err != nil {
		t.Fatalf("failed to record rollback: %v", err)
	}
	entries, done, err := storage.loadNewestCDPRollbackSlot(
		"mainnet", "butane", firstInvalidSlot,
	)
	if err != nil || done || len(entries) != 1 {
		t.Fatalf("expected one newest undo entry: done=%v n=%d err=%v", done, len(entries), err)
	}
	if err := storage.rollbackCDPUndoRecord(entries[0].key, entries[0].record); err != nil {
		t.Fatalf("failed to reverse one undo record: %v", err)
	}
	if _, err := storage.LoadCDPState("mainnet", "butane", seedID); err == nil {
		t.Fatal("expected the seed CDP to be missing before restart")
	}

	restarted := New(nil, &profile, NewButaneParser())
	restarted.storage = storage
	if err := restarted.loadPersistedStates(); err != nil {
		t.Fatalf("failed to load state after interrupted rollback: %v", err)
	}
	restored, ok := restarted.GetCDPState(seedID)
	if !ok || restored == nil {
		t.Fatal("expected restart to restore the seed CDP")
	}
	if restored.MintedAmount != seedState.MintedAmount {
		t.Fatalf(
			"unexpected restored minted amount: got %d want %d",
			restored.MintedAmount,
			seedState.MintedAmount,
		)
	}
	if _, err := storage.LoadCDPState("mainnet", "butane", seedID); err != nil {
		t.Fatalf("expected restored seed CDP to be durable: %v", err)
	}
	for _, hash := range []string{middleHash, newestHash} {
		cdpID := butane.GenerateCDPId(hash, 0)
		if _, ok := restarted.GetCDPState(cdpID); ok {
			t.Fatalf("expected restart to drop rolled-back CDP %s", hash)
		}
		if _, err := storage.LoadCDPState("mainnet", "butane", cdpID); err == nil {
			t.Fatalf("expected rolled-back CDP %s to be absent from storage", hash)
		}
	}
	if _, pending, err := storage.pendingRollback("mainnet", "butane"); err != nil || pending {
		t.Fatalf("expected completed rollback to clear its marker: pending=%v err=%v", pending, err)
	}
}

func TestOracleRestartDropsPoolStatesOfInterruptedRollback(t *testing.T) {
	profile := config.Profiles["mainnet"]["butane"]
	storage := newTestOracleStorage(t)
	firstInvalidSlot := profile.InterceptSlot + 1
	for _, state := range []*PoolState{
		{PoolId: "kept", Network: "mainnet", Protocol: "butane", Slot: firstInvalidSlot - 1},
		{PoolId: "reorged", Network: "mainnet", Protocol: "butane", Slot: firstInvalidSlot},
	} {
		if err := storage.SavePoolState(state); err != nil {
			t.Fatalf("failed to seed pool state: %v", err)
		}
	}
	// A rollback that recorded its target and stopped before deleting any
	// pool state.
	if _, err := storage.beginRollback("mainnet", "butane", firstInvalidSlot); err != nil {
		t.Fatalf("failed to record rollback: %v", err)
	}

	o := New(nil, &profile, NewButaneParser())
	o.storage = storage
	if err := o.loadPersistedStates(); err != nil {
		t.Fatalf("failed to load state: %v", err)
	}
	if _, ok := o.pools["kept"]; !ok {
		t.Fatal("expected the pool state before the rollback to load")
	}
	if _, ok := o.pools["reorged"]; ok {
		t.Fatal("expected the rolled-back pool state not to load")
	}
	if _, err := storage.LoadPoolState("mainnet", "butane", "reorged"); err == nil {
		t.Fatal("expected the rolled-back pool state to be deleted")
	}
}

func TestOracleRollbackKeepsLowerPendingTarget(t *testing.T) {
	storage := newTestOracleStorage(t)
	if _, err := storage.beginRollback("mainnet", "butane", 100); err != nil {
		t.Fatalf("failed to record rollback: %v", err)
	}
	slot, err := storage.beginRollback("mainnet", "butane", 200)
	if err != nil {
		t.Fatalf("failed to record rollback: %v", err)
	}
	if slot != 100 {
		t.Fatalf("expected the unfinished lower target 100, got %d", slot)
	}
	if err := storage.completeRollback("mainnet", "butane", 200); err != nil {
		t.Fatalf("failed to complete rollback: %v", err)
	}
	if pending, ok, err := storage.pendingRollback("mainnet", "butane"); err != nil || !ok || pending != 100 {
		t.Fatalf("expected marker 100 to remain, got %d ok=%v err=%v", pending, ok, err)
	}
}

func TestOracleSuccessfulRollbackClearsMarker(t *testing.T) {
	profile := config.Profiles["mainnet"]["butane"]
	o := New(nil, &profile, NewButaneParser())
	o.storage = newTestOracleStorage(t)
	if err := o.handleRollback(event.RollbackEvent{
		SlotNumber: profile.InterceptSlot,
		BlockHash:  profile.InterceptHash,
	}); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	// A marker left behind would roll back states synced after this rollback
	// on the next start.
	if _, pending, err := o.storage.pendingRollback("mainnet", "butane"); err != nil || pending {
		t.Fatalf("expected no pending rollback: pending=%v err=%v", pending, err)
	}
}

func TestGeniusYieldInterruptedRollbackCompletesOnRestart(t *testing.T) {
	t.Parallel()

	profile := config.Profiles["mainnet"]["geniusyield-orderbook"]
	storage := newTestOracleStorage(t)
	o := New(nil, &profile, NewGeniusYieldParser())
	o.storage = storage

	tx := loadMainnetOrderTx(t)
	if err := o.HandleChainsyncEvent(mainnetOrderEvent(t, tx)); err != nil {
		t.Fatalf("HandleChainsyncEvent returned error: %v", err)
	}
	orderId := geniusyield.GenerateOrderId(
		orderNFTName(t, tx.Produced()[0].Output),
	)

	replacementHash := strings.Repeat("e", 64)
	replacement := event.NewTransactionEventFromTx(tx, false)
	replacement.BlockHash = strings.Repeat("f", 64)
	replacement.Transaction = nil
	replacement.Inputs = []ledger.TransactionInput{
		mustTestInput(t, mainnetOrderTxHash, 0),
	}
	if err := o.HandleChainsyncEvent(event.Event{
		Context: event.TransactionContext{
			TransactionHash: replacementHash,
			SlotNumber:      mainnetOrderSlot + 1,
		},
		Payload: replacement,
	}); err != nil {
		t.Fatalf("replacement HandleChainsyncEvent returned error: %v", err)
	}

	// A crash right after the rollback was recorded: the replacement order is
	// still current when the node restarts.
	if _, err := storage.beginRollback(
		"mainnet",
		"geniusyield",
		firstRolledBackSlot(mainnetOrderSlot),
	); err != nil {
		t.Fatalf("failed to record rollback: %v", err)
	}

	restarted := New(nil, &profile, NewGeniusYieldParser())
	restarted.storage = storage
	if err := restarted.loadPersistedStates(); err != nil {
		t.Fatalf("failed to load state after interrupted rollback: %v", err)
	}
	restored, ok := restarted.GetOrderState(orderId)
	if !ok || restored == nil {
		t.Fatalf("expected restart to restore order %s", orderId)
	}
	if restored.TxHash != mainnetOrderTxHash {
		t.Fatalf(
			"restored transaction = %s, want %s",
			restored.TxHash,
			mainnetOrderTxHash,
		)
	}
	if _, pending, err := storage.pendingRollback(
		"mainnet",
		"geniusyield",
	); err != nil || pending {
		t.Fatalf("expected no pending rollback: pending=%v err=%v", pending, err)
	}
}
