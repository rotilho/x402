"""Exact Atto facilitator with atomic admission and canonical reconciliation."""

import asyncio
import logging
import re
from collections.abc import Callable, Coroutine
from concurrent.futures import ThreadPoolExecutor
from contextlib import suppress
from contextvars import copy_context
from typing import Any, Literal, TypeVar
from uuid import uuid4

from ....interfaces import FacilitatorContext
from ....schemas import PaymentPayload, PaymentRequirements, SettleResponse, VerifyResponse
from ..block import decode_transaction, to_hex
from ..constants import ATTO_CAIP_FAMILY, SCHEME_EXACT
from ..requirements import clock_ms, validate_account_state
from ..settlement_store import (
    AttoRecoveryAttribution,
    AttoRecoveryBinding,
    AttoSettlementClaim,
    AttoSettlementKey,
    AttoSettlementStore,
    ClaimResult,
)
from ..types import AttoAccount, AttoNode, AttoTransaction, MaybeAwaitable, record, resolve
from .validate import Rejected, VerifiedPayment, is_v2, requested_network, validate_offline, wire

logger = logging.getLogger(__name__)
IDENTIFIER = re.compile(r"[A-Za-z0-9_-]{16,128}")
RecoveryResolver = Callable[
    [dict[str, object], dict[str, object], FacilitatorContext | None],
    MaybeAwaitable[AttoRecoveryBinding | None],
]


def _invalid(reason: str, payer: str | None = None) -> VerifyResponse:
    return VerifyResponse(is_valid=False, invalid_reason=reason, payer=payer)


def _failed(
    reason: str, network: str = "", payer: str | None = None, transaction: str = ""
) -> SettleResponse:
    return SettleResponse(
        success=False, error_reason=reason, transaction=transaction, network=network, payer=payer
    )


class ExactAttoSchemeAsync:
    """Verify and relay exact Atto payments using an explicitly supplied store."""

    scheme = SCHEME_EXACT
    caip_family = ATTO_CAIP_FAMILY

    def __init__(
        self,
        node: AttoNode,
        *,
        store: AttoSettlementStore,
        enable_recovery: bool = False,
        get_recovery_binding: RecoveryResolver | None = None,
    ):
        if not all(
            callable(getattr(store, method, None))
            for method in ("get", "claim", "transition", "release")
        ):
            raise TypeError("An Atto settlement store is required")
        if enable_recovery and (
            getattr(store, "durable", False) is not True or not callable(get_recovery_binding)
        ):
            raise ValueError("Atto recovery requires a durable store and a binding resolver")
        self._node = node
        self._store = store
        self._recovery_resolver = get_recovery_binding if enable_recovery else None

    def get_extra(self, network: str) -> None:
        return None

    def get_signers(self, network: str) -> list[str]:
        return []

    async def verify_request(
        self, request: object, context: FacilitatorContext | None = None
    ) -> VerifyResponse:
        body = record(request)
        if not is_v2(body.get("x402Version")):
            return _invalid("invalid_x402_version")
        return await self.verify(
            body.get("paymentPayload"), body.get("paymentRequirements"), context
        )

    async def settle_request(
        self, request: object, context: FacilitatorContext | None = None
    ) -> SettleResponse:
        body = record(request)
        requirements = body.get("paymentRequirements")
        if not is_v2(body.get("x402Version")):
            return _failed("invalid_x402_version", requested_network(record(requirements)))
        return await self.settle(body.get("paymentPayload"), requirements, context)

    async def verify(
        self,
        payload: object,
        requirements: object,
        context: FacilitatorContext | None = None,
    ) -> VerifyResponse:
        payload_data, terms_data = wire(payload), wire(requirements)
        checked = validate_offline(payload_data, terms_data)
        if isinstance(checked, Rejected):
            return _invalid(checked.reason, checked.payer)
        key, payer = checked.key, checked.payer
        try:
            claim = await resolve(self._store.get(key))
            if claim is None:
                reason = await self._preflight(checked)
                return (
                    _invalid(reason, payer)
                    if reason
                    else VerifyResponse(is_valid=True, payer=payer)
                )
            if claim.state == "rejected":
                reason = await self._preflight(checked)
                return _invalid(reason or "invalid_exact_atto_chain_state", payer)
            if claim.state == "in-flight":
                return _invalid("unexpected_verify_error", payer)
            recovery = await self._recovery_binding(payload_data, terms_data, context)
            may_recover = (
                claim.terms == checked.terms
                and recovery is not None
                and recovery.identifier is not None
                and recovery == claim.recovery
            )
            confirmed = (
                claim.state != "confirmed" or may_recover
            ) and await self._observe_confirmation(key)
            if confirmed and may_recover:
                return VerifyResponse(
                    is_valid=False,
                    invalid_reason="invalid_exact_atto_already_settled",
                    payer=payer,
                    extra={"transaction": key.hash, "network": key.network},
                )
            if claim.state == "confirmed" or confirmed:
                return _invalid("invalid_exact_atto_chain_state", payer)
        except Exception:
            logger.debug("Atto verification could not establish canonical state", exc_info=True)
        return _invalid("unexpected_verify_error", payer)

    async def settle(
        self,
        payload: object,
        requirements: object,
        context: FacilitatorContext | None = None,
    ) -> SettleResponse:
        payload_data, terms_data = wire(payload), wire(requirements)
        checked = validate_offline(payload_data, terms_data)
        if isinstance(checked, Rejected):
            return _failed(checked.reason, requested_network(terms_data), checked.payer)

        # A disconnected caller must not cancel an in-progress store write or submission.
        task = asyncio.create_task(self._settle(checked, payload_data, terms_data, context))
        try:
            reason = await asyncio.shield(task)
        except asyncio.CancelledError:
            await asyncio.shield(task)
            raise
        if reason is not None:
            return _failed(
                reason,
                checked.key.network,
                checked.payer,
                checked.key.hash if reason == "settlement_pending" else "",
            )
        return SettleResponse(
            success=True,
            transaction=checked.key.hash,
            network=checked.key.network,
            payer=checked.payer,
        )

    async def _settle(
        self,
        checked: VerifiedPayment,
        payload: dict[str, object],
        requirements: dict[str, object],
        context: FacilitatorContext | None,
    ) -> str | None:
        key = checked.key
        try:
            existing = await resolve(self._store.get(key))
            if existing is not None and existing.state != "pending":
                return "duplicate_settlement"
            recovery = await self._recovery_binding(payload, requirements, context)
            if existing is not None:
                return await self._retry_pending(checked, existing, recovery)
            if self._recovery_resolver is not None and recovery is None:
                return "unexpected_settle_error"

            claim = AttoSettlementClaim(str(uuid4()), "in-flight", checked.terms, recovery)
            try:
                taken: ClaimResult = await resolve(self._store.claim(key, claim))
            except Exception:
                # The insert may have committed even if its acknowledgment was lost.
                await self._release(key, claim.id)
                raise
            if isinstance(taken, AttoSettlementClaim):
                return await self._retry_pending(checked, taken, recovery)
            if taken != "fresh":
                return "unexpected_settle_error"

            try:
                reason = await self._preflight(checked)
            except Exception:
                await self._release(key, claim.id)
                raise
            if reason:
                released = await self._release(key, claim.id)
                return reason if released else "unexpected_settle_error"

            reason = await self._promote_to_pending(key, claim.id)
            if reason:
                return reason
            if clock_ms() > checked.payment.send.timestamp + 1000 * checked.timeout:
                return await self._reject_expired_pending(key, claim.id)
        except Exception:
            logger.debug("Atto settlement could not complete admission", exc_info=True)
            return "unexpected_settle_error"

        return await self._broadcast(checked, claim.id)

    async def _retry_pending(
        self,
        checked: VerifiedPayment,
        claim: AttoSettlementClaim,
        recovery: AttoRecoveryAttribution | None,
    ) -> str | None:
        if (
            claim.state != "pending"
            or claim.terms != checked.terms
            or claim.recovery != recovery
            or (self._recovery_resolver is not None and recovery is None)
        ):
            return "duplicate_settlement"
        return await self._reconcile_pending(checked, claim.id)

    async def _release(self, key: AttoSettlementKey, claim_id: str) -> bool:
        for attempt in range(2):
            try:
                await resolve(self._store.release(key, claim_id))
                return True
            except Exception:
                with suppress(Exception):
                    current = await resolve(self._store.get(key))
                    if current is None or current.id != claim_id or current.state != "in-flight":
                        return current is None or current.id != claim_id
                if attempt == 1:
                    return False
        return False

    async def _promote_to_pending(self, key: AttoSettlementKey, claim_id: str) -> str | None:
        try:
            applied = await resolve(self._store.transition(key, claim_id, "in-flight", "pending"))
            return None if applied else "duplicate_settlement"
        except Exception:
            try:
                current = await resolve(self._store.get(key))
                if current is None:
                    return "unexpected_settle_error"
                if current.id != claim_id:
                    return "duplicate_settlement"
                if current.state == "pending":
                    return None
                if current.state == "in-flight":
                    await self._release(key, claim_id)
                    return "unexpected_settle_error"
                return "duplicate_settlement"
            except Exception:
                return "unexpected_settle_error"

    async def _reject_expired_pending(self, key: AttoSettlementKey, claim_id: str) -> str:
        resolution_id = str(uuid4())
        for _attempt in range(2):
            try:
                applied = await resolve(
                    self._store.transition(key, claim_id, "pending", "rejected", resolution_id)
                )
                return "invalid_exact_atto_timestamp" if applied else "duplicate_settlement"
            except Exception:
                try:
                    current = await resolve(self._store.get(key))
                except Exception:
                    return "unexpected_settle_error"
                if current is None:
                    return "unexpected_settle_error"
                if current.id != claim_id:
                    return "duplicate_settlement"
                if current.state == "rejected" and current.resolution_id == resolution_id:
                    return "invalid_exact_atto_timestamp"
                if current.state != "pending":
                    return "duplicate_settlement"
        return "unexpected_settle_error"

    async def _account(self, checked: VerifiedPayment) -> AttoAccount | None:
        return await resolve(
            self._node.get_account(checked.key.network, to_hex(checked.payment.send.public_key))
        )

    async def _preflight(self, checked: VerifiedPayment) -> str | None:
        account = await self._account(checked)
        return validate_account_state(checked.payment.send, account, clock_ms(), checked.timeout)

    @staticmethod
    def _matches_confirmation(key: AttoSettlementKey, transaction: AttoTransaction | None) -> bool:
        return (
            transaction is not None
            and to_hex(decode_transaction(transaction, key.network).send.block_hash) == key.hash
        )

    async def _observe_confirmation(self, key: AttoSettlementKey) -> bool:
        transaction = await resolve(self._node.get_transaction(key.network, key.hash))
        if transaction is None:
            return False
        if not self._matches_confirmation(key, transaction):
            raise ValueError("Atto confirmation hash mismatch")
        return True

    async def _broadcast(self, checked: VerifiedPayment, claim_id: str) -> str | None:
        key = checked.key
        try:
            confirmed = self._matches_confirmation(
                key,
                await resolve(
                    self._node.submit_transaction(key.network, checked.payment.transaction)
                ),
            )
        except Exception:
            # Publication may have reached the node before the response failed.
            confirmed = False
        if confirmed:
            return await self._finish_pending(key, claim_id, "confirmed")
        return await self._reconcile_pending(checked, claim_id)

    async def _reconcile_pending(self, checked: VerifiedPayment, claim_id: str) -> str | None:
        key = checked.key
        height = checked.payment.send.height
        try:
            if await self._observe_confirmation(key):
                return await self._finish_pending(key, claim_id, "confirmed")
            account = await self._account(checked)
            if account is None or account.height < height:
                return "settlement_pending"
            if account.height > height:
                # The frontier may have advanced since the initial history lookup.
                confirmed = await self._observe_confirmation(key)
                return await self._finish_pending(
                    key, claim_id, "confirmed" if confirmed else "rejected"
                )
            if account.last_transaction_hash.upper() != key.hash:
                return await self._finish_pending(key, claim_id, "rejected")
            if await self._observe_confirmation(key):
                return await self._finish_pending(key, claim_id, "confirmed")
        except Exception:
            logger.debug("Atto settlement could not confirm canonical history", exc_info=True)
        return "settlement_pending"

    async def _finish_pending(
        self, key: AttoSettlementKey, claim_id: str, state: Literal["confirmed", "rejected"]
    ) -> str | None:
        reason = "invalid_exact_atto_chain_state" if state == "rejected" else None
        resolution_id = str(uuid4())
        try:
            applied = await resolve(
                self._store.transition(key, claim_id, "pending", state, resolution_id)
            )
            return reason if applied else "duplicate_settlement"
        except Exception:
            try:
                current = await resolve(self._store.get(key))
            except Exception:
                return "settlement_pending"
            if current is not None and current.id == claim_id:
                if current.state == state and current.resolution_id == resolution_id:
                    return reason
                if current.state == "pending":
                    return "settlement_pending"
            return "duplicate_settlement"

    async def _recovery_binding(
        self,
        payload: dict[str, object],
        requirements: dict[str, object],
        context: FacilitatorContext | None,
    ) -> AttoRecoveryAttribution | None:
        if self._recovery_resolver is None:
            return None
        extensions = record(payload.get("extensions"))
        identifier: str | None = None
        if "payment-identifier" in extensions:
            info = record(record(extensions["payment-identifier"]).get("info"))
            required, value = info.get("required"), info.get("id")
            if type(required) is not bool:
                return None
            if "id" in info:
                if not isinstance(value, str) or not IDENTIFIER.fullmatch(value):
                    return None
                identifier = value
            elif required:
                return None
        binding = await resolve(self._recovery_resolver(payload, requirements, context))
        if (
            not isinstance(binding, AttoRecoveryBinding)
            or not isinstance(binding.caller_scope, str)
            or not binding.caller_scope
            or not isinstance(binding.request_binding, str)
            or not binding.request_binding
        ):
            return None
        return AttoRecoveryAttribution(binding.caller_scope, binding.request_binding, identifier)


Response = TypeVar("Response", VerifyResponse, SettleResponse)


def _run_sync(operation: Coroutine[Any, Any, Response]) -> Response:
    try:
        asyncio.get_running_loop()
    except RuntimeError:
        return asyncio.run(operation)
    # The async x402 facilitator also invokes synchronous scheme methods.
    with ThreadPoolExecutor(max_workers=1) as executor:
        return executor.submit(copy_context().run, asyncio.run, operation).result()


class ExactAttoScheme:
    """Synchronous Atto facilitator for use with x402FacilitatorSync."""

    scheme = SCHEME_EXACT
    caip_family = ATTO_CAIP_FAMILY

    def __init__(
        self,
        node: AttoNode,
        *,
        store: AttoSettlementStore,
        enable_recovery: bool = False,
        get_recovery_binding: RecoveryResolver | None = None,
    ):
        self._scheme = ExactAttoSchemeAsync(
            node,
            store=store,
            enable_recovery=enable_recovery,
            get_recovery_binding=get_recovery_binding,
        )

    def get_extra(self, network: str) -> None:
        return self._scheme.get_extra(network)

    def get_signers(self, network: str) -> list[str]:
        return self._scheme.get_signers(network)

    def verify(
        self,
        payload: PaymentPayload,
        requirements: PaymentRequirements,
        context: FacilitatorContext | None = None,
    ) -> VerifyResponse:
        return _run_sync(self._scheme.verify(payload, requirements, context))

    def settle(
        self,
        payload: PaymentPayload,
        requirements: PaymentRequirements,
        context: FacilitatorContext | None = None,
    ) -> SettleResponse:
        return _run_sync(self._scheme.settle(payload, requirements, context))

    def verify_request(
        self, request: object, context: FacilitatorContext | None = None
    ) -> VerifyResponse:
        return _run_sync(self._scheme.verify_request(request, context))

    def settle_request(
        self, request: object, context: FacilitatorContext | None = None
    ) -> SettleResponse:
        return _run_sync(self._scheme.settle_request(request, context))
