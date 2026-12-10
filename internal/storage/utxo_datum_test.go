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

package storage

import (
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"
)

func TestUtxoDatumIsRemovedWithUtxo(t *testing.T) {
	store := openTWAPTestStorage(t, t.TempDir())
	txId := "9e0b60d328b5b2d5b2c4a5fbf33cfe72f261ed41374c61793631ebd1ac3d2fb0"
	datum := []byte{0xd8, 0x79, 0x80}
	require.NoError(t, store.AddUtxo("addr_test", txId, 0, []byte{0x80}))
	require.NoError(t, store.AddUtxoDatum(txId, 0, datum))

	got, err := store.GetUtxoDatum(txId + ".0")
	require.NoError(t, err)
	require.Equal(t, datum, got)

	require.NoError(t, store.RemoveUtxo(txId, 0))
	_, err = store.GetUtxoDatum(txId + ".0")
	require.ErrorIs(t, err, badger.ErrKeyNotFound)
}
