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

// Package minswap provides datum types and parsing for Minswap DEX protocols.
package minswap

import (
	"fmt"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/shai/common"
)

// Protocol constants
const (
	ProtocolName = "minswap"
	FeeDenom     = 10000
)

// V2PoolDatum represents the Minswap V2 pool datum structure
type V2PoolDatum struct {
	cbor.StructAsArray
	cbor.DecodeStoreCbor
	StakeCredential     Credential
	AssetA              Asset
	AssetB              Asset
	TotalLiquidity      uint64
	ReserveA            uint64
	ReserveB            uint64
	BaseFee             BaseFee
	FeeSharingNumerator OptionalUint64
	AllowDynamicFee     Bool
}

// V1PoolDatum represents the Minswap V1 pool datum structure
type V1PoolDatum struct {
	cbor.StructAsArray
	cbor.DecodeStoreCbor
	AssetA         Asset
	AssetB         Asset
	TotalLiquidity uint64
	RootKLast      uint64
	FeeSharing     FeeSharing
}

func (d *V1PoolDatum) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	if tmpConstr.Tag() != 0 {
		return fmt.Errorf(
			"expected constructor 0, got %d",
			tmpConstr.Tag(),
		)
	}

	type tV1PoolDatum V1PoolDatum
	var tmp tV1PoolDatum
	if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
		return err
	}
	*d = V1PoolDatum(tmp)
	d.SetCbor(cborData)
	return nil
}

func (d *V2PoolDatum) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	if tmpConstr.Tag() != 0 {
		return fmt.Errorf(
			"expected constructor 0, got %d",
			tmpConstr.Tag(),
		)
	}

	// The on-chain encoding wraps the stake credential and stores the
	// two directional fees as separate fields. Older fixtures group them.
	var fields []cbor.RawMessage
	if _, err := cbor.Decode(tmpConstr.Fields(), &fields); err != nil {
		return err
	}
	if len(fields) == 10 {
		var raw struct {
			cbor.StructAsArray
			Stake          cbor.ConstructorDecoder
			AssetA         Asset
			AssetB         Asset
			TotalLiquidity uint64
			ReserveA       uint64
			ReserveB       uint64
			FeeA           uint64
			FeeB           uint64
			Sharing        OptionalUint64
			Dynamic        Bool
		}
		if _, err := cbor.Decode(tmpConstr.Fields(), &raw); err != nil {
			return err
		}
		if raw.Stake.Tag() != 0 {
			return fmt.Errorf("invalid stake reference")
		}
		var ref struct {
			cbor.StructAsArray
			Credential Credential
		}
		if _, err := cbor.Decode(raw.Stake.Fields(), &ref); err != nil {
			return err
		}
		if raw.FeeA > FeeDenom || raw.FeeB > FeeDenom {
			return fmt.Errorf("invalid Minswap V2 fee")
		}
		*d = V2PoolDatum{
			StakeCredential:     ref.Credential,
			AssetA:              raw.AssetA,
			AssetB:              raw.AssetB,
			TotalLiquidity:      raw.TotalLiquidity,
			ReserveA:            raw.ReserveA,
			ReserveB:            raw.ReserveB,
			BaseFee:             BaseFee{FeeANumerator: raw.FeeA, FeeBNumerator: raw.FeeB},
			FeeSharingNumerator: raw.Sharing,
			AllowDynamicFee:     raw.Dynamic,
		}
		d.SetCbor(cborData)
		return nil
	}
	type tV2PoolDatum V2PoolDatum
	var tmp tV2PoolDatum
	if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
		return err
	}
	*d = V2PoolDatum(tmp)
	d.SetCbor(cborData)
	return nil
}

// Bool represents a Plutus boolean (Constructor 0 = false, Constructor 1 = true)
type Bool bool

func (b *Bool) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	switch tmpConstr.Tag() {
	case 0:
		*b = false
	case 1:
		*b = true
	default:
		return fmt.Errorf(
			"invalid Bool constructor: expected 0 or 1, got %d",
			tmpConstr.Tag(),
		)
	}
	return nil
}

// Asset represents an asset in Minswap datum
type Asset struct {
	cbor.StructAsArray
	PolicyId  []byte
	AssetName []byte
}

func (a *Asset) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}

	type tAsset Asset
	var tmp tAsset
	if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
		return err
	}
	*a = Asset(tmp)
	return nil
}

// ToCommonAssetClass converts to common.AssetClass
func (a Asset) ToCommonAssetClass() common.AssetClass {
	return common.AssetClass{
		PolicyId: a.PolicyId,
		Name:     a.AssetName,
	}
}

// Credential represents a credential in Minswap datum
type Credential struct {
	cbor.StructAsArray
	Type int // 0 = PubKeyHash, 1 = ScriptHash
	Hash []byte
}

func (c *Credential) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	constr := tmpConstr.Tag()
	if constr != 0 && constr != 1 {
		return fmt.Errorf(
			"invalid Credential constructor: expected 0 or 1, got %d",
			constr,
		)
	}
	c.Type = int(constr)
	var wrapper struct {
		cbor.StructAsArray
		Hash []byte
	}
	type tWrapper struct {
		cbor.StructAsArray
		Hash []byte
	}
	var tmp tWrapper
	if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
		return err
	}
	wrapper = struct {
		cbor.StructAsArray
		Hash []byte
	}(tmp)
	c.Hash = wrapper.Hash
	return nil
}

// BaseFee represents the base fee structure
type BaseFee struct {
	cbor.StructAsArray
	FeeANumerator uint64
	FeeBNumerator uint64
}

func (f *BaseFee) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}

	type tBaseFee BaseFee
	var tmp tBaseFee
	if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
		return err
	}
	*f = BaseFee(tmp)
	return nil
}

// FeeSharing represents optional fee sharing in V1
type FeeSharing struct {
	IsPresent      bool
	FeeTo          []byte
	FeeToDatumHash []byte
}

func (f *FeeSharing) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	switch tmpConstr.Tag() {
	case 1:
		f.IsPresent = false
		f.FeeTo = nil
		f.FeeToDatumHash = nil
		return nil
	case 0:
		f.IsPresent = true
	default:
		return fmt.Errorf(
			"invalid FeeSharing constructor: expected 0 or 1, got %d",
			tmpConstr.Tag(),
		)
	}
	var wrapper struct {
		cbor.StructAsArray
		FeeTo          []byte
		FeeToDatumHash []byte
	}
	if _, err := cbor.Decode(tmpConstr.Fields(), &wrapper); err != nil {
		return err
	}
	f.FeeTo = wrapper.FeeTo
	f.FeeToDatumHash = wrapper.FeeToDatumHash
	return nil
}

// OptionalUint64 represents an optional uint64 value
type OptionalUint64 struct {
	IsPresent bool
	Value     uint64
}

func (o *OptionalUint64) UnmarshalCBOR(cborData []byte) error {
	var tmpConstr cbor.ConstructorDecoder
	if _, err := cbor.Decode(cborData, &tmpConstr); err != nil {
		return err
	}
	switch tmpConstr.Tag() {
	case 0:
		o.IsPresent = true
		var wrapper struct {
			cbor.StructAsArray
			Value uint64
		}
		type tWrapper struct {
			cbor.StructAsArray
			Value uint64
		}
		var tmp tWrapper
		if _, err := cbor.Decode(tmpConstr.Fields(), &tmp); err != nil {
			return err
		}
		wrapper = struct {
			cbor.StructAsArray
			Value uint64
		}(tmp)
		o.Value = wrapper.Value
	case 1:
		o.IsPresent = false
		o.Value = 0
	default:
		return fmt.Errorf(
			"invalid OptionalUint64 constructor: expected 0 or 1, got %d",
			tmpConstr.Tag(),
		)
	}
	return nil
}
