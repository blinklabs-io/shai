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
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger"
	ledger_common "github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/blinklabs-io/shai/internal/config"
	"github.com/blinklabs-io/shai/internal/indexer"
	"github.com/blinklabs-io/shai/internal/logging"
)

const (
	subscriberBufferSize           = 100
	dropLogSampleRate              = 100
	defaultPoolActivityWindowSlots = 86_400
)

// CDPParser parses synthetics/CDP datums that are tracked separately from AMM
// pool states.
type CDPParser interface {
	Protocol() string
	ParseCDPDatum(
		datum []byte,
		txHash string,
		txIndex uint32,
		slot uint64,
		timestamp time.Time,
	) (*CDPState, error)
	CDPIdForOutput(txHash string, txIndex uint32) string
}

// Oracle tracks pool states from on-chain data
type Oracle struct {
	idx                   *indexer.Indexer
	profile               *config.Profile
	parser                PoolParser
	pools                 map[string]*PoolState
	poolsMu               sync.RWMutex
	cdps                  map[string]*CDPState
	cdpsMu                sync.RWMutex
	poolAddresses         map[string]struct{} // Set for O(1) lookup
	cdpPaymentCredentials map[string]struct{}
	// cdpNFTPolicy is the minting policy of the per-position pointer NFT a
	// genuine CDP UTxO carries, when the profile declares one.
	cdpNFTPolicy *ledger_common.Blake2b224
	storage      *OracleStorage
	stopChan     chan struct{}
	subscribers  []chan *PriceUpdate
	subMu        sync.RWMutex
	stopped      bool
	dropCount    atomic.Uint64
	mempoolMgr   *MempoolStateManager
	activity     *ActivityTracker
}

// New creates a new Oracle instance
func New(
	idx *indexer.Indexer,
	profile *config.Profile,
	parser PoolParser,
) *Oracle {
	activity, err := NewActivityTracker(defaultPoolActivityWindowSlots)
	if err != nil {
		panic(err)
	}
	o := &Oracle{
		idx:                   idx,
		profile:               profile,
		parser:                parser,
		pools:                 make(map[string]*PoolState),
		cdps:                  make(map[string]*CDPState),
		poolAddresses:         make(map[string]struct{}),
		cdpPaymentCredentials: make(map[string]struct{}),
		stopChan:              make(chan struct{}),
		mempoolMgr:            NewMempoolStateManager(),
		activity:              activity,
	}

	o.addProfileAddresses()

	return o
}

func (o *Oracle) addProfileAddresses() {
	switch profileConfig := o.profile.Config.(type) {
	case config.OracleProfileConfig:
		o.addPoolAddresses(profileConfig.PoolAddresses)
	case config.SyntheticsProfileConfig:
		o.addPoolAddresses(profileConfig.CDPAddresses)
		for _, credential := range profileConfig.CDPPaymentCredentials {
			o.cdpPaymentCredentials[credential] = struct{}{}
		}
		if profileConfig.CDPNFTPolicy != "" {
			policy, err := hex.DecodeString(profileConfig.CDPNFTPolicy)
			if err != nil || len(policy) != ledger_common.Blake2b224Size {
				panic(fmt.Sprintf(
					"profile %s declares an invalid CDP NFT policy %q",
					o.profile.Name,
					profileConfig.CDPNFTPolicy,
				))
			}
			policyId := ledger_common.NewBlake2b224(policy)
			o.cdpNFTPolicy = &policyId
		}
	case config.BondsProfileConfig:
		o.addPoolAddresses(profileConfig.BondAddresses)
		o.addPoolAddresses(profileConfig.OADAAddresses)
	}
}

func (o *Oracle) addPoolAddresses(addresses []config.ProfileConfigAddress) {
	for _, addr := range addresses {
		o.poolAddresses[addr.Address] = struct{}{}
	}
}

// Start begins tracking pool states
func (o *Oracle) Start() error {
	logger := logging.GetLogger()

	// Initialize storage
	var err error
	o.storage, err = NewOracleStorage()
	if err != nil {
		return err
	}

	// Load persisted pool and activity states.
	if err := o.loadPersistedStates(); err != nil {
		closeErr := o.storage.Close()
		o.storage = nil
		return errors.Join(
			fmt.Errorf("failed to load persisted oracle states: %w", err),
			closeErr,
		)
	}

	// Register event handler with indexer
	o.idx.AddEventFunc(o.HandleChainsyncEvent)

	logger.Info(
		"Oracle started",
		"profile", o.profile.Name,
		"protocol", o.parser.Protocol(),
		"addresses", len(o.poolAddresses),
	)

	return nil
}

// Stop stops the oracle
func (o *Oracle) Stop() {
	o.subMu.Lock()
	if o.stopped {
		o.subMu.Unlock()
		return
	}
	o.stopped = true
	for _, ch := range o.subscribers {
		close(ch)
	}
	o.subscribers = nil
	o.subMu.Unlock()

	close(o.stopChan)
	if o.storage != nil {
		if err := o.storage.Close(); err != nil {
			logger := logging.GetLogger()
			logger.Error("failed to close oracle storage", "error", err)
		}
	}
}

// Subscribe returns a receive-only channel that receives price updates.
// The caller should call Unsubscribe when done to prevent leaks.
func (o *Oracle) Subscribe() <-chan *PriceUpdate {
	o.subMu.Lock()
	defer o.subMu.Unlock()

	ch := make(chan *PriceUpdate, subscriberBufferSize)
	if o.stopped {
		close(ch)
		return ch
	}
	o.subscribers = append(o.subscribers, ch)
	return ch
}

// Unsubscribe removes a subscriber channel.
func (o *Oracle) Unsubscribe(ch <-chan *PriceUpdate) {
	o.subMu.Lock()
	defer o.subMu.Unlock()

	for i, sub := range o.subscribers {
		if (<-chan *PriceUpdate)(sub) == ch {
			o.subscribers = append(o.subscribers[:i], o.subscribers[i+1:]...)
			close(sub)
			return
		}
	}
}

// notifySubscribers sends a price update to all subscribers.
func (o *Oracle) notifySubscribers(state *PoolState, prevPrice float64) {
	update := NewPriceUpdate(state, prevPrice)
	if update == nil {
		return
	}
	logger := logging.GetLogger()

	o.subMu.RLock()
	defer o.subMu.RUnlock()

	for i, ch := range o.subscribers {
		updateCopy := clonePriceUpdate(update)
		select {
		case ch <- updateCopy:
		default:
			// Subscriber channel is full. Drop oldest buffered update and try
			// to enqueue the newest one so slow subscribers receive fresher data.
			select {
			case <-ch:
				o.recordDrop(logger, i, updateCopy)
			default:
			}
			select {
			case ch <- updateCopy:
			default:
				o.recordDrop(logger, i, updateCopy)
			}
		}
	}
}

func clonePriceUpdate(update *PriceUpdate) *PriceUpdate {
	if update == nil {
		return nil
	}
	copy := *update
	return &copy
}

func (o *Oracle) recordDrop(
	logger *slog.Logger,
	subscriberIndex int,
	update *PriceUpdate,
) {
	drops := o.dropCount.Add(1)
	if drops == 1 || drops%dropLogSampleRate == 0 {
		logger.Debug(
			"oracle subscriber update dropped",
			"subscriberIndex", subscriberIndex,
			"updateType", "price_update",
			"poolId", update.PoolId,
			"drops", drops,
		)
	}
}

// DroppedNotifications returns the total number of subscriber updates dropped.
func (o *Oracle) DroppedNotifications() uint64 {
	return o.dropCount.Load()
}

// HandleChainsyncEvent processes chain sync events
func (o *Oracle) HandleChainsyncEvent(evt event.Event) error {
	switch payload := evt.Payload.(type) {
	case event.TransactionEvent:
		return o.handleTransaction(evt, payload)
	case event.RollbackEvent:
		return o.handleRollback(payload)
	}
	return nil
}

// handleTransaction processes a transaction event
func (o *Oracle) handleTransaction(
	evt event.Event,
	txEvt event.TransactionEvent,
) error {
	logger := logging.GetLogger()
	ctx, ok := evt.Context.(event.TransactionContext)
	if !ok {
		logger.Error(
			"unexpected event context type",
			"expected", "event.TransactionContext",
			"got", fmt.Sprintf("%T", evt.Context),
		)
		return nil
	}
	cfg := config.GetConfig()
	cdpParser, hasCDPParser := o.parser.(CDPParser)
	if hasCDPParser && o.isSyntheticsProfile() {
		return o.handleCDPTransaction(
			logger,
			cdpParser,
			cfg.Network,
			txEvt.BlockHash,
			ctx,
			txEvt,
		)
	}

	// Check for tracked UTxOs at monitored addresses.
	produced, err := producedUTXOs(txEvt, ctx.TransactionHash)
	if err != nil {
		return err
	}
	for _, utxo := range produced {
		addr := utxo.Output.Address().String()
		if !o.isPoolAddress(addr) {
			continue
		}
		if utxo.Output.Datum() == nil {
			continue
		}

		// Parse the pool state using the protocol-specific parser
		state, err := o.parser.ParsePoolDatum(
			utxo.Output.Datum().Cbor(),
			utxo.Output.Cbor(),
			ctx.TransactionHash,
			utxo.Id.Index(),
			ctx.SlotNumber,
			time.Now(),
		)
		if err != nil {
			// Not a valid pool datum for this protocol
			continue
		}
		if state == nil {
			continue
		}

		// Set metadata
		state.Network = cfg.Network
		state.BlockHash = txEvt.BlockHash
		state.UpdatedAt = time.Now()

		// Update pool state
		o.poolsMu.Lock()
		var (
			prevPrice float64
			prevState *PoolState
		)
		if prev, ok := o.pools[state.PoolId]; ok {
			prevPrice = prev.PriceXY()
			prevState = prev
		}
		var transition *SwapTransition
		if o.activity != nil {
			swap, recorded, err := o.activity.ObserveTransition(
				prevState,
				state,
			)
			if err != nil {
				o.poolsMu.Unlock()
				return fmt.Errorf(
					"failed to record activity for pool %s: %w",
					state.PoolId,
					err,
				)
			}
			if recorded {
				transition = &swap
			}
		}
		o.pools[state.PoolId] = state
		o.poolsMu.Unlock()

		// Persist the pool and its inferred activity atomically.
		var persistErr error
		if o.activity == nil {
			persistErr = o.storage.SavePoolState(state)
		} else {
			persistErr = o.storage.SavePoolStateAndActivity(
				state,
				transition,
				o.activity.WindowSlots(),
			)
		}
		if persistErr != nil {
			return fmt.Errorf(
				"failed to persist pool %s: %w",
				state.PoolId,
				persistErr,
			)
		}

		// Publish the confirmed state only after its durable write succeeds.
		o.mempoolMgr.UpdateConfirmedState(state.PoolId, state)
		o.notifySubscribers(state, prevPrice)

		logger.Debug(
			"pool state updated",
			"poolId", state.PoolId,
			"protocol", state.Protocol,
			"priceXY", state.PriceXY(),
			"slot", state.Slot,
		)
	}

	return nil
}

func (o *Oracle) handleCDPTransaction(
	logger *slog.Logger,
	parser CDPParser,
	network string,
	blockHash string,
	ctx event.TransactionContext,
	txEvt event.TransactionEvent,
) error {
	now := time.Now()
	produced := make([]*CDPState, 0)
	producedOutputs, err := producedUTXOs(txEvt, ctx.TransactionHash)
	if err != nil {
		return err
	}
	for _, utxo := range producedOutputs {
		if !o.isPoolAddress(utxo.Output.Address().String()) {
			continue
		}
		// A script address can be paid to by anyone, so the pointer NFT the
		// output carries is what separates a real position from an
		// arbitrary UTxO parked at the CDP script's payment credential.
		if !o.hasCDPNFT(utxo.Output) {
			logger.Warn(
				"skipping CDP address output without its pointer NFT",
				"txHash", ctx.TransactionHash,
				"outputIndex", utxo.Id.Index(),
			)
			continue
		}
		datum := utxo.Output.Datum()
		if datum == nil {
			continue
		}
		state, err := parser.ParseCDPDatum(
			datum.Cbor(),
			ctx.TransactionHash,
			utxo.Id.Index(),
			ctx.SlotNumber,
			now,
		)
		if err != nil {
			logger.Debug(
				"skipping invalid CDP datum",
				"error", err,
				"txHash", ctx.TransactionHash,
				"outputIndex", utxo.Id.Index(),
			)
			continue
		}
		if state == nil {
			continue
		}
		state.Network = network
		state.Protocol = parser.Protocol()
		state.BlockHash = blockHash
		state.UpdatedAt = now
		produced = append(produced, state)
	}

	o.cdpsMu.Lock()
	defer o.cdpsMu.Unlock()
	if o.cdps == nil {
		o.cdps = make(map[string]*CDPState)
	}
	spent := make([]*CDPState, 0)
	spentIds := make(map[string]struct{})
	for _, input := range transactionInputs(txEvt) {
		cdpId := parser.CDPIdForOutput(input.Id().String(), input.Index())
		if _, seen := spentIds[cdpId]; seen {
			continue
		}
		state, ok := o.cdps[cdpId]
		if !ok {
			continue
		}
		spent = append(spent, state)
		spentIds[cdpId] = struct{}{}
	}
	if len(spent) == 0 && len(produced) == 0 {
		return nil
	}
	if o.storage == nil {
		return errors.New("oracle storage is required for CDP transaction")
	}
	applied, err := o.storage.ApplyCDPTransaction(cdpUndoRecord{
		Network:         network,
		Protocol:        parser.Protocol(),
		TransactionHash: ctx.TransactionHash,
		TransactionIdx:  ctx.TransactionIdx,
		Slot:            ctx.SlotNumber,
		Spent:           spent,
	}, produced)
	if err != nil {
		return fmt.Errorf("failed to persist CDP transaction: %w", err)
	}
	if !applied {
		return nil
	}
	for _, state := range spent {
		delete(o.cdps, state.CDPId)
	}
	for _, state := range produced {
		o.cdps[state.CDPId] = state
	}
	return nil
}

// hasCDPNFT reports whether the output carries the profile's per-position
// pointer NFT: a single token of quantity one, with an empty asset name,
// under the declared policy. A profile that declares no policy accepts any
// output at a CDP address.
func (o *Oracle) hasCDPNFT(output ledger.TransactionOutput) bool {
	if o.cdpNFTPolicy == nil {
		return true
	}
	assets := output.Assets()
	if assets == nil {
		return false
	}
	amount := assets.Asset(*o.cdpNFTPolicy, nil)
	return amount != nil && amount.Cmp(big.NewInt(1)) == 0
}

func (o *Oracle) isSyntheticsProfile() bool {
	return o.profile != nil && o.profile.Type == config.ProfileTypeSynthetics
}

func transactionInputs(txEvt event.TransactionEvent) []ledger.TransactionInput {
	// Transaction.Consumed() honours phase-2 validity: an invalid transaction
	// consumes only its collateral. TransactionEvent.Inputs lists the regular
	// inputs regardless of validity, so it is only a fallback.
	if txEvt.Transaction != nil {
		return txEvt.Transaction.Consumed()
	}
	return txEvt.Inputs
}

func producedUTXOs(
	txEvt event.TransactionEvent,
	txHash string,
) ([]ledger.Utxo, error) {
	if txEvt.Transaction != nil {
		return txEvt.Transaction.Produced(), nil
	}
	utxos := make([]ledger.Utxo, 0, len(txEvt.Outputs))
	for i, output := range txEvt.Outputs {
		input, err := shelley.NewShelleyTransactionInput(txHash, i)
		if err != nil {
			return nil, fmt.Errorf("build input for output %d: %w", i, err)
		}
		utxos = append(utxos, ledger.Utxo{Id: input, Output: output})
	}
	return utxos, nil
}

// handleRollback processes a rollback event by invalidating pool states that
// were recorded after the rollback slot. The rollback point is the new chain
// tip, so its own block stays valid and is never redelivered.
func (o *Oracle) handleRollback(evt event.RollbackEvent) error {
	logger := logging.GetLogger()
	logger.Warn(
		"rollback detected in oracle",
		"slot", evt.SlotNumber,
		"blockHash", evt.BlockHash,
	)
	firstInvalidSlot := firstRolledBackSlot(evt.SlotNumber)
	network := config.GetConfig().Network
	protocol := o.protocol()

	var errs []error
	if o.storage != nil {
		pendingSlot, err := o.storage.beginRollback(
			network,
			protocol,
			firstInvalidSlot,
		)
		if err != nil {
			errs = append(errs, err)
		} else {
			firstInvalidSlot = pendingSlot
		}
	}

	// Collect pool IDs to invalidate (states after the rollback slot)
	o.poolsMu.Lock()
	var toDelete []*PoolState
	for _, state := range o.pools {
		if state.Slot >= firstInvalidSlot {
			toDelete = append(toDelete, state)
		}
	}

	// Remove from in-memory map
	for _, state := range toDelete {
		delete(o.pools, state.PoolId)
	}
	o.poolsMu.Unlock()

	// The durable rollback runs first, and runs whether or not this oracle
	// tracks activity in memory. Dropping the reorged swaps from memory while
	// they survive on disk would let a restart restore and count them again,
	// and persisted swaps have to be removed even when no tracker is attached.
	activityRolledBack := true
	if o.storage != nil {
		if err := o.storage.RollbackActivity(firstInvalidSlot); err != nil {
			logger.Error(
				"failed to roll back persisted pool activity",
				"error", err,
				"firstInvalidSlot", firstInvalidSlot,
			)
			errs = append(
				errs,
				fmt.Errorf("rollback pool activity: %w", err),
			)
			activityRolledBack = false
		}
	}
	if o.activity != nil && activityRolledBack {
		o.activity.Rollback(firstInvalidSlot)
	}

	// Invalidate mempool tracking for rolled-back pools. Otherwise the reorged
	// confirmed state stays visible to consumers and seeds future pending-tx
	// delta calculations with stale data.
	for _, state := range toDelete {
		o.mempoolMgr.RemovePoolState(state.PoolId)
	}

	// Delete from persistent storage
	for _, state := range toDelete {
		if err := o.storage.DeletePoolState(state); err != nil {
			logger.Error(
				"failed to delete rolled-back pool state",
				"error", err,
				"poolId", state.PoolId,
				"slot", state.Slot,
			)
			errs = append(
				errs,
				fmt.Errorf("delete rolled-back pool %s: %w", state.PoolId, err),
			)
		} else {
			logger.Info(
				"invalidated pool state due to rollback",
				"poolId", state.PoolId,
				"slot", state.Slot,
				"rollbackSlot", evt.SlotNumber,
			)
		}
	}
	if parser, ok := o.parser.(CDPParser); ok && o.isSyntheticsProfile() {
		states, err := o.storage.RollbackCDPStates(
			network,
			parser.Protocol(),
			firstInvalidSlot,
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("rollback CDP states: %w", err))
		} else {
			o.replaceCDPStates(network, parser.Protocol(), states)
		}
	}

	// The marker stays when any step failed, so the next start completes the
	// rollback before loading state.
	if len(errs) == 0 && o.storage != nil {
		if err := o.storage.completeRollback(
			network,
			protocol,
			firstInvalidSlot,
		); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf(
			"failed to persist oracle rollback: %w",
			errors.Join(errs...),
		)
	}

	return nil
}

// firstRolledBackSlot returns the first slot invalidated by a chain-sync
// rollback. A rollback point is the consumer's new chain tip: that block is
// still on the chain and is not redelivered on the following roll-forward, so
// discarding it would drop confirmed history permanently.
func firstRolledBackSlot(slot uint64) uint64 {
	if slot == math.MaxUint64 {
		return slot
	}
	return slot + 1
}

// isPoolAddress checks if an address is a monitored pool address
func (o *Oracle) isPoolAddress(addr string) bool {
	if _, ok := o.poolAddresses[addr]; ok {
		return true
	}
	if len(o.cdpPaymentCredentials) == 0 {
		return false
	}
	parsed, err := ledger_common.NewAddress(addr)
	if err != nil {
		return false
	}
	if parsed.Type()&ledger_common.AddressTypeScriptBit == 0 {
		return false
	}
	_, ok := o.cdpPaymentCredentials[parsed.PaymentKeyHash().String()]
	return ok
}

func (o *Oracle) replaceCDPStates(
	network string,
	protocol string,
	states []*CDPState,
) {
	o.cdpsMu.Lock()
	defer o.cdpsMu.Unlock()
	for id, state := range o.cdps {
		if state.Network == network && state.Protocol == protocol {
			delete(o.cdps, id)
		}
	}
	for _, state := range states {
		o.cdps[state.CDPId] = state
	}
}

func (o *Oracle) protocol() string {
	if o.parser == nil {
		return ""
	}
	return o.parser.Protocol()
}

// resumePendingRollback completes a rollback that was recorded but did not
// finish. Chain sync resumes from the rollback point and never redelivers the
// rollback, so without this the reorged states would be loaded as confirmed.
func (o *Oracle) resumePendingRollback() error {
	network := config.GetConfig().Network
	protocol := o.protocol()
	firstInvalidSlot, ok, err := o.storage.pendingRollback(network, protocol)
	if err != nil || !ok {
		return err
	}
	logging.GetLogger().Warn(
		"completing interrupted oracle rollback",
		"firstInvalidSlot", firstInvalidSlot,
	)
	if err := o.storage.RollbackActivity(firstInvalidSlot); err != nil {
		return fmt.Errorf("rollback pool activity: %w", err)
	}
	if err := o.storage.deletePoolStatesFromSlot(
		network,
		protocol,
		firstInvalidSlot,
	); err != nil {
		return err
	}
	if parser, ok := o.parser.(CDPParser); ok && o.isSyntheticsProfile() {
		if _, err := o.storage.RollbackCDPStates(
			network,
			parser.Protocol(),
			firstInvalidSlot,
		); err != nil {
			return fmt.Errorf("rollback CDP states: %w", err)
		}
	}
	return o.storage.completeRollback(network, protocol, firstInvalidSlot)
}

// loadPersistedStates loads oracle states from storage, first completing any
// interrupted rollback.
func (o *Oracle) loadPersistedStates() error {
	if err := o.resumePendingRollback(); err != nil {
		return fmt.Errorf("complete interrupted rollback: %w", err)
	}
	states, err := o.storage.LoadAllPoolStates()
	if err != nil {
		return err
	}
	cdpStates, err := o.storage.LoadAllCDPStates()
	if err != nil {
		return err
	}
	protocol := ""
	if o.parser != nil {
		protocol = o.parser.Protocol()
	}

	activityState, err := o.storage.LoadActivityState()
	if err != nil {
		return err
	}
	if o.activity == nil {
		o.activity, err = NewActivityTracker(
			defaultPoolActivityWindowSlots,
		)
		if err != nil {
			return err
		}
	}
	if activityState.WindowSlots != 0 {
		if err := o.activity.Restore(activityState); err != nil {
			return fmt.Errorf("failed to restore pool activity: %w", err)
		}
	}

	o.poolsMu.Lock()
	if o.pools == nil {
		o.pools = make(map[string]*PoolState)
	}
	loadedPools := make([]*PoolState, 0, len(states))
	for _, state := range states {
		if protocol != "" && state.Protocol != protocol {
			continue
		}
		o.pools[state.PoolId] = state
		loadedPools = append(loadedPools, state)
	}
	o.poolsMu.Unlock()

	o.cdpsMu.Lock()
	if o.cdps == nil {
		o.cdps = make(map[string]*CDPState)
	}
	loadedCDPs := 0
	for _, state := range cdpStates {
		if !o.isSyntheticsProfile() || state.Protocol != protocol {
			continue
		}
		o.cdps[state.CDPId] = state
		loadedCDPs++
	}
	o.cdpsMu.Unlock()

	if o.mempoolMgr == nil {
		o.mempoolMgr = NewMempoolStateManager()
	}
	for _, state := range loadedPools {
		o.mempoolMgr.UpdateConfirmedState(state.PoolId, state)
	}

	logger := logging.GetLogger()
	logger.Info(
		"loaded persisted oracle states",
		"pools", len(loadedPools),
		"cdps", loadedCDPs,
		"swaps", len(activityState.Swaps),
	)

	return nil
}

// GetPoolState returns the current state of a pool
func (o *Oracle) GetPoolState(poolId string) (*PoolState, bool) {
	o.poolsMu.RLock()
	defer o.poolsMu.RUnlock()

	state, ok := o.pools[poolId]
	return state, ok
}

// GetPoolVolume returns locally inferred, confirmed activity for a pool over
// the configured rolling slot window.
func (o *Oracle) GetPoolVolume(
	poolId string,
	atSlot uint64,
) (PoolVolume, bool, error) {
	state, ok := o.GetPoolState(poolId)
	if !ok || state == nil || o.activity == nil {
		return PoolVolume{}, false, nil
	}
	return o.activity.Volume(
		state.Network,
		state.Protocol,
		state.PoolId,
		atSlot,
	)
}

// GetAllPools returns all tracked pool states
func (o *Oracle) GetAllPools() []*PoolState {
	o.poolsMu.RLock()
	defer o.poolsMu.RUnlock()

	pools := make([]*PoolState, 0, len(o.pools))
	for _, state := range o.pools {
		pools = append(pools, state)
	}
	return pools
}

// GetCDPState returns the current state of a CDP.
func (o *Oracle) GetCDPState(cdpId string) (*CDPState, bool) {
	o.cdpsMu.RLock()
	defer o.cdpsMu.RUnlock()

	state, ok := o.cdps[cdpId]
	return state, ok
}

// GetAllCDPs returns all tracked CDP states.
func (o *Oracle) GetAllCDPs() []*CDPState {
	o.cdpsMu.RLock()
	defer o.cdpsMu.RUnlock()

	cdps := make([]*CDPState, 0, len(o.cdps))
	for _, state := range o.cdps {
		cdps = append(cdps, state)
	}
	return cdps
}

// CDPCount returns the number of tracked CDPs.
func (o *Oracle) CDPCount() int {
	o.cdpsMu.RLock()
	defer o.cdpsMu.RUnlock()
	return len(o.cdps)
}

// PoolCount returns the number of tracked pools
func (o *Oracle) PoolCount() int {
	o.poolsMu.RLock()
	defer o.poolsMu.RUnlock()
	return len(o.pools)
}

// GetMempoolManager returns the mempool state manager.
func (o *Oracle) GetMempoolManager() *MempoolStateManager { return o.mempoolMgr }

// GetPrice returns the price of assetX in terms of assetY for a pool
func (o *Oracle) GetPrice(poolId string) (float64, bool) {
	o.poolsMu.RLock()
	defer o.poolsMu.RUnlock()

	if state, ok := o.pools[poolId]; ok {
		return state.PriceXY(), true
	}
	return 0, false
}
