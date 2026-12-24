# Shai

Shai is a Cardano Multi-DEX oracle and matcher bot. It monitors the blockchain for swap/deposit/redeem requests and executes matching transactions against liquidity pools. It also functions as an oracle, tracking pool state that can be served to other protocols.

## Features

- DEX Oracle: Real-time pool state tracking from on-chain data
- Multi-DEX Support: Minswap v1/v2, SundaeSwap v1/v3, Splash v1, WingRiders v2, VyFi, CSWAP
- Synthetics Oracles: Indigo and Butane CDP tracking
- Spectrum Batching: Matcher bot for Spectrum-compatible DEXs
- Mempool Monitoring: Track pending transactions for faster matching
- Cardano Node: Acts as both NtN (Node-to-Node) and NtC (Node-to-Client) peer
- Persistent Storage: BadgerDB for chain cursor and pool state

## Installation

### Prerequisites

- Go 1.26.12 or later
- Access to a Cardano node (for topology/peer connections)

### Build

```bash
# Build all binaries
make build

# Run tests
make test

# Format code
make format
```

This produces two binaries:
- `shai` - Main application
- `mk-script-address` - Utility for generating script addresses

## Configuration

Shai can be configured via YAML file, environment variables, or both.

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `CARDANO_TOPOLOGY` | Path to Cardano topology file | - |
| `DEBUG_PORT` | pprof debug server port (0 to disable) | `0` |
| `INDEXER_LIVE_ONLY` | Follow current Mainnet pools without wallet or submission | `false` |
| `INDEXER_SOCKET_PATH` | Upstream node Unix socket path | - |
| `INDEXER_TCP_ADDRESS` | Upstream node TCP address | - |
| `LOGGING_LEVEL` | Log level (`debug`, `info`, `warn`, `error`) | `info` |
| `MNEMONIC` | Wallet seed phrase (standard mode only) | Auto-generated |
| `NETWORK` | Cardano network (`mainnet`, `preprod`, `preview`) | `mainnet` |
| `ORACLE_API_ADDRESS` | Oracle listener. Live mode requires TLS or a loopback address such as `127.0.0.1:8090` | `:8090` |
| `PORT` | NtN listen port | `3000` |
| `PORT_NTC` | NtC listen port | `3099` |
| `PROFILES` | Comma-separated list of profiles to enable | `spectrum,teddyswap` |
| `STORAGE_DIR` | BadgerDB storage location | `./.shai` |
| `SUBMIT_URL` | Transaction submission API URL | - |

### YAML Configuration

```yaml
network: mainnet
profiles:
  - minswap-v1
  - minswap-v2
  - sundaeswap-v1
  - sundaeswap-v3
  - splash-v1
  - wingriders-v2
  - vyfi

logging:
  level: info

storage:
  dir: ./.shai

indexer:
  address: "localhost:3001"
  # socketPath: /path/to/node.socket

topology:
  configFile: /path/to/topology.json

wallet:
  mnemonic: "your seed phrase here"
```

### Available Profiles

Oracle profiles (price tracking):
- `minswap-v1` - Minswap V1 pools (legacy)
- `minswap-v2` - Minswap V2 pools
- `sundaeswap-v1` - SundaeSwap V1 pools (legacy)
- `sundaeswap-v3` - SundaeSwap V3 pools
- `splash-v1` - Splash (formerly Spectrum) pools
- `wingriders-v2` - WingRiders V2 pools
- `vyfi` - VyFi pools
- `cswap` - CSWAP pools

Order-book profiles (order state tracking):
- `geniusyield-orderbook` - Genius Yield partial orders. Orders are located by
  the order script's payment credential, because each maker's order sits at a
  base address that adds the maker's own staking credential. Order state is served
  from `GET /api/v1/orders` and `GET /api/v1/orders/{orderId}`; it is not
  published as pool state, since a resting order locks only the offered asset
  and has no second reserve.

`GET /api/v1/orders` returns orders in a stable order, with 50 entries by
default. The `limit` query parameter accepts values from 1 through 200. When a
response includes `nextCursor`, pass it unchanged as the `cursor` query
parameter to read the next page. The optional `protocol` filter must remain the
same across a cursor sequence. `count` is the number of orders in the current
page.

Synthetics profiles (CDP tracking):
- `indigo` - Indigo CDPs
- `butane` - Butane V1 CDPs on mainnet

The Butane profile follows the deployed `pointers.spend` payment credential,
so it tracks CDPs across their owner-selected staking credentials. Its datum
and script identifiers come from the
[Butane V1 deployment blueprint](https://github.com/butaneprotocol/butane-deployments/blob/12504bb111b11ec5d51c4176aaa29fd7763c966d/butane-v1-deployed.json).

Synthetics storage keeps one rollback journal record per confirmed transaction
that creates or spends a tracked CDP. Each record contains the complete state
of every spent CDP and the IDs of produced CDPs. These records are retained for
the lifetime of the database because the chain-sync input exposes rollback
points, but no immutable-chain horizon from which Shai could safely prune them.
Storage growth is therefore linear in CDP transaction history; bounded pruning
requires an authoritative immutable-point signal from the input.
A rollback records its first invalid slot before it changes storage, and
startup completes an interrupted rollback before loading oracle state.

Batching profiles (matcher bots):
- `spectrum` - Spectrum DEX on mainnet
- `teddyswap` - TeddySwap on preview/mainnet
- `geniusyield` - Genius Yield matching and wallet-funded transaction
  submission

Testnet oracle coverage:
- `NETWORK=preprod PROFILES=minswap-v2` enables the Minswap V2 preprod pool contract.
- `NETWORK=preview PROFILES=sundaeswap-v3` enables the SundaeSwap V3 preview pool contract.

## Usage

```bash
# Run with default configuration
./shai

# Run with config file
./shai -config config.yaml

# Show version
./shai -version
```

### Live Mainnet prices

Use a Mainnet relay such as Dingo. This mode starts at the current tip
without creating a wallet, submitting transactions or opening a database.

```bash
NETWORK=mainnet PROFILES=minswap-v2,sundaeswap-v3 \
  INDEXER_TCP_ADDRESS=127.0.0.1:3001 \
  ORACLE_API_ADDRESS=127.0.0.1:8090 ./shai --oracle-only
```

[How Shai gets a price](docs/live-prices.md) explains pool reserves, ADA/USD,
WebSocket updates, spread alerts, TLS and what happens after a reconnect.

### Standard oracle profiles

Standard startup includes wallet setup even with only oracle profiles selected.

```bash
export NETWORK=mainnet
export PROFILES=minswap-v1,minswap-v2,sundaeswap-v1,sundaeswap-v3,splash-v1,wingriders-v2,vyfi,cswap
export INDEXER_TCP_ADDRESS=localhost:3001
./shai
```

`cswap` is wired to the verified mainnet DEX pool contract address and can be enabled like the other oracle profiles.
The bundled profile values were sourced from the public CRFA offchain registry plus CSWAP's live contract registry, and the intercept point was verified from the earliest on-chain `dex` contract transaction.

### Example: Synthetics Oracle Mode

Track Butane CDPs:

```bash
export NETWORK=mainnet
export PROFILES=butane
export INDEXER_TCP_ADDRESS=localhost:3001
./shai
```

### Example: Batcher Mode

Run as a Spectrum-compatible matcher bot:

```bash
export NETWORK=mainnet
export PROFILES=spectrum
export MNEMONIC="your wallet seed phrase"
export INDEXER_TCP_ADDRESS=localhost:3001
./shai
```

## Utilities

### mk-script-address

Generate a Cardano script address from a Plutus script:

```bash
# From hex-encoded script
./mk-script-address -network mainnet -script-data <hex>

# From script file
./mk-script-address -network mainnet -script-path script.plutus

# Specify Plutus version (default: 2)
./mk-script-address -network mainnet -script-path script.plutus -plutus-version 1
```

## Architecture

```
┌─────────────┐     ┌─────────────┐     ┌─────────────┐
│   Indexer   │────▶│   Oracle    │────▶│   Storage   │
│  (chainsync)│     │  (parsers)  │     │  (BadgerDB) │
└─────────────┘     └─────────────┘     └─────────────┘
       │                   │
       ▼                   ▼
┌─────────────┐     ┌─────────────┐
│    Node     │     │  Spectrum   │
│  (NtN/NtC)  │     │  (batcher)  │
└─────────────┘     └─────────────┘
```

- Indexer: Syncs chain via the adder pipeline, fires events to profiles
- Oracle: Parses pool datums, tracks state, calculates prices
- Node: Accepts peer connections, handles chainsync and tx submission
- Spectrum: Monitors mempool for swap requests, builds matching transactions
- Storage: Persists chain cursor, UTXOs, and pool state

## License

Apache License 2.0
