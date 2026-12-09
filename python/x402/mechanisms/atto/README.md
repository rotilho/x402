# Exact Atto payments in Python

Install `x402[atto]` and register the `exact` scheme on `atto:live`,
`atto:beta`, `atto:dev` or `atto:local`. Atto uses the `native` transfer
method and `authorization` payment flow. Price resources with
`AssetAmount(asset="atto", amount="1000000")` for 0.001 ATTO.
Each ATTO is one billion atomic units. To accept a money price, register an
application-specific money parser on the server scheme.

## Client and server

Use a funded, opened payer account. Fund a test payer from the
[Atto beta faucet](https://atto.cash/faucet-beta) and receive the funds into
the payer account before building a payment. Configure a trusted node and a
worker for the same network. A custom work generator can replace the worker.
The default bounded CPU search is useful on local networks.

```python
from x402 import x402Client
from x402.mechanisms.atto import ATTO_CAIP_FAMILY, AttoNodeClient, LocalAttoSigner
from x402.mechanisms.atto.exact import ExactAttoClientScheme, ExactAttoServerScheme

network = "atto:beta"
node = AttoNodeClient({network: node_url})
signer = LocalAttoSigner(private_key)  # 32-byte Ed25519 seed, as bytes or hex
client = x402Client().register(
    ATTO_CAIP_FAMILY, ExactAttoClientScheme(signer, node, worker_url=worker_url)
)
client.set_spend_controls({
    "allowed_assets": [{"network": network, "asset": "atto", "max_amount_per_payment": "1000000"}],
})

# On the resource server, with an existing x402ResourceServer instance
server.register(ATTO_CAIP_FAMILY, ExactAttoServerScheme())
```

Register `ExactAttoClientScheme` in either SDK client. For direct async
payment creation, await `ExactAttoClientSchemeAsync.create_payment_payload`
with an `AttoNodeClientAsync`. The server scheme works with either SDK variant.
The client signs the next SEND from its confirmed account frontier. Serialize
payments and other account operations from the same payer until each preceding
SEND is confirmed.

## Facilitator

```python
from x402 import x402FacilitatorSync
from x402.mechanisms.atto import InMemoryAttoSettlementStore
from x402.mechanisms.atto.exact import ExactAttoFacilitatorScheme

scheme = ExactAttoFacilitatorScheme(node, store=InMemoryAttoSettlementStore())
facilitator = x402FacilitatorSync()
facilitator.register([network], scheme)
```

Register `ExactAttoFacilitatorScheme` in either SDK facilitator. For direct async
verification and settlement, use `ExactAttoFacilitatorSchemeAsync` with an
`AttoNodeClientAsync`. Both variants require atomic `claim`, `transition` and
`release` store operations. The `verify_request` and `settle_request` methods
check the outer x402 version when you handle raw facilitator requests.

`InMemoryAttoSettlementStore` is for testing and single-process development.
Production deployments must use a shared durable store across all facilitator
replicas. Store the claim and any attribution together under a unique
`(network, hash)` key. Compare claim ID and current state atomically when
transitioning or releasing a claim. Store terminal resolution IDs in the same
write that changes the state. Keep in-flight and pending claims until they
resolve and preserve replay protection through settlement history or canonical
ledger evidence.

If settlement returns `settlement_pending`, retry settlement with the original
signed payment to observe the SEND. The recipient can receive the funds separately.

Confirmed recovery requires `enable_recovery=True`, a shared store declaring
`durable = True`, and an application `get_recovery_binding` callback returning
`AttoRecoveryBinding(caller_scope=..., request_binding=...)`. Derive the caller
scope from authenticated context and the request binding from the original
application operation. A matching `payment-identifier` may let the resource
server recover its retained result after confirming original operation ownership.

For the optional test against a real testnet or local node, configure
`ATTO_TEST_NODE_URL`, `ATTO_TEST_WORKER_URL`, `ATTO_TEST_PRIVATE_KEY` and
`ATTO_TEST_PAY_TO`. Set `ATTO_TEST_NETWORK` to override the default `atto:beta`.

[Atto exact scheme specification](../../../../specs/schemes/exact/scheme_exact_atto.md)
