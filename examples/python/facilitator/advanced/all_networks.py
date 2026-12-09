"""All Networks Facilitator Example.

Demonstrates how to create a facilitator that supports all available networks with
optional chain configuration via environment variables.

New chain support should be added here in alphabetic order by network prefix
(e.g., "cardano" before "eip155" before "solana" before "tvm").
"""

import asyncio
import os
import sys
from typing import Annotated, Any

from dotenv import load_dotenv
from fastapi import Body, FastAPI, HTTPException
from fastapi.exceptions import RequestValidationError
from pydantic import BaseModel, ValidationError
from solders.keypair import Keypair

from x402 import x402Facilitator
from x402.mechanisms.atto import (
    AttoNodeClient,
    InMemoryAttoSettlementStore,
    is_atto_network,
)
from x402.mechanisms.atto.exact import ExactAttoFacilitatorScheme
from x402.mechanisms.atto.exact.validate import Rejected, validate_offline
from x402.mechanisms.cardano import (
    BlockfrostConfig,
    CardanoProviderConfig,
    FacilitatorCardanoSignerConfig,
    to_facilitator_cardano_signer,
)
from x402.mechanisms.cardano.exact import ExactCardanoFacilitatorScheme
from x402.mechanisms.evm import FacilitatorWeb3Signer
from x402.mechanisms.evm.exact.facilitator import ExactEvmScheme, ExactEvmSchemeConfig
from x402.mechanisms.svm import FacilitatorKeypairSigner
from x402.mechanisms.svm.exact.facilitator import ExactSvmScheme
from x402.mechanisms.tvm import (
    TVM_PROVIDER_TONAPI,
    TVM_TESTNET,
    FacilitatorHighloadV3Signer,
    HighloadV3Config,
)
from x402.mechanisms.tvm.exact.facilitator import ExactTvmScheme

# Load environment variables
load_dotenv()

# Configuration
PORT = int(os.environ.get("PORT", "4022"))

# Configuration - optional per network
atto_node_url = os.getenv("ATTO_NODE_URL")
cardano_project_id = os.getenv("BLOCKFROST_PROJECT_ID")
evm_private_key = os.environ.get("EVM_PRIVATE_KEY")
svm_private_key = os.environ.get("SVM_PRIVATE_KEY")
tvm_private_key = os.environ.get("TVM_PRIVATE_KEY")

# Validate at least one network is configured
if not any((atto_node_url, cardano_project_id, evm_private_key, svm_private_key, tvm_private_key)):
    print(
        "❌ Configure ATTO_NODE_URL, BLOCKFROST_PROJECT_ID, EVM_PRIVATE_KEY, SVM_PRIVATE_KEY, or TVM_PRIVATE_KEY"
    )
    sys.exit(1)

# Network configuration
ATTO_NETWORK = os.getenv("ATTO_NETWORK", "atto:beta")
CARDANO_NETWORK = os.getenv("CARDANO_NETWORK", "cardano:preprod")
EVM_NETWORK = os.environ.get("EVM_NETWORK", "eip155:84532")  # Base Sepolia
SVM_NETWORK = os.environ.get("SVM_NETWORK", "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1")
TVM_NETWORK = os.environ.get("TVM_NETWORK", TVM_TESTNET)

# Initialize signers based on available keys
cardano_signer = None
evm_signer = None
svm_signer = None
tvm_signer = None

if cardano_project_id:
    cardano_signer = to_facilitator_cardano_signer(
        FacilitatorCardanoSignerConfig(
            CARDANO_NETWORK,
            CardanoProviderConfig(
                blockfrost=BlockfrostConfig(
                    os.getenv("CARDANO_RPC_URL", "https://cardano-preprod.blockfrost.io/api/v0"),
                    cardano_project_id,
                )
            ),
            await_confirmation=False,
        )
    )

if evm_private_key:
    evm_signer = FacilitatorWeb3Signer(
        private_key=evm_private_key,
        rpc_url=os.environ.get("EVM_RPC_URL", "https://sepolia.base.org"),
    )
    print(f"EVM Facilitator account: {evm_signer.get_addresses()[0]}")

if svm_private_key:
    svm_keypair = Keypair.from_base58_string(svm_private_key)
    svm_signer = FacilitatorKeypairSigner(svm_keypair)
    print(f"SVM Facilitator account: {svm_signer.get_addresses()[0]}")

if tvm_private_key:
    tvm_config = HighloadV3Config.from_private_key(tvm_private_key)
    tvm_provider = (os.environ.get("TVM_PROVIDER") or "").strip().lower()
    tvm_config.provider = tvm_provider or tvm_config.provider
    tvm_config.api_key = (
        os.environ.get("TONAPI_API_KEY")
        if tvm_provider == TVM_PROVIDER_TONAPI
        else os.environ.get("TONCENTER_API_KEY")
    )
    tvm_config.provider_base_url = (
        os.environ.get("TONAPI_BASE_URL")
        if tvm_provider == TVM_PROVIDER_TONAPI
        else os.environ.get("TONCENTER_BASE_URL")
    )
    tvm_signer = FacilitatorHighloadV3Signer({TVM_NETWORK: tvm_config})
    print(f"TVM Facilitator account: {tvm_signer.get_addresses()[0]}")


# Async hook functions for the facilitator
async def before_verify_hook(ctx):
    print(f"Before verify: {ctx.payment_payload}")


async def after_verify_hook(ctx):
    print(f"After verify: {ctx.result}")


async def verify_failure_hook(ctx):
    print(f"Verify failure: {ctx.error}")


async def before_settle_hook(ctx):
    print(f"Before settle: {ctx.payment_payload}")


async def after_settle_hook(ctx):
    print(f"After settle: {ctx.result}")


async def settle_failure_hook(ctx):
    print(f"Settle failure: {ctx.error}")


# Initialize the x402 Facilitator
facilitator = (
    x402Facilitator()
    .on_before_verify(before_verify_hook)
    .on_after_verify(after_verify_hook)
    .on_verify_failure(verify_failure_hook)
    .on_before_settle(before_settle_hook)
    .on_after_settle(after_settle_hook)
    .on_settle_failure(settle_failure_hook)
)

# Register schemes based on available signers
atto_facilitator = None
if atto_node_url:
    if not is_atto_network(ATTO_NETWORK):
        raise ValueError(f"Unsupported Atto network: {ATTO_NETWORK}")
    atto_store = InMemoryAttoSettlementStore()
    atto_nodes = {ATTO_NETWORK: atto_node_url}
    atto_facilitator = ExactAttoFacilitatorScheme(AttoNodeClient(atto_nodes), store=atto_store)
    facilitator.register([ATTO_NETWORK], atto_facilitator)

if cardano_signer is not None:
    facilitator.register([CARDANO_NETWORK], ExactCardanoFacilitatorScheme(cardano_signer))

if evm_signer:
    config = ExactEvmSchemeConfig(
        # Add trusted ERC-6492 factory addresses here (e.g. your chosen ERC-4337 smart wallet factory).
        # A non-empty list enables smart wallet deployment; an empty list denies all factory calls.
        eip6492_allowed_factories=[],
    )
    facilitator.register([EVM_NETWORK], ExactEvmScheme(evm_signer, config))

if svm_signer:
    facilitator.register([SVM_NETWORK], ExactSvmScheme(svm_signer))
if tvm_signer:
    facilitator.register(
        [TVM_NETWORK],
        ExactTvmScheme(tvm_signer),
    )


class PaymentRequest(BaseModel):
    paymentPayload: dict
    paymentRequirements: dict


def _atto_dispatch(body: Any) -> tuple[str | None, str | None, str] | None:
    if not isinstance(body, dict) or not body:
        return "invalid_x402_version", None, ""
    requirements = body.get("paymentRequirements")
    payload = body.get("paymentPayload")
    req_network = requirements.get("network") if isinstance(requirements, dict) else None
    accepted = payload.get("accepted") if isinstance(payload, dict) else None
    accepted_network = accepted.get("network") if isinstance(accepted, dict) else None
    if not any(
        isinstance(net, str) and net.startswith("atto:") for net in (req_network, accepted_network)
    ):
        return None
    network = req_network if isinstance(req_network, str) else ""
    inner_version = payload.get("x402Version") if isinstance(payload, dict) else None
    if any(
        type(version) is not int or version != 2
        for version in (body.get("x402Version"), inner_version)
    ):
        return "invalid_x402_version", None, network
    if not isinstance(requirements, dict) or requirements.get("scheme") != "exact":
        return "invalid_scheme", None, network
    if atto_facilitator is None or req_network != ATTO_NETWORK:
        return "invalid_network", None, network
    checked = validate_offline(payload if isinstance(payload, dict) else {}, requirements)
    if isinstance(checked, Rejected):
        return checked.reason, checked.payer, req_network
    return None, None, req_network


def _atto_error(
    reason: str, payer: str | None, network: str | None = None
) -> dict[str, Any]:
    response: dict[str, Any] = (
        {"isValid": False, "invalidReason": reason}
        if network is None
        else {"success": False, "errorReason": reason, "transaction": "", "network": network}
    )
    if payer is not None:
        response["payer"] = payer
    return response


def _parse_payment_request(body: Any) -> PaymentRequest:
    try:
        return PaymentRequest.model_validate(body)
    except ValidationError as exc:
        raise RequestValidationError(exc.errors()) from exc


# Initialize FastAPI app
app = FastAPI(
    title="All Networks Facilitator",
    description="Verifies and settles x402 payments onchain with optional Atto/Cardano/EVM/SVM/TVM support",
    version="2.0.0",
)


@app.post("/verify")
async def verify(body: Annotated[Any, Body()] = None):
    """Verify a payment against requirements.

    Args:
        body: Payment payload and requirements to verify.

    Returns:
        VerifyResponse with isValid and payer (if valid) or invalidReason.
    """
    dispatch = _atto_dispatch(body)
    is_atto = dispatch is not None
    if dispatch is not None and dispatch[0] is not None:
        return _atto_error(dispatch[0], dispatch[1])

    request = _parse_payment_request(body)
    try:
        from x402.schemas import parse_payment_payload, parse_payment_requirements

        # Parse payload (auto-detects V1/V2) and requirements (based on payload version)
        payload = parse_payment_payload(request.paymentPayload)
        requirements = parse_payment_requirements(payload.x402_version, request.paymentRequirements)
    except (ValidationError, ValueError) as e:
        if is_atto:
            return _atto_error("invalid_payload", None)
        print(f"Verify error: {e}")
        raise HTTPException(status_code=400, detail=str(e)) from e

    try:
        # Verify payment (await async method)
        if requirements.network.split(":", 1)[0] in ("atto", "cardano", "cip34"):
            # Synchronous Atto/Cardano RPC calls must not block the request loop.
            response = await asyncio.to_thread(
                lambda: asyncio.run(facilitator.verify(payload, requirements))
            )
        else:
            response = await facilitator.verify(payload, requirements)

        return response.model_dump(by_alias=True, exclude_none=True)
    except Exception as e:
        print(f"Verify error: {e}")
        raise HTTPException(status_code=500, detail=str(e)) from e


@app.post("/settle")
async def settle(body: Annotated[Any, Body()] = None):
    """Settle a payment onchain.

    Args:
        body: Payment payload and requirements to settle.

    Returns:
        SettleResponse with success, transaction, network, and payer.
    """
    dispatch = _atto_dispatch(body)
    if dispatch is not None and dispatch[0] is not None:
        return _atto_error(dispatch[0], dispatch[1], dispatch[2])

    request = _parse_payment_request(body)
    try:
        from x402.schemas import parse_payment_payload, parse_payment_requirements

        # Parse payload (auto-detects V1/V2) and requirements (based on payload version)
        payload = parse_payment_payload(request.paymentPayload)
        requirements = parse_payment_requirements(payload.x402_version, request.paymentRequirements)
    except (ValidationError, ValueError) as e:
        if dispatch is not None:
            return _atto_error("invalid_payload", None, dispatch[2])
        print(f"Settle error: {e}")
        raise HTTPException(status_code=400, detail=str(e)) from e

    try:
        # Settle payment (await async method)
        if requirements.network.split(":", 1)[0] in ("atto", "cardano", "cip34"):
            # These hooks and the synchronous Atto/Cardano signer run in the worker loop.
            response = await asyncio.to_thread(
                lambda: asyncio.run(facilitator.settle(payload, requirements))
            )
        else:
            response = await facilitator.settle(payload, requirements)

        return response.model_dump(by_alias=True, exclude_none=True)
    except Exception as e:
        print(f"Settle error: {e}")

        # Check if this was an abort from hook
        if "aborted" in str(e).lower():
            from x402.schemas import SettleResponse

            abort = SettleResponse(
                success=False,
                error_reason=str(e),
                network=request.paymentPayload.get("accepted", {}).get("network", "unknown"),
                transaction="",
            )
            return abort.model_dump(by_alias=True, exclude_none=True)

        raise HTTPException(status_code=500, detail=str(e)) from e


@app.get("/supported")
async def supported():
    """Get supported payment kinds and extensions.

    Returns:
        SupportedResponse with kinds, extensions, and signers.
    """
    try:
        response = facilitator.get_supported()

        return {
            "kinds": [k.model_dump(by_alias=True, exclude_none=True) for k in response.kinds],
            "extensions": response.extensions,
            "signers": response.signers,
        }
    except Exception as e:
        print(f"Supported error: {e}")
        raise HTTPException(status_code=500, detail=str(e)) from e


@app.get("/health")
async def health():
    """Health check endpoint."""
    return {"status": "ok"}


if __name__ == "__main__":
    import uvicorn

    supported_networks = [k.network for k in facilitator.get_supported().kinds]
    print(f"🚀 All Networks Facilitator listening on http://0.0.0.0:{PORT}")
    print(f"   Supported networks: {', '.join(supported_networks)}")
    print()
    uvicorn.run(app, host="0.0.0.0", port=PORT)
