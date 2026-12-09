"""Sync and async clients for trusted Atto nodes."""

import json
from collections.abc import Mapping

import httpx

from .block import DECIMAL_INTEGER, decode_transaction, encode_atto_address, read_hex, to_hex
from .constants import ATTO_MAX_AMOUNT, ATTO_NETWORKS, MAX_HEIGHT, MAX_TIMESTAMP, MIN_TIMESTAMP
from .types import AttoAccount, AttoTransaction, record

NATIVE_SEND_INTEGERS = ("height", "balance", "timestamp", "amount")


def _parse_integer(source: str) -> int:
    if len(source) > 20 or not DECIMAL_INTEGER.fullmatch(source):
        raise ValueError("Expected a canonical Atto JSON integer")
    return int(source)


def _native_json(text: str) -> dict[str, object]:
    return record(json.loads(text, parse_int=_parse_integer, parse_constant=_parse_integer))


def _integer(value: object, minimum: int, maximum: int) -> int:
    if type(value) is not int or not minimum <= value <= maximum:
        raise ValueError("Expected an unquoted Atto integer in range")
    return value


def _account(text: str, network: str, public_key: str) -> AttoAccount:
    account = _native_json(text)
    if (
        account.get("network") != ATTO_NETWORKS[network].name
        or account.get("algorithm") != "V1"
        or to_hex(read_hex(account.get("publicKey"), 32)) != public_key
    ):
        raise ValueError("Invalid Atto account identity")
    return AttoAccount(
        height=_integer(account.get("height"), 1, MAX_HEIGHT),
        balance=_integer(account.get("balance"), 0, ATTO_MAX_AMOUNT),
        version=_integer(account.get("version"), 0, 65_535),
        last_transaction_hash=to_hex(read_hex(account.get("lastTransactionHash"), 32)),
        last_transaction_timestamp=_integer(
            account.get("lastTransactionTimestamp"), MIN_TIMESTAMP, MAX_TIMESTAMP
        ),
    )


def _transaction(text: str, network: str) -> AttoTransaction:
    transaction = _native_json(text)
    block = record(transaction.get("block"))
    for field in NATIVE_SEND_INTEGERS:
        block[field] = str(_integer(block.get(field), MIN_TIMESTAMP, MAX_HEIGHT))
    for address, algorithm, public_key in (
        ("address", "algorithm", "publicKey"),
        ("receiverAddress", "receiverAlgorithm", "receiverPublicKey"),
    ):
        if address not in block and block.get(algorithm) == "V1":
            block[address] = encode_atto_address(read_hex(block.get(public_key), 32))
    return decode_transaction(transaction, network).transaction


def _publication(transaction: AttoTransaction, network: str) -> dict[str, object]:
    payment = decode_transaction(transaction, network)
    send = payment.send
    block = {
        **send.block,
        "height": send.height,
        "balance": send.balance,
        "timestamp": send.timestamp,
        "amount": send.amount,
        "publicKey": to_hex(send.public_key),
        "receiverAlgorithm": "V1",
        "receiverPublicKey": to_hex(send.receiver_public_key),
    }
    return {**payment.transaction, "block": block}


class AttoNodeHttpError(Exception):
    """HTTP failure from an Atto node."""

    def __init__(self, status_code: int):
        self.status_code = status_code
        super().__init__(f"Atto node returned HTTP {status_code}")


def _response(response: httpx.Response) -> str:
    if not response.is_success:
        raise AttoNodeHttpError(response.status_code)
    return response.text


class _NodeEndpoints:
    def __init__(self, node_url: str | Mapping[str, str], timeout: float | httpx.Timeout):
        self._node_url = node_url if isinstance(node_url, str) else dict(node_url)
        self._timeout = timeout

    def _url(self, network: str, path: str) -> str:
        root = self._node_url if isinstance(self._node_url, str) else self._node_url.get(network)
        if network not in ATTO_NETWORKS or not root:
            raise ValueError(f"No Atto node configured for {network}")
        return f"{root.rstrip('/')}/{path}"


class AttoNodeClient(_NodeEndpoints):
    """Synchronous node client. The caller owns an injected HTTP client."""

    def __init__(
        self,
        node_url: str | Mapping[str, str],
        *,
        timeout: float | httpx.Timeout = 30,
        client: httpx.Client | None = None,
    ):
        super().__init__(node_url, timeout)
        self._client = client

    def _request(self, url: str, body: dict[str, object] | None = None) -> httpx.Response:
        if self._client is not None:
            return self._send(self._client, url, body)
        with httpx.Client() as client:
            return self._send(client, url, body)

    def _send(
        self, client: httpx.Client, url: str, body: dict[str, object] | None
    ) -> httpx.Response:
        if body is None:
            return client.get(url, timeout=self._timeout, follow_redirects=False)
        return client.post(
            url,
            json=body,
            headers={"accept": "application/x-ndjson"},
            timeout=self._timeout,
            follow_redirects=False,
        )

    def get_account(self, network: str, public_key: str) -> AttoAccount | None:
        key = to_hex(read_hex(public_key, 32))
        response = self._request(self._url(network, f"accounts/{key}"))
        if response.status_code == 404:
            return None
        return _account(_response(response), network, key)

    def get_transaction(self, network: str, tx_hash: str) -> AttoTransaction | None:
        path = f"transactions/{to_hex(read_hex(tx_hash, 32))}"
        response = self._request(self._url(network, path))
        if response.status_code == 404:
            return None
        return _transaction(_response(response), network)

    def submit_transaction(
        self, network: str, transaction: AttoTransaction
    ) -> AttoTransaction | None:
        url = self._url(network, "transactions/stream?deduplicate=true")
        text = _response(self._request(url, _publication(transaction, network))).strip()
        return _transaction(text, network) if text else None


class AttoNodeClientAsync(_NodeEndpoints):
    """Asynchronous node client. The caller owns an injected HTTP client."""

    def __init__(
        self,
        node_url: str | Mapping[str, str],
        *,
        timeout: float | httpx.Timeout = 30,
        client: httpx.AsyncClient | None = None,
    ):
        super().__init__(node_url, timeout)
        self._client = client

    async def _request(self, url: str, body: dict[str, object] | None = None) -> httpx.Response:
        if self._client is not None:
            return await self._send(self._client, url, body)
        async with httpx.AsyncClient() as client:
            return await self._send(client, url, body)

    async def _send(
        self, client: httpx.AsyncClient, url: str, body: dict[str, object] | None
    ) -> httpx.Response:
        if body is None:
            return await client.get(url, timeout=self._timeout, follow_redirects=False)
        return await client.post(
            url,
            json=body,
            headers={"accept": "application/x-ndjson"},
            timeout=self._timeout,
            follow_redirects=False,
        )

    async def get_account(self, network: str, public_key: str) -> AttoAccount | None:
        key = to_hex(read_hex(public_key, 32))
        response = await self._request(self._url(network, f"accounts/{key}"))
        if response.status_code == 404:
            return None
        return _account(_response(response), network, key)

    async def get_transaction(self, network: str, tx_hash: str) -> AttoTransaction | None:
        path = f"transactions/{to_hex(read_hex(tx_hash, 32))}"
        response = await self._request(self._url(network, path))
        if response.status_code == 404:
            return None
        return _transaction(_response(response), network)

    async def submit_transaction(
        self, network: str, transaction: AttoTransaction
    ) -> AttoTransaction | None:
        url = self._url(network, "transactions/stream?deduplicate=true")
        text = _response(await self._request(url, _publication(transaction, network))).strip()
        return _transaction(text, network) if text else None
