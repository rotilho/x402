"""Exact Atto flows through the SDK and the native node HTTP contract."""

import asyncio
import json
import os

import httpx
import pytest

from x402 import x402Client, x402Facilitator, x402ResourceServer
from x402.mechanisms.atto import (
    ATTO_CAIP_FAMILY,
    AttoNodeClient,
    InMemoryAttoSettlementStore,
    LocalAttoSigner,
    decode_atto_address,
    is_atto_network,
)
from x402.mechanisms.atto.block import decode_transaction, to_hex, verify_signature
from x402.mechanisms.atto.exact import (
    ExactAttoClientScheme,
    ExactAttoFacilitatorScheme,
    ExactAttoServerScheme,
)
from x402.mechanisms.atto.requirements import clock_ms
from x402.schemas import AssetAmount, ResourceInfo
from x402.schemas.config import ResourceConfig


async def _prepare_payment(network, node, signer, pay_to, *, worker_url=None):
    relay = ExactAttoFacilitatorScheme(node, store=InMemoryAttoSettlementStore())
    facilitator = x402Facilitator()
    facilitator.register([network], relay)
    server = x402ResourceServer(facilitator).register(ATTO_CAIP_FAMILY, ExactAttoServerScheme())
    server.initialize()
    requirements = server.build_payment_requirements(
        ResourceConfig(
            scheme="exact",
            network=network,
            price=AssetAmount(amount="1000000", asset="atto"),
            pay_to=pay_to,
            max_timeout_seconds=300,
        )
    )
    required = await server.create_payment_required_response(
        requirements, ResourceInfo(url="https://merchant.example/weather")
    )
    client = x402Client().register(
        ATTO_CAIP_FAMILY, ExactAttoClientScheme(signer, node, worker_url=worker_url)
    )
    client.set_spend_controls(
        {
            "allowed_assets": [
                {"network": network, "asset": "atto", "max_amount_per_payment": "1000000"}
            ]
        }
    )
    return server, await client.create_payment_payload(required), required.accepts[0]


@pytest.mark.asyncio
async def test_exact_native_payment_with_mock_node():
    network = "atto:local"
    signer = LocalAttoSigner(bytes([1]) * 32)
    key = to_hex(decode_atto_address(signer.address))
    pay_to = LocalAttoSigner(bytes([2]) * 32).address
    height = 9_007_199_254_740_992
    balance = 17_999_999_999_999_999_999
    account = {
        "version": 0,
        "network": "LOCAL",
        "algorithm": "V1",
        "publicKey": key,
        "height": height,
        "balance": balance,
        "lastTransactionHash": "A1" * 32,
        "lastTransactionTimestamp": clock_ms() - 1,
    }
    history = {}
    submissions = []

    def node_http(request):
        if request.url.path == f"/accounts/{key}":
            return httpx.Response(200, json=account)
        if request.method == "POST":
            assert request.url.path == "/transactions/stream"
            assert request.url.params["deduplicate"] == "true"
            posted = json.loads(request.content)
            block = posted["block"]
            assert block["height"] == height + 1 and type(block["height"]) is int
            assert block["balance"] == balance - 1_000_000 and type(block["balance"]) is int
            assert block["publicKey"] == key
            assert block["receiverAlgorithm"] == "V1"
            assert block["receiverPublicKey"] == to_hex(decode_atto_address(pay_to))
            address_profile = {
                **posted,
                "block": {
                    **block,
                    **{k: str(block[k]) for k in ("height", "balance", "timestamp", "amount")},
                },
            }
            payment = decode_transaction(address_profile, network)
            assert verify_signature(payment)
            tx_hash = to_hex(payment.send.block_hash)
            history[tx_hash] = posted
            submissions.append(tx_hash)
            account.update(
                height=block["height"],
                balance=block["balance"],
                lastTransactionHash=tx_hash,
                lastTransactionTimestamp=block["timestamp"],
            )
            return httpx.Response(200, text="")
        tx_hash = request.url.path.removeprefix("/transactions/")
        return (
            httpx.Response(200, json=history[tx_hash])
            if tx_hash in history
            else httpx.Response(404)
        )

    with httpx.Client(transport=httpx.MockTransport(node_http)) as http:
        node = AttoNodeClient({network: "https://node.example"}, client=http)
        server, payment, terms = await _prepare_payment(network, node, signer, pay_to)
        verified = await server.verify_payment(payment, terms)
        assert verified.is_valid and verified.payer == signer.address
        assert submissions == []
        settled = await server.settle_payment(payment, terms)
        expected = decode_transaction(payment.payload["transaction"], network)
        assert settled.success and settled.transaction == to_hex(expected.send.block_hash)
        assert settled.payer == signer.address and settled.network == network
        assert (
            await server.verify_payment(payment, terms)
        ).invalid_reason == "invalid_exact_atto_chain_state"
        assert (await server.settle_payment(payment, terms)).error_reason == "duplicate_settlement"
        assert submissions == [settled.transaction]


LIVE_ENV = (
    "ATTO_TEST_NODE_URL",
    "ATTO_TEST_WORKER_URL",
    "ATTO_TEST_PRIVATE_KEY",
    "ATTO_TEST_PAY_TO",
)


@pytest.mark.asyncio
@pytest.mark.skipif(
    not all(os.getenv(name) for name in LIVE_ENV),
    reason="Atto integration requires ATTO_TEST_NODE_URL, ATTO_TEST_WORKER_URL, "
    "ATTO_TEST_PRIVATE_KEY and ATTO_TEST_PAY_TO",
)
async def test_exact_payment_on_funded_atto_test_network():
    network = os.getenv("ATTO_TEST_NETWORK", "atto:beta")
    assert is_atto_network(network) and network != "atto:live", "Use an Atto test network"
    signer = LocalAttoSigner(os.environ["ATTO_TEST_PRIVATE_KEY"])
    node = AttoNodeClient({network: os.environ["ATTO_TEST_NODE_URL"]})
    server, payment, terms = await _prepare_payment(
        network,
        node,
        signer,
        os.environ["ATTO_TEST_PAY_TO"],
        worker_url=os.environ["ATTO_TEST_WORKER_URL"],
    )
    verified = await server.verify_payment(payment, terms)
    assert verified.is_valid, verified.model_dump(exclude_none=True)
    for _ in range(10):
        result = await server.settle_payment(payment, terms)
        if result.success:
            assert (
                result.transaction and result.network == network and result.payer == signer.address
            )
            return
        assert result.error_reason == "settlement_pending", result.model_dump(exclude_none=True)
        await asyncio.sleep(2)
    pytest.fail("Atto node did not confirm the original SEND")
