"""Golden SEND from the Atto exact binding."""

from copy import deepcopy
from unittest.mock import AsyncMock

import pytest

from x402.mechanisms.atto import AttoAccount

NOW = 1_789_732_800_000
TX_HASH = "DEDCDD3B58E06441BD653FA01B917A943C05EAFAABF140B24BADB07B2BD2EEE0"
NETWORK = "atto:local"
SENDER = "atto://aab2cb576phbbpq5odorrz2lycmwpzgwgcn2kdk7dxoimzaskuy3rg4s6qz6c"
RECIPIENT = "atto://aaqccirdeqssmjzifevcwlbnfyxtamjsgm2dknrxha4tuoz4hu7d76lv23r6q"
PREVIOUS = bytes(range(160, 192)).hex().upper()
ACCOUNT = AttoAccount(1, 10_000_000_000, 0, PREVIOUS, NOW - 1)


@pytest.fixture
def transaction():
    return {
        "block": {
            "type": "SEND",
            "network": "LOCAL",
            "version": 0,
            "algorithm": "V1",
            "address": SENDER,
            "height": "2",
            "balance": "9500000000",
            "timestamp": str(NOW),
            "previous": PREVIOUS,
            "receiverAddress": RECIPIENT,
            "amount": "500000000",
        },
        "signature": (
            "0859A4636878EC4A6D43F9198F6A49E09773122BBE7797F71866DCC965C602E5EC5"
            "598347729945455E840EC484DB88ECE606CA4E985C56AF2D7C1B6FBB6540D"
        ),
        "work": "ABCF000000000000",
    }


@pytest.fixture
def requirements():
    return {
        "scheme": "exact",
        "network": NETWORK,
        "amount": "500000000",
        "asset": "atto",
        "payTo": RECIPIENT,
        "maxTimeoutSeconds": 60,
        "extra": {},
    }


@pytest.fixture
def request_body(transaction, requirements):
    return {
        "x402Version": 2,
        "paymentPayload": {
            "x402Version": 2,
            "payload": {"transaction": transaction},
            "accepted": deepcopy(requirements),
        },
        "paymentRequirements": requirements,
    }


@pytest.fixture
def node(transaction):
    class CanonicalNode:
        get_account = AsyncMock(return_value=ACCOUNT)
        get_transaction = AsyncMock(return_value=None)
        submit_transaction = AsyncMock(return_value=transaction)

    return CanonicalNode()


@pytest.fixture
def clock(monkeypatch):
    from x402.mechanisms.atto.exact import facilitator

    now = [NOW]
    monkeypatch.setattr(facilitator, "clock_ms", lambda: now[0])
    return now


@pytest.fixture
def key():
    from x402.mechanisms.atto import AttoSettlementKey

    return AttoSettlementKey(NETWORK, TX_HASH)
