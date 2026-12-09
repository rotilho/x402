# Atto exact payments

The Go SDK supports x402 v2 on `atto:live`, `atto:beta`, `atto:dev`, and `atto:local`. An exact payment is a native Atto SEND signed by the payer and verified and relayed by a facilitator. The resource uses the authorization flow. Amounts are decimal strings in atomic units with 9 decimals. A price of `"1000000"` is 0.001 ATTO.

## Setup

Choose an Atto network, a trusted node for that network, and a distinct recipient address in canonical `atto://` form. The payer needs an opened, funded account and a 32-byte Ed25519 seed. To fund a beta account, use the [Atto beta faucet](https://atto.cash/faucet-beta).

- **Client** — Create a node client with `atto.NewNodeClient(atto.NodeOptions{URL: nodeURL})` and pass it to the local signer's `NewClientSigner`. Set `WorkerURL` for an HTTP worker with `POST /works`, or supply a `GenerateWork` function. The default is a bounded local CPU search intended for local networks.
- **Resource server** — Use `exact/server.NewExactAttoScheme()` with an explicit atomic `x402.AssetAmount{Asset: atto.Asset, Amount: "1000000"}`, or install a custom money parser for application-defined conversion.
- **Facilitator** — Create `exact/facilitator.NewExactAttoScheme(facilitator.Options{Node: node, Store: store, Networks: []string{network}})`. Register the configured networks on `x402Facilitator`. At the HTTP boundary, call `facilitator.ValidateRequest(req, allowedNetworks...)` before dispatching valid normalized bytes through the registered `x402Facilitator` (`Verify`/`Settle`) so lifecycle hooks run while malformed or unconfigured Atto requests still return Atto wire error reasons (use `VerifyRequest` and `SettleRequest` only when serving the scheme directly without `x402Facilitator`). Use `NodeOptions.URLs` to configure multiple networks. The facilitator uses the signed transaction supplied by the payer.

Register the scheme instances directly. The client can register `atto.CAIPFamily` or an explicit network. List the networks configured for the facilitator in its registration so `/supported` advertises concrete identifiers.

```go
client.Register(atto.CAIPFamily, attoclient.NewExactAttoScheme(signer))
client.SetSpendControls(x402.SpendControls{AllowedAssets: []x402.SpendControlAsset{{
    Network: atto.NetworkBeta, Asset: atto.Asset, MaxAmountPerPayment: "1000000",
}}})
server.Register(atto.CAIPFamily, attoserver.NewExactAttoScheme())
facilitator.Register([]x402.Network{atto.NetworkBeta}, attoScheme)
```

The [advanced Go examples](../../../examples/go) wire all three roles over HTTP.

## Settlement storage

Supply one shared, durable `AttoSettlementStore` across production facilitator replicas. Claim uniqueness is scoped to the network and native block hash. Store implementations must compare the claim ID and current state atomically on transitions and releases. Persist a terminal transition's resolution ID in the same write as its state and expose that write to subsequent reads. Retain unresolved claims while a submission could still confirm. Keep consumed payments rejectable through settlement history or canonical ledger evidence.

`NewInMemoryAttoSettlementStore` provides bounded storage for tests and single-process development. Under capacity pressure it can evict confirmed or rejected claims and preserves unresolved entries.

If a response is `settlement_pending`, retain the signed payment and resubmit the original settlement request to observe the canonical outcome. The response includes the native block hash. The facilitator broadcasts only on the fresh claim path. The sender's account frontier advances with each confirmed SEND, so concurrent payments from the same frontier can compete.

Confirmed-payment recovery is opt-in. Enable it with a `DurableAttoSettlementStore` and a resolver that binds the authenticated caller to the original application operation. A recoverable `/verify` returns `invalid_exact_atto_already_settled` with confirmation evidence. The resource server must authorize and recover only the original operation before returning its retained result.

## Integration tests

From `go/`, run `go test -race -v -tags=integration ./test/integration -run TestAtto`. The mock test runs in process. To enable the funded test, set `ATTO_TEST_NODE_URL`, `ATTO_TEST_WORKER_URL`, `ATTO_TEST_PRIVATE_KEY`, and `ATTO_TEST_PAY_TO`. Set `ATTO_TEST_NETWORK` for a test network other than the default `atto:beta`. The test transfers 0.001 ATTO.
