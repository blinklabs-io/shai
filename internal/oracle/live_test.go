// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package oracle

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/blinklabs-io/shai/internal/config"
	"github.com/stretchr/testify/require"
)

func liveOutput(t *testing.T, profile string) ledger.TransactionOutput {
	t.Helper()
	data, err := os.ReadFile("../../dex/testdata/" + profile + "-mainnet.hex")
	require.NoError(t, err)
	raw, err := hex.DecodeString(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	output, err := ledger.NewTransactionOutputFromCbor(raw)
	require.NoError(t, err)
	return output
}

func TestLivePoolLifecycle(t *testing.T) {
	profiles := config.Profiles["mainnet"]
	feed, err := NewLiveFeed(
		[]config.Profile{profiles["minswap-v2"], profiles["sundaeswap-v3"]},
	)
	require.NoError(t, err)
	handler, stop := feed.Handler()
	defer stop()
	ready := func() int {
		w := httptest.NewRecorder()
		handler.ServeHTTP(
			w,
			httptest.NewRequest(http.MethodGet, "/readyz", nil),
		)
		return w.Code
	}
	require.Equal(t, http.StatusServiceUnavailable, ready())
	now := time.Now().UTC().Truncate(time.Second)
	slot := uint64(now.Unix() - 1591566291)
	block := func(slot uint64) event.Event {
		return event.Event{
			Context: event.BlockContext{
				NetworkMagic: 764824073,
				SlotNumber:   slot,
			},
			Payload: event.BlockEvent{},
		}
	}
	require.NoError(t, feed.Observe(block(slot)))
	require.Equal(t, http.StatusOK, ready())
	for _, o := range feed.oracles {
		require.Nil(t, o.storage)
		out := liveOutput(t, o.parser.Protocol())
		evt := event.Event{
			Context: event.TransactionContext{
				NetworkMagic:    764824073,
				SlotNumber:      slot,
				TransactionHash: strings.Repeat("f", 64),
			},
			Payload: event.TransactionEvent{
				Outputs: []ledger.TransactionOutput{out},
			},
		}
		require.NoError(t, feed.observe(evt, now.Add(maxBlockAge+time.Second)))
		require.Empty(t, o.GetAllPools())
		require.NoError(t, feed.observe(evt, now.Add(2*time.Second)))
		states := o.GetAllPools()
		require.Len(t, states, 1)
		require.Equal(t, now, states[0].Timestamp)
		require.Equal(t, "mainnet", states[0].Network)
		require.False(
			t,
			authenticPool(
				ledger.Utxo{Output: out},
				&PoolState{
					Protocol: "sundaeswap-v3",
					PoolId:   strings.Repeat("0", 56),
				},
			),
		)
	}
	require.NoError(
		t,
		feed.Observe(
			event.Event{Payload: event.RollbackEvent{SlotNumber: slot}},
		),
	)
	for _, o := range feed.oracles {
		require.Len(t, o.GetAllPools(), 1)
	}
	require.NoError(
		t,
		feed.Observe(
			event.Event{Payload: event.RollbackEvent{SlotNumber: slot - 1}},
		),
	)
	for _, o := range feed.oracles {
		require.Empty(t, o.GetAllPools())
	}
	require.Equal(t, http.StatusServiceUnavailable, ready())
	require.NoError(
		t,
		feed.Observe(block(slot-uint64(maxBlockAge/time.Second)-1)),
	)
	require.Equal(t, http.StatusServiceUnavailable, ready())
	require.NoError(t, feed.Observe(block(slot)))
	feed.Reset()
	require.Equal(t, http.StatusServiceUnavailable, ready())
}

func TestLiveRejectsMatchers(t *testing.T) {
	profiles := config.Profiles["mainnet"]
	for _, list := range [][]config.Profile{nil, {profiles["spectrum"]}, {profiles["minswap-v2"], profiles["spectrum"]}, {profiles["sundaeswap-v3"], profiles["sundaeswap-v3"]}} {
		_, err := NewLiveFeed(list)
		require.Error(t, err)
	}
}

func TestLiveSpentAndExpiredQuotes(t *testing.T) {
	feed, err := NewLiveFeed(
		[]config.Profile{config.Profiles["mainnet"]["minswap-v2"]},
	)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	slot := uint64(now.Unix() - 1591566291)
	observe := func(payload any, hash string) {
		t.Helper()
		require.NoError(t, feed.observe(event.Event{
			Context: event.TransactionContext{
				NetworkMagic:    764824073,
				SlotNumber:      slot,
				TransactionHash: hash,
			},
			Payload: payload,
		}, now))
	}
	block := func() {
		t.Helper()
		require.NoError(t, feed.observe(event.Event{
			Context: event.BlockContext{
				NetworkMagic: 764824073,
				SlotNumber:   slot,
			},
			Payload: event.BlockEvent{BlockHash: "canonical"},
		}, now))
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	tx := event.TransactionEvent{
		BlockHash: "canonical",
		Outputs:   []ledger.TransactionOutput{liveOutput(t, "minswap-v2")},
	}
	input := func(hash string) []ledger.TransactionInput {
		t.Helper()
		ref, err := shelley.NewShelleyTransactionInput(hash, 0)
		require.NoError(t, err)
		return []ledger.TransactionInput{ref}
	}
	pools := feed.oracles[0].GetAllPools
	observe(tx, first)
	require.Empty(t, pools(), "no pool before the matching block")
	block()
	fork := tx
	fork.BlockHash = "other"
	observe(fork, first)
	require.Empty(t, pools(), "different block at the same slot")
	observe(tx, first)
	require.Len(t, pools(), 1)
	require.NoError(
		t,
		feed.Observe(
			event.Event{
				Payload: event.RollbackEvent{
					SlotNumber: slot,
					BlockHash:  "other",
				},
			},
		),
	)
	require.Empty(t, pools(), "rollback to another block at the same slot")
	require.Empty(t, feed.byOutput)
	block()
	observe(tx, first)
	require.Len(t, pools(), 1)
	observe(
		event.TransactionEvent{
			BlockHash: "canonical",
			Inputs:    input(first),
			Outputs:   tx.Outputs,
		},
		second,
	)
	require.Len(t, pools(), 1)
	require.Equal(t, second, pools()[0].TxHash)
	observe(
		event.TransactionEvent{BlockHash: "canonical", Inputs: input(second)},
		strings.Repeat("c", 64),
	)
	require.Empty(t, pools(), "a spent output must not remain tradable")
	observe(tx, first)
	now = now.Add(maxPoolAge + time.Second)
	slot += uint64(maxPoolAge/time.Second) + 1
	block()
	require.Empty(t, pools(), "inactive quote")
	observe(tx, second)
	require.Len(t, pools(), 1)
	feed.Reset()
	require.Empty(t, pools())
	observe(tx, first)
	require.Empty(t, pools())
}

func TestLiveSpendAcrossFreshnessCutoff(t *testing.T) {
	feed, err := NewLiveFeed(
		[]config.Profile{config.Profiles["mainnet"]["minswap-v2"]},
	)
	require.NoError(t, err)
	handler, stop := feed.Handler()
	defer stop()
	now := time.Now().UTC().Truncate(time.Second)
	block := func(at, received time.Time) uint64 {
		t.Helper()
		slot := uint64(at.Unix() - 1591566291)
		require.NoError(t, feed.observe(event.Event{
			Context: event.BlockContext{
				NetworkMagic: 764824073,
				SlotNumber:   slot,
			},
			Payload: event.BlockEvent{BlockHash: "canonical"},
		}, received))
		return slot
	}
	output := liveOutput(t, "minswap-v2")
	first := strings.Repeat("a", 64)
	initial := now.Add(-4 * time.Minute)
	slot := block(initial, initial)
	require.NoError(t, feed.observe(event.Event{
		Context: event.TransactionContext{
			NetworkMagic:    764824073,
			SlotNumber:      slot,
			TransactionHash: first,
		},
		Payload: event.TransactionEvent{
			BlockHash: "canonical",
			Outputs:   []ledger.TransactionOutput{output},
		},
	}, initial))
	require.Len(t, feed.byOutput, 1)

	// The block is 179 seconds old on arrival and 181 at the spend.
	slot = block(now.Add(-maxBlockAge-time.Second), now.Add(-2*time.Second))
	ref, err := shelley.NewShelleyTransactionInput(first, 0)
	require.NoError(t, err)
	spend := event.TransactionEvent{
		BlockHash: "fork", Inputs: []ledger.TransactionInput{ref}, Outputs: []ledger.TransactionOutput{output},
	}
	ctx := event.TransactionContext{
		NetworkMagic:    764824073,
		SlotNumber:      slot,
		TransactionHash: strings.Repeat("b", 64),
	}
	require.NoError(
		t,
		feed.observe(event.Event{Context: ctx, Payload: spend}, now),
	)
	require.Len(
		t,
		feed.byOutput,
		1,
		"a different fork cannot retire this output",
	)
	spend.BlockHash = "canonical"
	require.NoError(
		t,
		feed.observe(event.Event{Context: ctx, Payload: spend}, now),
	)
	block(now, now)
	w := httptest.NewRecorder()
	handler.ServeHTTP(
		w,
		httptest.NewRequest(http.MethodGet, "/api/v1/pools", nil),
	)
	require.Equal(t, http.StatusOK, w.Code)
	var result struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Zero(t, result.Count, "spent quote reappeared after recovery")
	require.Empty(
		t,
		feed.oracles[0].GetAllPools(),
		"stale replacement must not be accepted",
	)
	require.Empty(t, feed.byOutput)
}
