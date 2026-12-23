# How Shai gets a price

Dingo supplies Mainnet blocks. Shai reads liquidity pools in those blocks and
publishes their reserves. Adder watches the resulting prices and evaluates
alert thresholds. None of these steps places an order.

```mermaid
flowchart LR
    D[Dingo] -->|ChainSync + BlockFetch| S[Shai]
    S --> M[Minswap V2]
    S --> V[SundaeSwap V3]
    M --> P[Verified pool reserves]
    V --> P
    P -->|Reserve ratio| Q[Pair price]
    P -->|Qualified stablecoin pools| U[ADA/USD estimate]
    Q --> A[Adder]
    U --> A
    A -->|Threshold crossed| W[Webhook]
```

## Follow the current tip

Run against a trusted Mainnet relay. This example uses local TCP port 3001.

```sh
NETWORK=mainnet PROFILES=minswap-v2,sundaeswap-v3 \
  INDEXER_TCP_ADDRESS=127.0.0.1:3001 \
  ORACLE_API_ADDRESS=127.0.0.1:8090 ./shai --oracle-only

# In another terminal
curl -fsS http://127.0.0.1:8090/readyz
curl -fsS http://127.0.0.1:8090/api/v1/prices
curl -fsS http://127.0.0.1:8090/api/v1/prices/ada-usd
```

`INDEXER_LIVE_ONLY=true` selects the same mode. Choose either or both profiles
above. Shai skips wallet setup, disk storage, inbound node listeners and
transaction submission. Leave wallet and submission settings unset.

Only loopback accepts plain HTTP. For a private network, supply
`--oracle-tls-cert` and `--oracle-tls-key`, restrict ingress and configure
clients to trust the issuing CA. The price API has no client authentication.

## From block to quote

1. ChainSync follows Dingo's current tip. BlockFetch supplies the block bodies.
   Shai checks the pool address and authentication token on each new pool output.
2. Minswap V2 records reserves in the pool datum. For SundaeSwap V3, Shai
   reads the output balances and deducts accrued protocol fees from ADA.
   Shai keys Minswap V2 pools by asset pair and SundaeSwap V3 pools by
   their on-chain identifier, so multiple V3 pools can quote the same pair.
3. `GET /api/v1/prices` returns raw ratios. `priceXY` is reserve Y divided by
   reserve X. Multiply by `10^(decimalsX - decimalsY)` for display units.
   `priceYX` gives the inverse. `GET /api/v1/pools` includes the slot and
   transaction behind each quote.

For example, Minswap output 1 in Mainnet transaction
[`d543a240…d77bc96`](https://cardanoscan.io/transaction/d543a240b7ee9873c7786507d97909eeeab37d0345a26d38f99a10b17d77bc96)
held reserves of 549,309.016937 ADA and 68,830.125736 USDCx. Dividing ADA
by USDCx gives about **7.980648 ADA per USDCx**. This is a historical spot
estimate. A swap also depends on size, liquidity and fees.

## ADA/USD and alerts

Shai treats USDM and USDCx as dollar proxies. Each qualifying pool needs at
least 1,000 ADA and 100 stablecoins. Both assets must be represented, no pool
may exceed 75% of stablecoin liquidity, and the highest estimate must be
within 5% of the lowest. Shai returns the stablecoin-liquidity-weighted median
with the oldest contributing observation time. A failed check returns HTTP 503.
The estimate depends on the stablecoins holding their pegs.

[Adder v0.50.4](https://github.com/blinklabs-io/adder/blob/v0.50.4/market/quotes.go)
uses one WebSocket at `/ws/prices` to trigger shared HTTP reads. The first
quote for a pair sets a baseline. A move from 7.980648 to 8.012600 crosses above 8.
A spread alert instead models buying on one exchange and selling on the other
for a chosen size, including price impact, both pool fees and an estimated
5.28 ADA in other costs. A higher second price alone does not imply a profit.

## Gaps and restarts

`/readyz` requires a Mainnet block no older than three minutes. A healthy feed
can still have no prices. Each pool appears after its next update and expires
after 30 minutes. Spending a pool output without a valid replacement removes
its quote. Time comes from the block slot. A rollback removes newer
quotes. Reconnecting clears the in-memory pool list and starts at the new tip.
Updates missed while offline are skipped. There is no historical backfill.
