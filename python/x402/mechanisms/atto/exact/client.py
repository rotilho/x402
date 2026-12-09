"""Exact Atto clients construct signed SENDs without broadcasting."""

import asyncio
from typing import Any

import httpx

from ....interfaces import PaymentPayloadContext
from ....schemas import PaymentRequirements
from ..block import decode_atto_address, decode_send_block, read_hex, to_hex
from ..constants import ATTO_NETWORKS, MAX_FUTURE_MS, SCHEME_EXACT
from ..requirements import clock_ms, validate_requirements
from ..signer import AttoSigner
from ..types import AttoAccountReader, AttoWorkGenerator, AttoWorkRequest, record, resolve
from ..work import generate_atto_work, verify_work


class ExactAttoSchemeAsync:
    """Construct exact native payments using an async node and a payer signer."""

    scheme = SCHEME_EXACT

    def __init__(
        self,
        signer: AttoSigner,
        node: AttoAccountReader,
        *,
        generate_work: AttoWorkGenerator | None = None,
        worker_url: str | None = None,
    ):
        self._signer = signer
        self._node = node
        self._worker_url = worker_url.rstrip("/") if worker_url else None
        self._generate_work = generate_work or self._work

    async def _work(self, request: AttoWorkRequest) -> str:
        if self._worker_url is None:
            return await asyncio.to_thread(generate_atto_work, request)
        async with httpx.AsyncClient(timeout=300, follow_redirects=False) as client:
            response = await client.post(
                f"{self._worker_url}/works",
                json={
                    "network": ATTO_NETWORKS[request.network].name,
                    "timestamp": request.timestamp,
                    "target": request.previous,
                },
            )
            response.raise_for_status()
        work = record(response.json()).get("work")
        if not isinstance(work, str):
            raise ValueError("Atto worker response is missing work")
        return work

    async def create_payment_payload(
        self, requirements: PaymentRequirements, context: PaymentPayloadContext | None = None
    ) -> dict[str, Any]:
        network, pay_to = requirements.network, requirements.pay_to
        if requirements.scheme != self.scheme or network not in ATTO_NETWORKS:
            raise ValueError("Expected exact payment requirements for a supported Atto network")
        amount, timeout = validate_requirements(requirements.model_dump(by_alias=True))
        if (
            context is not None
            and context.max_amount_per_payment is not None
            and amount > int(context.max_amount_per_payment)
        ):
            raise ValueError("Atto payment exceeds the client spend cap")

        address = self._signer.address
        if address == pay_to:
            raise ValueError("Atto sender and recipient must differ")
        account = await resolve(
            self._node.get_account(network, to_hex(decode_atto_address(address)))
        )
        if account is None:
            raise ValueError("Atto payer account is unopened")
        if account.balance < amount:
            raise ValueError("Insufficient Atto balance")
        if account.version > 0:
            raise ValueError("Unsupported Atto account version")

        now = clock_ms()
        timestamp = max(now, account.last_transaction_timestamp + 1)
        if timestamp > now + MAX_FUTURE_MS:
            raise ValueError("Atto sender timestamp is too far ahead")
        send = decode_send_block(
            {
                "type": "SEND",
                "network": ATTO_NETWORKS[network].name,
                "version": 0,
                "algorithm": "V1",
                "address": address,
                "height": str(account.height + 1),
                "balance": str(account.balance - amount),
                "timestamp": str(timestamp),
                "previous": account.last_transaction_hash,
                "receiverAddress": pay_to,
                "amount": str(amount),
            },
            network,
        )
        request = AttoWorkRequest(network, timestamp, send.block["previous"])
        work = read_hex(await resolve(self._generate_work(request)), 8)
        if not verify_work(request, work):
            raise ValueError("Invalid Atto work from signer")
        signature = to_hex(
            read_hex(await resolve(self._signer.sign_block_hash(send.block_hash)), 64)
        )
        if clock_ms() > timestamp + 1000 * timeout:
            raise ValueError("Atto payment expired during creation")
        return {"transaction": {"block": send.block, "signature": signature, "work": to_hex(work)}}


class ExactAttoScheme:
    """Construct exact payments with x402ClientSync."""

    scheme = SCHEME_EXACT

    def __init__(
        self,
        signer: AttoSigner,
        node: AttoAccountReader,
        *,
        generate_work: AttoWorkGenerator | None = None,
        worker_url: str | None = None,
    ):
        self._scheme = ExactAttoSchemeAsync(
            signer, node, generate_work=generate_work, worker_url=worker_url
        )

    def create_payment_payload(
        self, requirements: PaymentRequirements, context: PaymentPayloadContext | None = None
    ) -> dict[str, Any]:
        return asyncio.run(self._scheme.create_payment_payload(requirements, context))
