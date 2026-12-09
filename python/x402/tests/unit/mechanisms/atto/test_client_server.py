import json
from dataclasses import replace
from unittest.mock import AsyncMock, Mock

import httpx
import pytest

from x402.interfaces import PaymentPayloadContext
from x402.mechanisms.atto import LocalAttoSigner
from x402.mechanisms.atto.block import decode_transaction, verify_signature
from x402.mechanisms.atto.exact import ExactAttoClientSchemeAsync, ExactAttoServerScheme
from x402.mechanisms.atto.exact import client as client_module
from x402.schemas import AssetAmount, PaymentRequirements, SupportedKind


@pytest.fixture
def client_parts(requirements, node, transaction, monkeypatch, clock):
    signer = LocalAttoSigner("01" * 32)
    work = AsyncMock(return_value=transaction["work"])
    monkeypatch.setattr(client_module, "clock_ms", lambda: clock[0])
    scheme = ExactAttoClientSchemeAsync(signer, node, generate_work=work)
    return scheme, signer, PaymentRequirements.model_validate(requirements), work


@pytest.mark.asyncio
async def test_async_client_signs_native_send_with_monotonic_time(client_parts, node, transaction):
    scheme, signer, requirements, work = client_parts
    current = node.get_account.return_value
    current = replace(
        current,
        height=2**53,
        balance=17_999_999_999_999_999_999,
        last_transaction_timestamp=int(transaction["block"]["timestamp"]),
    )
    node.get_account.return_value = current
    payload = await scheme.create_payment_payload(requirements)
    payment = decode_transaction(payload["transaction"], requirements.network)
    assert payment.send.block["address"] == signer.address
    assert payment.send.height == current.height + 1
    assert payment.send.balance == current.balance - int(requirements.amount)
    assert payment.send.timestamp == current.last_transaction_timestamp + 1
    assert verify_signature(payment)
    work.assert_awaited_once()
    node.submit_transaction.assert_not_awaited()


@pytest.mark.parametrize(
    ("case", "error"),
    [
        ("network", "supported Atto"),
        ("method", "native method"),
        ("cap", "spend cap"),
        ("self", "recipient must differ"),
        ("unopened", "unopened"),
        ("funds", "balance"),
        ("version", "account version"),
        ("future", "too far ahead"),
        ("pow", "Invalid Atto work"),
        ("expired", "expired during creation"),
    ],
)
@pytest.mark.asyncio
async def test_client_rejects_bad_terms_state_and_work(client_parts, node, clock, case, error):
    scheme, signer, requirements, work = client_parts
    changes = {
        "network": {"network": "atto:unknown"},
        "method": {"extra": {"assetTransferMethod": "erc20"}},
        "self": {"pay_to": signer.address},
    }
    context = PaymentPayloadContext(max_amount_per_payment="1") if case == "cap" else None
    requirements = requirements.model_copy(update=changes.get(case, {}))
    if case == "unopened":
        node.get_account.return_value = None
    elif case in ("funds", "version", "future"):
        node.get_account.return_value = replace(
            node.get_account.return_value,
            **{
                "funds": {"balance": 0},
                "version": {"version": 1},
                "future": {"last_transaction_timestamp": clock[0] + 60_000},
            }[case],
        )
    elif case == "pow":
        work.return_value = "00" * 8
    elif case == "expired":
        valid_work = work.return_value

        def late(_request):
            clock[0] += 60_001
            return valid_work

        work.side_effect = late
    with pytest.raises(ValueError, match=error):
        await scheme.create_payment_payload(requirements, context)
    node.submit_transaction.assert_not_awaited()


@pytest.mark.asyncio
@pytest.mark.parametrize("valid", [False, True])
async def test_worker_url_is_configurable_and_worker_response_is_checked(
    client_parts, node, transaction, monkeypatch, valid
):
    _, signer, requirements, _ = client_parts

    def worker(request):
        assert request.url == "https://worker.example/works"
        assert json.loads(request.content) == {
            "network": "LOCAL",
            "timestamp": int(transaction["block"]["timestamp"]),
            "target": transaction["block"]["previous"],
        }
        return httpx.Response(200, json={"work": transaction["work"] if valid else False})

    http = httpx.AsyncClient
    monkeypatch.setattr(
        client_module.httpx,
        "AsyncClient",
        lambda **kw: http(transport=httpx.MockTransport(worker), **kw),
    )
    scheme = ExactAttoClientSchemeAsync(signer, node, worker_url="https://worker.example/")
    if valid:
        payload = await scheme.create_payment_payload(requirements)
        assert payload["transaction"]["work"] == transaction["work"]
    else:
        with pytest.raises(ValueError, match="missing work"):
            await scheme.create_payment_payload(requirements)


def test_server_prices_and_native_authorization(requirements):
    server = ExactAttoServerScheme()
    network = requirements["network"]
    assert server.default_asset_transfer_method == "native"
    assert server.payment_flows["native"]["supported"] == ("authorization",)
    assert server.get_asset_decimals("atto", network) == 9
    assert server.get_asset_decimals("USD", network) is None
    assert server.get_asset_decimals("atto", "atto:unknown") is None
    amount = AssetAmount(asset="atto", amount="1000000", extra={"catalog": True})
    assert server.parse_price(amount, network) is amount
    assert server.parse_price(amount.model_dump(), network) == amount
    with pytest.raises(ValueError, match="explicit atomic"):
        server.parse_price("$1", network)
    with pytest.raises(ValueError, match="canonical"):
        server.parse_price({"asset": "atto", "amount": "01"}, network)
    with pytest.raises(ValueError, match="Unsupported"):
        server.parse_price(amount, "atto:unknown")
    first = Mock(return_value=None)
    second = Mock(return_value=amount)
    server.register_money_parser(first).register_money_parser(second)
    assert server.parse_price("$1", network) is amount
    first.assert_called_once()
    second.assert_called_once()
    terms = PaymentRequirements.model_validate(requirements)
    kind = SupportedKind(x402_version=2, scheme="exact", network=network)
    assert server.enhance_payment_requirements(terms, kind, []) is terms
    with pytest.raises(ValueError, match="authorization"):
        server.enhance_payment_requirements(
            terms.model_copy(update={"extra": {"paymentFlow": "escrow"}}), kind, []
        )
    with pytest.raises(ValueError, match="supported Atto"):
        server.enhance_payment_requirements(terms.model_copy(update={"scheme": "upto"}), kind, [])
