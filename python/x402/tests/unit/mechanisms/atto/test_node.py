import json

import httpx
import pytest

from x402.mechanisms.atto import AttoNodeClient, AttoNodeClientAsync, AttoNodeHttpError
from x402.mechanisms.atto.block import decode_atto_address
from x402.mechanisms.atto.constants import MAX_HEIGHT, MIN_TIMESTAMP
from x402.mechanisms.atto.types import resolve

NETWORK = "atto:local"
TX_HASH = "12" * 32


@pytest.fixture
def native_transaction(transaction):
    block = transaction["block"]
    block["publicKey"] = decode_atto_address(block.pop("address")).hex()
    block["receiverPublicKey"] = decode_atto_address(block.pop("receiverAddress")).hex()
    block["receiverAlgorithm"] = "V1"
    for field in ("height", "amount", "balance", "timestamp"):
        block[field] = int(block[field])
    block.update(height=MAX_HEIGHT, balance=18_000_000_000_000_000_000, timestamp=MIN_TIMESTAMP)
    return transaction


@pytest.mark.asyncio
@pytest.mark.parametrize("asynchronous", [False, True])
async def test_node_requests(asynchronous, native_transaction):
    block = native_transaction["block"]
    public_key = block["publicKey"]
    requests = []

    def handle(request):
        requests.append(request)
        assert request.extensions["timeout"]["read"] == 2
        if request.method == "POST":
            assert request.url.path == "/api/transactions/stream"
            assert request.url.params["deduplicate"] == "true"
            assert request.headers["accept"] == "application/x-ndjson"
            posted = json.loads(request.content)
            assert type(posted["block"]["timestamp"]) is int
            assert posted["block"]["height"] == MAX_HEIGHT
            assert posted["block"]["balance"] == block["balance"]
            assert posted["block"]["publicKey"] == public_key.upper()
            assert posted["block"]["receiverPublicKey"] == block["receiverPublicKey"].upper()
            assert posted["block"]["receiverAlgorithm"] == "V1"
            return httpx.Response(200, text=json.dumps(native_transaction) + "\n")
        if request.url.path == f"/api/accounts/{public_key.upper()}":
            return httpx.Response(
                200,
                json={
                    "network": "LOCAL",
                    "algorithm": "V1",
                    "publicKey": public_key,
                    "version": 0,
                    "height": MAX_HEIGHT,
                    "balance": block["balance"],
                    "lastTransactionHash": TX_HASH.lower(),
                    "lastTransactionTimestamp": MIN_TIMESTAMP,
                },
            )
        assert request.url.path == f"/api/transactions/{TX_HASH}"
        return httpx.Response(200, json=native_transaction)

    def build(client):
        cls = AttoNodeClientAsync if asynchronous else AttoNodeClient
        return cls({NETWORK: "https://node.example/api/"}, timeout=2, client=client)

    async def exercise(node):
        account = await resolve(node.get_account(NETWORK, public_key))
        assert account.height == MAX_HEIGHT
        assert account.last_transaction_timestamp == MIN_TIMESTAMP
        transaction = await resolve(node.get_transaction(NETWORK, TX_HASH))
        assert transaction["block"]["height"] == str(MAX_HEIGHT)
        assert transaction["block"]["address"].startswith("atto://")
        assert "publicKey" not in transaction["block"]
        relayed = await resolve(node.submit_transaction(NETWORK, transaction))
        assert relayed == transaction

    transport = httpx.MockTransport(handle)
    if asynchronous:
        async with httpx.AsyncClient(transport=transport) as client:
            await exercise(build(client))
    else:
        with httpx.Client(transport=transport) as client:
            await exercise(build(client))
    assert len(requests) == 3


@pytest.mark.parametrize("value", ['"-1"', "true", "-0", "1.0", "1e9", "9" * 21, "NaN"])
def test_account_native_integer_token(value, native_transaction):
    public_key = native_transaction["block"]["publicKey"]
    body = {
        "network": "LOCAL",
        "algorithm": "V1",
        "publicKey": public_key,
        "version": 0,
        "height": 1,
        "balance": 0,
        "lastTransactionHash": TX_HASH,
        "lastTransactionTimestamp": 7,
    }
    text = json.dumps(body).replace(
        '"lastTransactionTimestamp": 7', '"lastTransactionTimestamp": ' + value
    )
    with httpx.Client(
        transport=httpx.MockTransport(lambda _: httpx.Response(200, text=text))
    ) as client:
        with pytest.raises(ValueError, match="integer"):
            AttoNodeClient("https://node.example", client=client).get_account(NETWORK, public_key)


@pytest.mark.parametrize(
    ("field", "value"),
    [
        ("timestamp", "-0"),
        ("amount", '"1"'),
        ("height", "1e1"),
        ("address", "null"),
        ("receiverAddress", "null"),
        ("receiverAlgorithm", '"V2"'),
    ],
)
def test_native_send_rejects_noncanonical_values(native_transaction, field, value):
    block = native_transaction["block"]
    block[field] = "REPLACE"
    text = json.dumps(native_transaction).replace('"REPLACE"', value)
    with httpx.Client(
        transport=httpx.MockTransport(lambda _: httpx.Response(200, text=text))
    ) as client:
        with pytest.raises(ValueError):
            AttoNodeClient("https://node.example", client=client).get_transaction(NETWORK, TX_HASH)


def test_reads_distinguish_absence_and_http_error_and_disable_redirects(transaction):
    def handle(request):
        if request.url.host != "node.example":
            pytest.fail("Redirect was followed")
        if request.method == "POST":
            return httpx.Response(200, text="\n")
        if "/accounts/" in request.url.path:
            return httpx.Response(404)
        return httpx.Response(307, headers={"Location": "https://other.example"})

    with httpx.Client(follow_redirects=True, transport=httpx.MockTransport(handle)) as client:
        node = AttoNodeClient("https://node.example", client=client)
        assert node.get_account(NETWORK, "00" * 32) is None
        with pytest.raises(AttoNodeHttpError) as error:
            node.get_transaction(NETWORK, TX_HASH)
        assert error.value.status_code == 307
        with pytest.raises(ValueError, match="No Atto node configured"):
            node.get_transaction("unknown", TX_HASH)
        assert node.submit_transaction(NETWORK, transaction) is None
