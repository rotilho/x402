"""Validate exact native payment terms and confirmed account state."""

import json
from time import time_ns

from .block import DecodedSendBlock, decode_atto_address, read_integer
from .constants import ATTO_ASSET, ATTO_MAX_AMOUNT, MAX_FUTURE_MS
from .types import AttoAccount


def clock_ms() -> int:
    return time_ns() // 1_000_000


def validate_amount(asset: object, amount: object) -> int:
    if asset != ATTO_ASSET:
        raise ValueError('Atto exact payments require asset "atto"')
    return read_integer(amount, 1, ATTO_MAX_AMOUNT)


def validate_requirements(requirements: dict[str, object]) -> tuple[int, int]:
    amount = validate_amount(requirements.get("asset"), requirements.get("amount"))
    decode_atto_address(requirements.get("payTo"))
    timeout = requirements.get("maxTimeoutSeconds")
    if type(timeout) is not int or timeout <= 0:
        raise ValueError("Atto maxTimeoutSeconds must be a positive integer")
    extra = requirements.get("extra", {})
    if (
        not isinstance(extra, dict)
        or extra.get("assetTransferMethod", "native") != "native"
        or extra.get("paymentFlow", "authorization") != "authorization"
    ):
        raise ValueError("Atto exact payments require the native method and authorization flow")
    return amount, timeout


def terms(requirements: dict[str, object]) -> str:
    return json.dumps(
        [
            requirements.get(k)
            for k in ("scheme", "network", "asset", "payTo", "amount", "maxTimeoutSeconds")
        ],
        separators=(",", ":"),
    )


def validate_account_state(
    payment: DecodedSendBlock, account: AttoAccount | None, now: int, timeout: int
) -> str | None:
    if (
        account is None
        or payment.height != account.height + 1
        or payment.block["previous"] != account.last_transaction_hash.upper()
        or payment.block["version"] < account.version
    ):
        return "invalid_exact_atto_chain_state"
    if account.balance < payment.amount:
        return "insufficient_funds"
    if account.balance != payment.balance + payment.amount:
        return "invalid_exact_atto_chain_state"
    if (
        payment.timestamp <= account.last_transaction_timestamp
        or payment.timestamp > now + MAX_FUTURE_MS
        or now > payment.timestamp + 1000 * timeout
    ):
        return "invalid_exact_atto_timestamp"
    return None
