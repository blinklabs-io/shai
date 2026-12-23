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
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
)

// A phase-2-invalid transaction only consumes its collateral, so naming a CDP
// as a regular input must not remove that CDP.
func TestOracleCDPSpendHonoursTransactionValidity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		isValid   bool
		wantStays bool
	}{
		{name: "invalid transaction keeps CDP", isValid: false, wantStays: true},
		{name: "valid transaction consumes CDP", isValid: true, wantStays: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			o := newTestIndigoOracle(t)
			oldHash := strings.Repeat("a", 64)
			oldID := generateIndigoCDPId(oldHash, 0)
			state := &CDPState{
				CDPId:    oldID,
				Network:  "mainnet",
				Protocol: IndigoProtocolName,
				Slot:     10,
			}
			o.cdps[oldID] = state
			if err := o.storage.SaveCDPState(state); err != nil {
				t.Fatalf("failed to save CDP state: %v", err)
			}

			cdpInput, err := shelley.NewShelleyTransactionInput(oldHash, 0)
			if err != nil {
				t.Fatalf("failed to build input: %v", err)
			}
			tx := &conway.ConwayTransaction{TxIsValid: tc.isValid}
			tx.Body.TxInputs = conway.NewConwayTransactionInputSet(
				[]shelley.ShelleyTransactionInput{cdpInput},
			)

			err = o.handleTransaction(
				event.Event{Context: event.TransactionContext{
					TransactionHash: strings.Repeat("b", 64),
					SlotNumber:      20,
				}},
				event.TransactionEvent{
					BlockHash:   "block-20",
					Transaction: tx,
					// adder fills Inputs from tx.Inputs() regardless of validity.
					Inputs: tx.Inputs(),
				},
			)
			if err != nil {
				t.Fatalf("handleTransaction returned error: %v", err)
			}

			_, inMemory := o.GetCDPState(oldID)
			_, loadErr := o.storage.LoadCDPState(
				"mainnet", IndigoProtocolName, oldID,
			)
			inStorage := loadErr == nil
			if inMemory != tc.wantStays || inStorage != tc.wantStays {
				t.Fatalf(
					"CDP present: memory=%v storage=%v, want %v",
					inMemory, inStorage, tc.wantStays,
				)
			}
		})
	}
}
