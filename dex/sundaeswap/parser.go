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

package sundaeswap

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/shai/common"
)

// PoolState represents the state of a SundaeSwap liquidity pool
type PoolState struct {
	PoolId    string
	Protocol  string
	AssetX    common.AssetAmount
	AssetY    common.AssetAmount
	FeeNum    uint64
	FeeDenom  uint64
	Slot      uint64
	TxHash    string
	TxIndex   uint32
	Timestamp time.Time
}

// Parser implements pool parsing for SundaeSwap
type Parser struct {
	version int
}

// NewV1Parser creates a parser for SundaeSwap V1 pools
func NewV1Parser() *Parser {
	return &Parser{version: 1}
}

// NewV3Parser creates a parser for SundaeSwap V3 pools
func NewV3Parser() *Parser {
	return &Parser{version: 3}
}

// Protocol returns the protocol name
func (p *Parser) Protocol() string {
	return fmt.Sprintf("%s-v%d", ProtocolName, p.version)
}

// ParsePoolDatum parses a SundaeSwap pool datum
func (p *Parser) ParsePoolDatum(
	datum []byte,
	utxoValue []byte,
	txHash string,
	txIndex uint32,
	slot uint64,
	timestamp time.Time,
) (*PoolState, error) {
	switch p.version {
	case 1:
		return p.parseV1Datum(datum, utxoValue, txHash, txIndex, slot, timestamp)
	case 3:
		return p.parseV3Datum(datum, utxoValue, txHash, txIndex, slot, timestamp)
	default:
		return nil, fmt.Errorf("unsupported SundaeSwap version: %d", p.version)
	}
}

func (p *Parser) parseV1Datum(
	datum []byte,
	utxoValue []byte,
	txHash string,
	txIndex uint32,
	slot uint64,
	timestamp time.Time,
) (*PoolState, error) {
	var poolDatum V1PoolDatum
	if _, err := cbor.Decode(datum, &poolDatum); err != nil {
		return nil, fmt.Errorf("failed to decode SundaeSwap V1 datum: %w", err)
	}

	poolId, err := GeneratePoolIdentId(poolDatum.Ident)
	if err != nil {
		return nil, fmt.Errorf("invalid SundaeSwap V1 pool identifier: %w", err)
	}

	feeNum := poolDatum.FeeNumerator
	if feeNum == 0 {
		feeNum = V1DefaultFee
	}
	if feeNum > FeeDenom {
		return nil, fmt.Errorf(
			"invalid fee: fee numerator %d exceeds denominator %d",
			feeNum,
			FeeDenom,
		)
	}

	assetA := poolDatum.AssetA.ToCommonAssetClass()
	assetB := poolDatum.AssetB.ToCommonAssetClass()
	reserveA, reserveB, err := p.extractReservesFromValue(
		utxoValue,
		assetA,
		assetB,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to extract V1 reserves: %w", err)
	}

	return &PoolState{
		PoolId:   poolId,
		Protocol: p.Protocol(),
		AssetX: common.AssetAmount{
			Class:  assetA,
			Amount: reserveA,
		},
		AssetY: common.AssetAmount{
			Class:  assetB,
			Amount: reserveB,
		},
		FeeNum:    FeeDenom - feeNum,
		FeeDenom:  FeeDenom,
		Slot:      slot,
		TxHash:    txHash,
		TxIndex:   txIndex,
		Timestamp: timestamp,
	}, nil
}

func (p *Parser) parseV3Datum(
	datum []byte,
	utxoValue []byte,
	txHash string,
	txIndex uint32,
	slot uint64,
	timestamp time.Time,
) (*PoolState, error) {
	var poolDatum V3PoolDatum
	if _, err := cbor.Decode(datum, &poolDatum); err != nil {
		return nil, fmt.Errorf("failed to decode SundaeSwap V3 datum: %w", err)
	}

	// Calculate effective fee from bid/ask fees using integer arithmetic
	// Fees are stored as (numerator, denominator) fractions
	bidNum := poolDatum.BidFeesPer10Thousand.Numerator
	bidDen := poolDatum.BidFeesPer10Thousand.Denominator
	askNum := poolDatum.AskFeesPer10Thousand.Numerator
	askDen := poolDatum.AskFeesPer10Thousand.Denominator

	// Validate denominators are non-zero
	if bidDen == 0 || askDen == 0 {
		return nil, fmt.Errorf(
			"invalid fee denominators: bid=%d, ask=%d",
			bidDen,
			askDen,
		)
	}

	// Calculate average fee as a fraction using integer arithmetic:
	// avgFee = (bidNum/bidDen + askNum/askDen) / 2
	//        = (bidNum*askDen + askNum*bidDen) / (2*bidDen*askDen)
	//
	// We need: effectiveFeeNum = FeeDenom * (1 - avgFee)
	//        = FeeDenom * (avgDen - avgNum) / avgDen
	// where avgNum = bidNum*askDen + askNum*bidDen
	//       avgDen = 2*bidDen*askDen

	// Check for overflow before multiplication
	// For typical fee values (< 10000), these won't overflow uint64
	avgNum := bidNum*askDen + askNum*bidDen
	avgDen := 2 * bidDen * askDen

	// Validate avgNum doesn't exceed avgDen (fee rate must be <= 1)
	if avgNum > avgDen {
		return nil, fmt.Errorf(
			"invalid fee: average fee numerator %d exceeds denominator %d",
			avgNum,
			avgDen,
		)
	}

	// effectiveFeeNum = FeeDenom * (avgDen - avgNum) / avgDen
	// Use integer division with rounding toward zero
	effectiveFeeNum := FeeDenom * (avgDen - avgNum) / avgDen

	// Sanity check: effectiveFeeNum should be <= FeeDenom
	if effectiveFeeNum > FeeDenom {
		return nil, fmt.Errorf(
			"invalid fee: effective fee %d exceeds denominator %d",
			effectiveFeeNum,
			FeeDenom,
		)
	}

	assetA := poolDatum.Assets.AssetA.ToCommonAssetClass()
	assetB := poolDatum.Assets.AssetB.ToCommonAssetClass()
	reserveA, reserveB, err := p.extractReservesFromValue(
		utxoValue,
		assetA,
		assetB,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to extract reserves: %w", err)
	}

	// Separate pools can trade the same pair. Use the on-chain identifier
	// and exclude the accrued protocol balance from tradable ADA.
	poolId := hex.EncodeToString(poolDatum.Identifier)
	if len(poolDatum.Identifier) != 28 {
		poolId = GeneratePoolId(assetA.PolicyId, assetA.Name, assetB.PolicyId, assetB.Name)
	} else {
		var ada *uint64
		switch {
		case assetA.IsLovelace():
			ada = &reserveA
		case assetB.IsLovelace():
			ada = &reserveB
		}
		if ada != nil {
			if *ada < poolDatum.ProtocolFees {
				return nil, fmt.Errorf("protocol fees exceed ADA balance")
			}
			*ada -= poolDatum.ProtocolFees
		}
	}

	return &PoolState{
		PoolId:   poolId,
		Protocol: p.Protocol(),
		AssetX: common.AssetAmount{
			Class:  assetA,
			Amount: reserveA,
		},
		AssetY: common.AssetAmount{
			Class:  assetB,
			Amount: reserveB,
		},
		FeeNum:    effectiveFeeNum,
		FeeDenom:  FeeDenom,
		Slot:      slot,
		TxHash:    txHash,
		TxIndex:   txIndex,
		Timestamp: timestamp,
	}, nil
}

// extractReservesFromValue extracts the reserve amounts for AssetA and AssetB from the UTXO value
func (p *Parser) extractReservesFromValue(
	utxoValue []byte,
	assetA common.AssetClass,
	assetB common.AssetClass,
) (uint64, uint64, error) {
	// Parse the UTXO output CBOR using the generic decoder
	// This handles all eras (Mary, Alonzo, Babbage, Conway)
	txOut, err := ledger.NewTransactionOutputFromCbor(utxoValue)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to decode UTXO output: %w", err)
	}

	// Extract reserve for AssetA
	reserveA, err := p.getAssetAmount(
		txOut,
		assetA.PolicyId,
		assetA.Name,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get AssetA amount: %w", err)
	}

	// Extract reserve for AssetB
	reserveB, err := p.getAssetAmount(
		txOut,
		assetB.PolicyId,
		assetB.Name,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get AssetB amount: %w", err)
	}

	return reserveA, reserveB, nil
}

// getAssetAmount extracts the amount of a specific asset from a transaction output
func (p *Parser) getAssetAmount(
	txOut lcommon.TransactionOutput,
	policyId []byte,
	assetName []byte,
) (uint64, error) {
	// Check if this is ADA (empty policy ID and empty asset name)
	if len(policyId) == 0 {
		if len(assetName) != 0 {
			return 0, fmt.Errorf(
				"malformed asset: empty policyId with non-empty assetName %x",
				assetName,
			)
		}
		amount := txOut.Amount()
		return amount.Uint64(), nil
	}

	// Get native assets
	assets := txOut.Assets()
	if assets == nil {
		return 0, fmt.Errorf(
			"no native assets in UTXO for policy %x",
			policyId,
		)
	}

	// Convert policy ID to Blake2b224
	var policyHash lcommon.Blake2b224
	if len(policyId) != len(policyHash) {
		return 0, fmt.Errorf(
			"invalid policy ID length: expected %d, got %d",
			len(policyHash),
			len(policyId),
		)
	}
	copy(policyHash[:], policyId)

	// Look up the asset amount
	// The Asset method returns the amount for the given policy and asset name
	for _, policy := range assets.Policies() {
		if policy == policyHash {
			for _, name := range assets.Assets(policy) {
				if bytes.Equal(name, assetName) {
					amount := assets.Asset(policy, name)
					return amount.Uint64(), nil
				}
			}
		}
	}

	return 0, fmt.Errorf(
		"asset not found: policy=%x, name=%x",
		policyId,
		assetName,
	)
}

// GeneratePoolIdentId generates a unique pool ID from a pool identifier
func GeneratePoolIdentId(identifier []byte) (string, error) {
	if len(identifier) != V1PoolIdentLength {
		return "", fmt.Errorf(
			"expected %d-byte identifier, got %d bytes",
			V1PoolIdentLength,
			len(identifier),
		)
	}
	return fmt.Sprintf("sundaeswap_%s", hex.EncodeToString(identifier)), nil
}

// GeneratePoolId generates a unique pool ID from asset pair
func GeneratePoolId(policyA, nameA, policyB, nameB []byte) string {
	return fmt.Sprintf(
		"sundaeswap_%s.%s_%s.%s",
		hex.EncodeToString(policyA),
		hex.EncodeToString(nameA),
		hex.EncodeToString(policyB),
		hex.EncodeToString(nameB),
	)
}
