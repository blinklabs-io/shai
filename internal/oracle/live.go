// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package oracle

import (
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/shai/internal/config"
)

const (
	maxBlockAge = 3 * time.Minute
	maxPoolAge  = 30 * time.Minute
)

// LiveFeed retains only recent, confirmed Mainnet pool outputs. The normal
// oracle's wallet, historical positions and activity database are not involved.
type LiveFeed struct {
	mu       sync.Mutex
	tip      time.Time
	tipHash  string
	oracles  []*Oracle
	byOutput map[poolOutput]*PoolState
}

type poolOutput struct {
	hash  string
	index uint32
}

func outputOf(state *PoolState) poolOutput {
	return poolOutput{state.TxHash, state.TxIndex}
}

// NewLiveFeed accepts only the two Mainnet pool profiles with supported
// authentication assets. An empty or mixed list must never start a matcher.
func NewLiveFeed(profiles []config.Profile) (*LiveFeed, error) {
	f := &LiveFeed{byOutput: make(map[poolOutput]*PoolState)}
	seen := make(map[string]bool)
	for _, profile := range profiles {
		var parser PoolParser
		switch profile.Name {
		case "minswap-v2":
			parser = NewMinswapV2Parser()
		case "sundaeswap-v3":
			parser = NewSundaeSwapV3Parser()
		default:
			return nil, fmt.Errorf("unsupported live profile %q", profile.Name)
		}
		if profile.Type != config.ProfileTypeOracle || seen[profile.Name] {
			return nil, fmt.Errorf("invalid live profile %q", profile.Name)
		}
		seen[profile.Name] = true
		f.oracles = append(f.oracles, New(nil, &profile, parser))
	}
	if len(f.oracles) == 0 {
		return nil, fmt.Errorf("at least one live pool profile is required")
	}
	return f, nil
}

// Reset discards values from the previous connection. Starting again at the
// tip cannot prove that an old pool output was not spent during the gap.
func (f *LiveFeed) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tip = time.Time{}
	f.tipHash = ""
	f.prune(time.Now(), 0, "")
}

func (f *LiveFeed) prune(now time.Time, slot uint64, hash string) {
	for _, o := range f.oracles {
		o.poolsMu.Lock()
		for id, state := range o.pools {
			// Competing blocks can have the same slot.
			wrongFork := state.Slot == slot && state.BlockHash != hash
			if wrongFork || state.Slot > slot ||
				now.Sub(state.Timestamp) > maxPoolAge {
				delete(f.byOutput, outputOf(state))
				delete(o.pools, id)
			}
		}
		o.poolsMu.Unlock()
	}
}

// Mainnet's Shelley era started at slot 4492800. Use chain time, never the
// local receipt time, so a lagging upstream cannot refresh stale quotes.
func mainnetTime(slot uint64) time.Time {
	if slot < 4492800 || slot >= 1<<40 {
		return time.Time{}
	}
	return time.Unix(1596059091+int64(slot-4492800), 0).UTC()
}

func recent(t, now time.Time) bool {
	age := now.Sub(t)
	return age >= -5*time.Second && age <= maxBlockAge
}

// Observe applies confirmed events in ChainSync order.
func (f *LiveFeed) Observe(evt event.Event) error {
	return f.observe(evt, time.Now())
}

func (f *LiveFeed) observe(evt event.Event, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch tx := evt.Payload.(type) {
	case event.RollbackEvent:
		f.prune(now, tx.SlotNumber, tx.BlockHash)
		f.tip = time.Time{}
		f.tipHash = ""
	case event.BlockEvent:
		ctx, ok := evt.Context.(event.BlockContext)
		if !ok || ctx.NetworkMagic != 764824073 {
			return nil
		}
		f.tip = mainnetTime(ctx.SlotNumber)
		f.tipHash = tx.BlockHash
		if recent(f.tip, now) {
			f.prune(now, ctx.SlotNumber, tx.BlockHash)
		} else {
			f.prune(now, 0, "")
		}
	case event.TransactionEvent:
		ctx, ok := evt.Context.(event.TransactionContext)
		if !ok || ctx.NetworkMagic != 764824073 || (tx.Transaction != nil && !tx.Transaction.IsValid()) {
			return nil
		}
		at := mainnetTime(ctx.SlotNumber)
		if f.tip.IsZero() || !at.Equal(f.tip) || tx.BlockHash != f.tipHash {
			return nil
		}
		// A block can age out while processing its transactions. Its
		// inputs remain spent even when the replacement quote is too old.
		if !recent(at, now) {
			f.retireInputs(tx.Inputs)
			return nil
		}
		return f.applyTransaction(ctx, tx, at, now)
	}
	return nil
}

func (f *LiveFeed) applyTransaction(
	ctx event.TransactionContext,
	tx event.TransactionEvent,
	at, now time.Time,
) error {
	outputs, err := producedUTXOs(tx, ctx.TransactionHash)
	if err != nil {
		return err
	}
	for _, out := range outputs {
		if out.Output == nil || out.Output.Datum() == nil ||
			out.Output.Assets() == nil {
			continue
		}
		addr := out.Output.Address().String()
		for _, o := range f.oracles {
			if o.isPoolAddress(addr) {
				f.applyLiveOutput(o, out, ctx, tx.BlockHash, at, now)
			}
		}
	}
	f.retireInputs(tx.Inputs)
	return nil
}

func (f *LiveFeed) retireInputs(inputs []ledger.TransactionInput) {
	// Replacements have already retired their old output. A spend left
	// in the index closed a pool or produced an unusable successor.
	for _, in := range inputs {
		if in == nil {
			continue
		}
		key := poolOutput{in.Id().String(), in.Index()}
		if old := f.byOutput[key]; old != nil {
			delete(f.byOutput, key)
			for _, o := range f.oracles {
				o.poolsMu.Lock()
				if o.pools[old.PoolId] == old {
					delete(o.pools, old.PoolId)
				}
				o.poolsMu.Unlock()
			}
		}
	}
}

func (f *LiveFeed) applyLiveOutput(
	o *Oracle,
	out ledger.Utxo,
	ctx event.TransactionContext,
	blockHash string,
	at, now time.Time,
) {
	state, err := o.parser.ParsePoolDatum(
		out.Output.Datum().Cbor(), out.Output.Cbor(),
		ctx.TransactionHash, out.Id.Index(), ctx.SlotNumber, at,
	)
	if err != nil || state == nil || state.AssetX.Amount == 0 ||
		state.AssetY.Amount == 0 ||
		!authenticPool(out, state) {
		return
	}
	state.Network = "mainnet"
	state.BlockHash = blockHash
	state.UpdatedAt = now
	o.poolsMu.Lock()
	old := o.pools[state.PoolId]
	o.pools[state.PoolId] = state
	o.poolsMu.Unlock()
	var prev float64
	if old != nil {
		delete(f.byOutput, outputOf(old))
		prev = old.PriceXY()
	}
	f.byOutput[outputOf(state)] = state
	o.notifySubscribers(state, prev)
}

// Anyone can send a plausible datum to a script address. Require the DEX's
// pool authentication token, including the exact V3 pool identifier.
func authenticPool(out ledger.Utxo, state *PoolState) bool {
	var policy, name string
	switch state.Protocol {
	case "minswap-v2":
		policy = "f5808c2c990d86da54bfc97d89cee6efa20cd8461616359478d96b4c"
		name = "4d5350"
	case "sundaeswap-v3":
		if len(state.PoolId) != 56 {
			return false
		}
		policy = "e0302560ced2fdcbfcb2602697df970cd0d6a38f94b32703f51c312b"
		name = "000de140" + state.PoolId
	default:
		return false
	}
	token, err := hex.DecodeString(name)
	if err != nil {
		return false
	}
	policyID, err := hex.DecodeString(policy)
	if err != nil {
		return false
	}
	amount := out.Output.Assets().Asset(common.NewBlake2b224(policyID), token)
	return amount != nil && amount.IsUint64() && amount.Uint64() == 1
}

// Handler serves the existing oracle contract. Readiness means fresh blocks,
// not that every pool has traded since subscription.
func (f *LiveFeed) Handler() (http.Handler, func()) {
	api := NewMultiOracleAPI(f.oracles)
	mux := http.NewServeMux()
	api.RegisterHandlers(mux)
	mux.HandleFunc(
		"GET /readyz",
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		now := time.Now()
		ready := recent(f.tip, now)
		if ready {
			f.prune(now, math.MaxUint64, "")
		}
		f.mu.Unlock()
		if !ready {
			http.Error(
				w,
				"waiting for current Mainnet blocks",
				http.StatusServiceUnavailable,
			)
			return
		}
		mux.ServeHTTP(w, r)
	}), api.Stop
}
