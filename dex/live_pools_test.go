// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package dex

import (
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/stretchr/testify/require"
)

func TestMainnetPoolOutputs(t *testing.T) {
	for _, tc := range []struct {
		parser          PoolParser
		id              string
		ada, token, fee uint64
	}{
		// Mainnet blocks 14360928 and 14360899, USDCx/ADA.
		{NewMinswapV2Parser(), "minswap_._1f3aec8bfe7ea4fe14c5f121e2a92e301afe414147860d557cac7e34.5553444378", 549_309_016_937, 68_830_125_736, 9880},
		{NewSundaeSwapV3Parser(), "bdf5e1ccc9aea3c8d587cc6b6fb74ea531538e96ab8cb7d56238698e", 1_686_830_904_616 - 3_870_216_000, 210_361_994_064, 9970},
	} {
		t.Run(tc.parser.Protocol(), func(t *testing.T) {
			data, err := os.ReadFile(
				"testdata/" + tc.parser.Protocol() + "-mainnet.hex",
			)
			require.NoError(t, err)
			raw, err := hex.DecodeString(strings.TrimSpace(string(data)))
			require.NoError(t, err)
			output, err := ledger.NewTransactionOutputFromCbor(raw)
			require.NoError(t, err)
			require.NotNil(t, output.Datum())
			state, err := tc.parser.ParsePoolDatum(
				output.Datum().Cbor(),
				raw,
				"tx",
				0,
				1,
				time.Now(),
			)
			require.NoError(t, err)
			require.Contains(
				t,
				PoolAddresses(tc.parser.Protocol()),
				output.Address().String(),
			)
			require.Equal(t, tc.id, state.PoolId)
			require.Equal(t, tc.ada, state.AssetX.Amount)
			require.Equal(t, tc.token, state.AssetY.Amount)
			require.Equal(t, tc.fee, state.FeeNum)
			require.Equal(t, uint64(10000), state.FeeDenom)
		})
	}
}
