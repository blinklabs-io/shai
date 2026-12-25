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

package orderdatum

import (
	"encoding/hex"
	"testing"

	"github.com/blinklabs-io/gouroboros/cbor"
)

// mainnetOrderDatumHex is the witness-set datum of mainnet partial order
// 9e0b60d328b5b2d5b2c4a5fbf33cfe72f261ed41374c61793631ebd1ac3d2fb0#0.
const mainnetOrderDatumHex = "d8799f581c2c4e9efffdf5bb0472f67670c294ab477a33c0e07c8139592b4ae97cd8799fd8799f581c2c4e9efffdf5bb0472f67670c294ab477a33c0e07c8139592b4ae97cffd8799fd8799fd8799f581c06002e0e5db28135057f69493d27d64ab80a8a0a38e0ac02b6d241c8ffffffffd8799f4040ff1a1ddca7401a1ddca740d8799f581cdda5fdb1002f7389b33e036b6afee82a8189becb6cba852e8b79b4fb480014df1047454e53ffd8799f1913881901f5ff582001cc152f3bcd3418dc7da48d16fe19b939b7a92197c1b415b081c4ec2d6275c9d87a80d8799f1b0000018df33bd080ff001a000f42401a000f4240d8799f1a000f42401a0016ef1800ff00ff"

func TestOrderConfigDecodesMainnetOrderDatum(t *testing.T) {
	datum, err := hex.DecodeString(mainnetOrderDatumHex)
	if err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}
	var cfg OrderConfig
	if _, err := cbor.Decode(datum, &cfg); err != nil {
		t.Fatalf("failed to decode mainnet order datum: %v", err)
	}

	stake := cfg.OwnerAddr.StakingCredential
	if !stake.IsPresent || stake.IsPointer || stake.Credential == nil {
		t.Fatalf("staking credential = %+v, want a present StakingHash", stake)
	}
	if got, want := hex.EncodeToString(stake.Credential.Hash), "06002e0e5db28135057f69493d27d64ab80a8a0a38e0ac02b6d241c8"; got != want {
		t.Errorf("staking credential hash = %s, want %s", got, want)
	}
	if cfg.OfferedAmount != 501000000 || cfg.OfferedOriginalAmount != 501000000 {
		t.Errorf(
			"offered = %d of %d, want 501000000 of 501000000",
			cfg.OfferedAmount,
			cfg.OfferedOriginalAmount,
		)
	}
	if cfg.Price.Numerator != 5000 || cfg.Price.Denominator != 501 {
		t.Errorf(
			"price = %d/%d, want 5000/501",
			cfg.Price.Numerator,
			cfg.Price.Denominator,
		)
	}
	if !cfg.End.IsPresent || cfg.End.Time != 1709182800000 {
		t.Errorf("end = %+v, want 1709182800000", cfg.End)
	}
	if cfg.MakerLovelaceFlatFee != 1000000 {
		t.Errorf("maker flat fee = %d, want 1000000", cfg.MakerLovelaceFlatFee)
	}
	if cfg.TakerLovelaceFlatFee != 1000000 {
		t.Errorf("taker flat fee = %d, want 1000000", cfg.TakerLovelaceFlatFee)
	}
	if cfg.ContainedFee.LovelaceFee != 1000000 ||
		cfg.ContainedFee.OfferedFee != 1503000 ||
		cfg.ContainedFee.AskedFee != 0 {
		t.Errorf("contained fee = %+v, want 1000000/1503000/0", cfg.ContainedFee)
	}
	if cfg.ContainedPayment != 0 {
		t.Errorf("contained payment = %d, want 0", cfg.ContainedPayment)
	}
}
