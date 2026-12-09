"""Shared offline checks for the Atto facilitator."""

from dataclasses import dataclass

from ....schemas import PaymentPayload, PaymentRequirements
from ..block import DecodedAttoPayment, decode_transaction, verify_signature
from ..constants import ATTO_NETWORKS, SCHEME_EXACT
from ..requirements import terms, validate_requirements
from ..settlement_store import AttoSettlementKey
from ..types import AttoWorkRequest, record
from ..work import verify_work


@dataclass(frozen=True)
class Rejected:
    reason: str
    payer: str | None = None


@dataclass(frozen=True)
class VerifiedPayment:
    payment: DecodedAttoPayment
    key: AttoSettlementKey
    payer: str
    terms: str
    timeout: int


def wire(value: object) -> dict[str, object]:
    if isinstance(value, (PaymentPayload, PaymentRequirements)):
        return value.model_dump(by_alias=True)
    return record(value)


def is_v2(version: object) -> bool:
    return type(version) is int and version == 2


def requested_network(requirements: dict[str, object]) -> str:
    network = requirements.get("network")
    return network if isinstance(network, str) else ""


def validate_offline(
    payload: dict[str, object], requirements: dict[str, object]
) -> VerifiedPayment | Rejected:
    if not is_v2(payload.get("x402Version")):
        return Rejected("invalid_x402_version")
    if requirements.get("scheme") != SCHEME_EXACT:
        return Rejected("invalid_scheme")
    network = requested_network(requirements)
    if network not in ATTO_NETWORKS:
        return Rejected("invalid_network")

    transaction = record(payload.get("payload")).get("transaction")
    native_network = record(record(transaction).get("block")).get("network")
    if isinstance(native_network, str) and native_network != ATTO_NETWORKS[network].name:
        return Rejected("invalid_network")

    try:
        amount, timeout = validate_requirements(requirements)
        accepted = record(payload.get("accepted"))
        if accepted.get("scheme") != SCHEME_EXACT or accepted.get("network") != network:
            return Rejected("invalid_payment_requirements")
        validate_requirements(accepted)
        payment_terms = terms(requirements)
        accepted_terms = terms(accepted)
    except ValueError:
        return Rejected("invalid_payment_requirements")
    if accepted_terms != payment_terms:
        return Rejected("invalid_payment_requirements")

    try:
        payment = decode_transaction(transaction, network)
    except ValueError:
        return Rejected("invalid_payload")
    send = payment.send
    payer = send.block["address"]
    if send.block["receiverAddress"] != requirements["payTo"]:
        return Rejected("invalid_exact_atto_recipient_mismatch", payer)
    if send.amount != amount:
        return Rejected("invalid_exact_atto_amount_mismatch", payer)
    if not verify_signature(payment):
        return Rejected("invalid_exact_atto_signature", payer)
    if not verify_work(
        AttoWorkRequest(network, send.timestamp, send.block["previous"]), payment.work
    ):
        return Rejected("invalid_exact_atto_pow", payer)
    return VerifiedPayment(
        payment,
        AttoSettlementKey(network, send.block_hash.hex().upper()),
        payer,
        payment_terms,
        timeout,
    )
