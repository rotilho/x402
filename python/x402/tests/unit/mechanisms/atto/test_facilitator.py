import asyncio
from concurrent.futures import ThreadPoolExecutor
from copy import deepcopy
from dataclasses import asdict, dataclass, replace
from unittest.mock import AsyncMock, Mock

import pytest

from x402.mechanisms.atto import (
    AttoRecoveryBinding,
    AttoSettlementClaim,
    AttoSettlementKey,
    InMemoryAttoSettlementStore,
    encode_atto_address,
)
from x402.mechanisms.atto.exact import (
    ExactAttoFacilitatorScheme,
    ExactAttoFacilitatorSchemeAsync,
)
from x402.schemas import PaymentPayload, PaymentRequirements

pytestmark = pytest.mark.asyncio

TIMESTAMP = "invalid_exact_atto_timestamp"
CHAIN_STATE = "invalid_exact_atto_chain_state"
DUPLICATE = "duplicate_settlement"
PENDING = "settlement_pending"
SETTLE_ERROR = "unexpected_settle_error"
VERIFY_ERROR = "unexpected_verify_error"

OPERATION = {"payment-identifier": {"info": {"required": True, "id": "test_operation_001"}}}


@pytest.fixture
def store():
    return InMemoryAttoSettlementStore()


@pytest.fixture
def facilitator(node, store, clock):
    return ExactAttoFacilitatorSchemeAsync(node, store=store)


async def test_verify_claim_settle_replay(facilitator, request_body, node, key, store):
    assert (await facilitator.verify_request(request_body)).is_valid
    assert store.get(key) is None
    response = await facilitator.settle_request(request_body)
    assert response.success and response.transaction == key.hash
    assert response.network == key.network
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
    assert (await facilitator.verify_request(request_body)).invalid_reason == CHAIN_STATE
    assert store.get(key).state == "confirmed"
    node.submit_transaction.assert_awaited_once()
    node.get_transaction.assert_not_awaited()


async def test_sync_entrypoints(request_body, transaction, node, store, key, clock):
    adapter = Mock()
    adapter.get_account.return_value = node.get_account.return_value
    adapter.submit_transaction.return_value = transaction
    facilitator = ExactAttoFacilitatorScheme(adapter, store=store)
    assert facilitator.get_extra(key.network) is None and facilitator.get_signers(key.network) == []
    payment = PaymentPayload.model_validate(request_body["paymentPayload"])
    requirements = PaymentRequirements.model_validate(request_body["paymentRequirements"])

    def exercise():
        assert facilitator.verify(payment, requirements).is_valid
        assert facilitator.verify_request(request_body).is_valid
        assert facilitator.settle(payment, requirements).transaction == key.hash
        assert facilitator.settle_request(request_body).error_reason == DUPLICATE

    await asyncio.to_thread(exercise)


@pytest.mark.parametrize("outer", [None, [], "bad", {"x402Version": True}, {"x402Version": 1}])
async def test_malformed_outer_envelope(facilitator, outer):
    assert (await facilitator.verify_request(outer)).invalid_reason == "invalid_x402_version"
    result = await facilitator.settle_request(outer)
    assert result.error_reason == "invalid_x402_version"
    assert result.transaction == result.network == ""


@pytest.mark.parametrize(
    ("target", "updates", "reason"),
    [
        ("payload", {"x402Version": False}, "invalid_x402_version"),
        ("terms", {"scheme": "upto", "network": "atto:unknown"}, "invalid_scheme"),
        ("terms", {"network": "atto:unknown", "asset": None}, "invalid_network"),
        ("block", {"network": "DEV", "type": "RECEIVE"}, "invalid_network"),
        ("terms", {"maxTimeoutSeconds": True}, "invalid_payment_requirements"),
        ("terms", {"extra": {"assetTransferMethod": None}}, "invalid_payment_requirements"),
        ("terms", {"extra": {"paymentFlow": "upfront"}}, "invalid_payment_requirements"),
        ("terms", {"amount": "01"}, "invalid_payment_requirements"),
        ("accepted", {"maxTimeoutSeconds": 61}, "invalid_payment_requirements"),
        ("accepted", {"scheme": "upto"}, "invalid_payment_requirements"),
        ("block", {"receiverPublicKey": None}, "invalid_payload"),
        (
            "block",
            {"receiverAddress": encode_atto_address(bytes(32)), "amount": "1"},
            "invalid_exact_atto_recipient_mismatch",
        ),
        ("block", {"amount": "500000001"}, "invalid_exact_atto_amount_mismatch"),
        ("block", {"amount": "499999999"}, "invalid_exact_atto_amount_mismatch"),
        ("transaction", {"signature": "00" * 64, "work": "00" * 8}, "invalid_exact_atto_signature"),
        ("transaction", {"work": "00" * 8}, "invalid_exact_atto_pow"),
    ],
)
async def test_offline_failure_order(facilitator, request_body, node, target, updates, reason):
    payload = request_body["paymentPayload"]
    transaction = payload["payload"]["transaction"]
    targets = {
        "payload": payload,
        "terms": request_body["paymentRequirements"],
        "transaction": transaction,
        "block": transaction["block"],
        "accepted": payload["accepted"],
    }
    targets[target].update(updates)
    assert (await facilitator.verify_request(request_body)).invalid_reason == reason
    settled = await facilitator.settle_request(request_body)
    assert settled.error_reason == reason and settled.transaction == ""
    node.get_account.assert_not_awaited()
    node.submit_transaction.assert_not_awaited()


async def test_explicit_and_default_terms_match(facilitator, request_body):
    request_body["paymentPayload"]["accepted"]["extra"] = {
        "assetTransferMethod": "native",
        "paymentFlow": "authorization",
    }
    assert (await facilitator.verify_request(request_body)).is_valid


@pytest.mark.parametrize(
    ("changes", "clock_offset", "reason"),
    [
        (None, 0, CHAIN_STATE),
        ({"height": (1 << 64) - 1}, 0, CHAIN_STATE),
        ({"last_transaction_hash": "00" * 32}, 0, CHAIN_STATE),
        ({"version": 1, "balance": 0}, 0, CHAIN_STATE),
        ({"balance": 0}, 0, "insufficient_funds"),
        ({"balance": 500_000_000}, 60_001, CHAIN_STATE),
        ({"last_transaction_timestamp": 1_789_732_800_000}, 0, TIMESTAMP),
        ({}, -60_001, TIMESTAMP),
        ({}, 60_001, TIMESTAMP),
    ],
)
async def test_preflight_returns_first_failure_and_releases(
    facilitator, request_body, node, key, store, clock, changes, clock_offset, reason
):
    node.get_account.return_value = (
        replace(node.get_account.return_value, **changes) if changes is not None else None
    )
    clock[0] += clock_offset
    assert (await facilitator.verify_request(request_body)).invalid_reason == reason
    assert (await facilitator.settle_request(request_body)).error_reason == reason
    assert store.get(key) is None
    node.submit_transaction.assert_not_awaited()


async def test_preflight_io_error_is_not_a_chain_rejection(
    facilitator, request_body, node, key, store
):
    node.get_account.side_effect = TimeoutError
    assert (await facilitator.verify_request(request_body)).invalid_reason == VERIFY_ERROR
    assert (await facilitator.settle_request(request_body)).error_reason == SETTLE_ERROR
    assert store.get(key) is None
    node.submit_transaction.assert_not_awaited()


async def test_store_required(node):
    with pytest.raises(TypeError):
        ExactAttoFacilitatorSchemeAsync(node)
    for invalid in (None, object(), {"claim": lambda: None}):
        with pytest.raises(TypeError, match="settlement store"):
            ExactAttoFacilitatorSchemeAsync(node, store=invalid)
    with pytest.raises(ValueError, match="durable store"):
        ExactAttoFacilitatorSchemeAsync(
            node,
            store=InMemoryAttoSettlementStore(),
            enable_recovery=True,
            get_recovery_binding=lambda *_: AttoRecoveryBinding("caller", "operation"),
        )


async def test_store_is_bounded_and_claims_are_atomic(key):
    store = InMemoryAttoSettlementStore(1)
    for capacity in (0, True, 1 << 53):
        with pytest.raises(ValueError):
            InMemoryAttoSettlementStore(capacity)
    claim = AttoSettlementClaim("owner", "in-flight", "terms")
    lowercase_key = AttoSettlementKey(key.network, key.hash.lower())
    other = AttoSettlementKey(key.network, "00" * 32)
    with ThreadPoolExecutor(4) as threads:

        def try_claim(index):
            return store.claim(lowercase_key, replace(claim, id=str(index)))

        results = list(threads.map(try_claim, range(16)))
    assert results.count("fresh") == 1
    stored = store.get(key)
    assert stored is not store.get(key)
    assert store.claim(other, claim) == "capacity-exceeded"
    store.release(key, "wrong-id")
    assert not store.transition(key, "wrong-id", "in-flight", "pending")
    assert store.transition(key, stored.id, "in-flight", "pending")
    store.release(key, stored.id)
    assert store.claim(other, claim) == "capacity-exceeded"
    assert store.transition(key, stored.id, "pending", "confirmed", "resolution")
    assert store.get(key).resolution_id == "resolution"
    assert store.claim(other, claim) == "fresh" and store.get(key) is None


async def test_retry_while_first_caller_is_in_flight(facilitator, request_body, node, store, key):
    started, release = asyncio.Event(), asyncio.Event()
    account = node.get_account.return_value

    async def get_account(*args):
        started.set()
        await release.wait()
        return account

    node.get_account.side_effect = get_account
    settle = asyncio.create_task(facilitator.settle_request(request_body))
    await started.wait()
    try:
        assert store.get(key).state == "in-flight"
        assert (await facilitator.verify_request(request_body)).invalid_reason == VERIFY_ERROR
        assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
        node.get_transaction.assert_not_awaited()
        node.get_account.assert_awaited_once()
    finally:
        release.set()
    assert (await settle).success
    node.submit_transaction.assert_awaited_once()


@pytest.mark.parametrize("committed", [True, False])
async def test_claim_acknowledgment_loss(
    facilitator, request_body, node, store, key, monkeypatch, committed
):
    claim = store.claim
    release = Mock(wraps=store.release)

    def lose_ack(*args):
        if committed:
            claim(*args)
        raise TimeoutError

    monkeypatch.setattr(store, "claim", lose_ack)
    monkeypatch.setattr(store, "release", release)
    assert (await facilitator.settle_request(request_body)).error_reason == SETTLE_ERROR
    release.assert_called_once()
    assert store.get(key) is None
    node.submit_transaction.assert_not_awaited()


@pytest.mark.parametrize(
    ("mode", "reason"),
    [
        ("before", SETTLE_ERROR),
        ("after", None),
        ("refused", DUPLICATE),
        ("other", DUPLICATE),
        ("read_error", SETTLE_ERROR),
        ("missing", SETTLE_ERROR),
    ],
)
async def test_promotion_outcomes(
    facilitator, request_body, store, node, key, monkeypatch, mode, reason
):
    transition = store.transition
    get = store.get
    claim = store.claim

    def promote(key, claim_id, from_state, to_state, resolution_id=None):
        if from_state != "in-flight":
            return transition(key, claim_id, from_state, to_state, resolution_id)
        if mode == "refused":
            return False
        if mode == "after":
            transition(key, claim_id, from_state, to_state)
        if mode in ("missing", "other"):
            current = get(key)
            store.release(key, claim_id)
            if mode == "other":
                claim(key, replace(current, id="winner"))
        if mode == "read_error":
            monkeypatch.setattr(store, "get", Mock(side_effect=TimeoutError))
        raise TimeoutError

    monkeypatch.setattr(store, "transition", promote)
    result = await facilitator.settle_request(request_body)
    assert result.error_reason == reason
    assert result.success == (reason is None)
    if mode == "before":
        assert get(key) is None
    assert node.submit_transaction.await_count == int(reason is None)


@pytest.mark.parametrize(
    ("outcomes", "reason"),
    [
        (["ok"], TIMESTAMP),
        (["after"], TIMESTAMP),
        (["before", "after"], TIMESTAMP),
        (["before", "ok"], TIMESTAMP),
        (["before", "before"], SETTLE_ERROR),
        (["refused"], DUPLICATE),
        (["other"], DUPLICATE),
        (["read_error"], SETTLE_ERROR),
    ],
)
async def test_expiry_after_pending_write(
    facilitator, request_body, node, store, key, clock, monkeypatch, outcomes, reason
):
    original = store.transition
    resolutions = []
    outcomes = iter(outcomes)

    def transition(key, id, from_state, to_state, resolution_id=None):
        if to_state == "pending":
            clock[0] += 60_001
            return original(key, id, from_state, to_state)
        resolutions.append(resolution_id)
        outcome = next(outcomes)
        if outcome == "ok":
            return original(key, id, from_state, to_state, resolution_id)
        if outcome == "refused":
            return False
        if outcome in ("after", "other"):
            original(
                key, id, from_state, to_state, resolution_id if outcome == "after" else "other"
            )
        if outcome == "read_error":
            monkeypatch.setattr(store, "get", Mock(side_effect=TimeoutError))
        raise TimeoutError

    monkeypatch.setattr(store, "transition", transition)
    assert (await facilitator.settle_request(request_body)).error_reason == reason
    assert len(set(resolutions)) == 1 and resolutions[0] is not None
    node.submit_transaction.assert_not_awaited()
    if reason == TIMESTAMP:
        assert store.get(key).state == "rejected"
        assert (await facilitator.verify_request(request_body)).invalid_reason == TIMESTAMP
        node.get_account.return_value = replace(node.get_account.return_value, height=2)
        assert (await facilitator.verify_request(request_body)).invalid_reason == CHAIN_STATE


async def test_lost_submit_response_resumes_pending_without_resubmitting(
    facilitator, request_body, node, transaction, clock, key, monkeypatch, store
):
    node.submit_transaction.side_effect = TimeoutError
    pending = await facilitator.settle_request(request_body)
    assert pending.error_reason == PENDING and pending.transaction == key.hash
    assert (await facilitator.verify_request(request_body)).invalid_reason == VERIFY_ERROR
    clock[0] += 300_000
    node.get_transaction.return_value = transaction
    node.get_account.side_effect = AssertionError("A confirmed retry must not read the frontier")
    monkeypatch.setattr(store, "claim", Mock(side_effect=AssertionError("Retry allocated a claim")))
    assert (await facilitator.settle_request(request_body)).success
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
    node.submit_transaction.assert_awaited_once()


@pytest.mark.parametrize(
    ("height", "matches", "history", "expected", "reads"),
    [
        (None, False, "absent", PENDING, 1),
        (1, False, "absent", PENDING, 1),
        (2, False, "absent", CHAIN_STATE, 1),
        (2, True, "absent", PENDING, 2),
        (2, True, "confirmed", None, 2),
        (3, False, "confirmed", None, 2),
        (3, False, "absent", CHAIN_STATE, 2),
        (3, False, "mismatch", PENDING, 2),
        (3, False, "failure", PENDING, 2),
    ],
)
async def test_pending_reconciles_history_and_displacement(
    facilitator,
    request_body,
    node,
    transaction,
    key,
    store,
    height,
    matches,
    history,
    expected,
    reads,
):
    account = node.get_account.return_value
    advanced = (
        replace(
            account, height=height, last_transaction_hash=key.hash.lower() if matches else "00" * 32
        )
        if height is not None
        else None
    )
    wrong = deepcopy(transaction)
    wrong["block"]["balance"] = "0"
    node.submit_transaction.return_value = wrong
    node.get_account.side_effect = [account, advanced]
    node.get_transaction.side_effect = [
        None,
        {
            "absent": None,
            "confirmed": transaction,
            "mismatch": wrong,
            "failure": TimeoutError(),
        }[history],
    ]
    result = await facilitator.settle_request(request_body)
    assert result.error_reason == expected
    assert result.success == (expected is None)
    assert node.get_transaction.await_count == reads
    assert (
        store.get(key).state
        == {None: "confirmed", CHAIN_STATE: "rejected", PENDING: "pending"}[expected]
    )


@pytest.mark.parametrize("target", ["confirmed", "rejected"])
@pytest.mark.parametrize("outcome", ["before", "after", "other", "read_error"])
async def test_terminal_write_acknowledgment(
    facilitator, request_body, node, store, key, target, outcome, monkeypatch
):
    original = store.transition
    if target == "rejected":
        account = node.get_account.return_value
        node.submit_transaction.return_value = None
        node.get_account.side_effect = [
            account,
            replace(account, height=2, last_transaction_hash="00" * 32),
        ]

    def transition(key, id, from_state, to_state, resolution_id=None):
        if to_state != target:
            return original(key, id, from_state, to_state, resolution_id)
        if outcome in ("after", "other"):
            original(
                key, id, from_state, to_state, resolution_id if outcome == "after" else "other"
            )
        if outcome == "read_error":
            monkeypatch.setattr(store, "get", Mock(side_effect=TimeoutError))
        raise TimeoutError

    monkeypatch.setattr(store, "transition", transition)
    result = await facilitator.settle_request(request_body)
    reason = {
        "before": PENDING,
        "read_error": PENDING,
        "after": None if target == "confirmed" else CHAIN_STATE,
        "other": DUPLICATE,
    }[outcome]
    assert result.error_reason == reason and result.success == (reason is None)
    assert result.transaction == (key.hash if reason in (None, PENDING) else "")


async def test_only_one_terminal_winner_after_broadcast(
    facilitator, request_body, node, transaction
):
    started, release = asyncio.Event(), asyncio.Event()

    async def submit(*args):
        started.set()
        await release.wait()
        return transaction

    node.submit_transaction.side_effect = submit
    first = asyncio.create_task(facilitator.settle_request(request_body))
    await started.wait()
    try:
        node.get_transaction.return_value = transaction
        assert (await facilitator.settle_request(request_body)).success
    finally:
        release.set()
    assert (await first).error_reason == DUPLICATE
    node.submit_transaction.assert_awaited_once()


async def test_cancelled_caller_does_not_cancel_submission(
    facilitator, request_body, node, store, key, transaction
):
    started, release = asyncio.Event(), asyncio.Event()

    async def submit(*args):
        started.set()
        await release.wait()
        return transaction

    node.submit_transaction.side_effect = submit
    first = asyncio.create_task(facilitator.settle_request(request_body))
    await started.wait()
    first.cancel()
    release.set()
    with pytest.raises(asyncio.CancelledError):
        await first
    assert store.get(key).state == "confirmed"


async def test_evicted_settlement_is_still_displaced(facilitator, request_body, node, store, key):
    assert (await facilitator.settle_request(request_body)).success
    # Simulate the documented eviction case while keeping the canonical frontier.
    small = InMemoryAttoSettlementStore(1)
    small.claim(key, store.get(key))
    small.claim(
        AttoSettlementKey(key.network, "00" * 32),
        AttoSettlementClaim("other", "rejected", "terms"),
    )
    assert small.get(key) is None
    node.get_account.return_value = replace(
        node.get_account.return_value, height=2, last_transaction_hash=key.hash
    )
    retry = ExactAttoFacilitatorSchemeAsync(node, store=small)
    assert (await retry.settle_request(request_body)).error_reason == CHAIN_STATE
    node.submit_transaction.assert_awaited_once()


@pytest.fixture
def recovery(node, store, monkeypatch, clock):
    # Test double for an operator's shared durable store.
    monkeypatch.setattr(store, "durable", True)
    binding = AsyncMock(return_value=AttoRecoveryBinding("caller", "operation"))
    return ExactAttoFacilitatorSchemeAsync(
        node, store=store, enable_recovery=True, get_recovery_binding=binding
    ), binding


@pytest.mark.parametrize(
    "info",
    [
        {"id": "test_operation_001"},
        {"required": "true"},
        {"required": True},
        {"required": False, "id": None},
        {"required": False, "id": "bad!"},
    ],
)
async def test_malformed_recovery_attribution_fails_closed(
    recovery, request_body, info, store, key, node
):
    facilitator, binding = recovery
    request_body["paymentPayload"]["extensions"] = {"payment-identifier": {"info": info}}
    assert (await facilitator.settle_request(request_body)).error_reason == SETTLE_ERROR
    binding.assert_not_awaited()
    assert store.get(key) is None
    node.submit_transaction.assert_not_awaited()


async def test_recovery_requires_original_terms_and_attribution(
    recovery, request_body, node, transaction, key, store
):
    facilitator, binding = recovery
    request_body["paymentPayload"]["extensions"] = deepcopy(OPERATION)
    assert (await facilitator.settle_request(request_body)).success
    assert store.get(key).recovery.identifier == "test_operation_001"

    result = await facilitator.verify_request(request_body)
    assert result.invalid_reason == CHAIN_STATE
    node.get_transaction.return_value = transaction
    result = await facilitator.verify_request(request_body)
    assert not result.is_valid
    assert result.invalid_reason == "invalid_exact_atto_already_settled"
    assert result.extra == {"transaction": key.hash, "network": key.network}

    for changed in (
        AttoRecoveryBinding("other-caller", "operation"),
        AttoRecoveryBinding("caller", "other-operation"),
        AttoRecoveryBinding("", "operation"),
        None,
    ):
        binding.return_value = changed
        assert (await facilitator.verify_request(request_body)).invalid_reason == CHAIN_STATE
    binding.return_value = AttoRecoveryBinding("caller", "operation")
    request_body["paymentPayload"]["extensions"]["payment-identifier"]["info"]["required"] = None
    assert (await facilitator.verify_request(request_body)).invalid_reason == CHAIN_STATE
    request_body["paymentPayload"]["extensions"] = deepcopy(OPERATION)
    request_body["paymentPayload"]["accepted"]["maxTimeoutSeconds"] = 61
    request_body["paymentRequirements"]["maxTimeoutSeconds"] = 61
    assert (await facilitator.verify_request(request_body)).invalid_reason == CHAIN_STATE
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE


async def test_existing_pending_claim_requires_original_attribution_and_terms(
    recovery, request_body, node, store, key
):
    facilitator, binding = recovery
    node.submit_transaction.return_value = None
    assert (await facilitator.settle_request(request_body)).error_reason == PENDING
    assert store.get(key).recovery.identifier is None
    request_body["paymentPayload"]["extensions"] = deepcopy(OPERATION)
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
    request_body["paymentPayload"].pop("extensions")
    binding.return_value = None
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
    binding.return_value = AttoRecoveryBinding("caller", "operation")
    request_body["paymentPayload"]["accepted"]["maxTimeoutSeconds"] += 1
    request_body["paymentRequirements"]["maxTimeoutSeconds"] += 1
    assert (await facilitator.settle_request(request_body)).error_reason == DUPLICATE
    node.submit_transaction.assert_awaited_once()


async def test_verify_never_checks_recovery_or_history_for_in_flight(
    recovery, request_body, node, store, key
):
    facilitator, binding = recovery
    store.claim(key, AttoSettlementClaim("locked", "in-flight", "terms"))
    request_body["paymentPayload"]["extensions"] = deepcopy(OPERATION)
    assert (await facilitator.verify_request(request_body)).invalid_reason == VERIFY_ERROR
    binding.assert_not_awaited()
    node.get_transaction.assert_not_awaited()


async def test_capacity_never_admits_another_send(node, request_body, key, clock):
    store = InMemoryAttoSettlementStore(1)
    other_key = AttoSettlementKey(key.network, "00" * 32)
    store.claim(other_key, AttoSettlementClaim("active", "pending", "terms"))
    facilitator = ExactAttoFacilitatorSchemeAsync(node, store=store)
    assert (await facilitator.settle_request(request_body)).error_reason == SETTLE_ERROR
    assert store.get(other_key).state == "pending"
    assert store.get(key) is None
    node.get_account.assert_not_awaited()
    node.submit_transaction.assert_not_awaited()


@pytest.mark.parametrize(("state", "reason"), [("in-flight", DUPLICATE), ("pending", None)])
async def test_claim_result_can_reveal_a_racing_settlement(
    facilitator, request_body, node, key, store, transaction, monkeypatch, state, reason
):
    claim = store.claim

    def race(key, incoming):
        competing = replace(incoming, id="winner", state=state)
        assert claim(key, competing) == "fresh"
        return claim(key, incoming)

    monkeypatch.setattr(store, "claim", race)
    node.get_transaction.return_value = transaction
    result = await facilitator.settle_request(request_body)
    assert result.error_reason == reason
    assert result.success == (reason is None)
    assert store.get(key).id == "winner"
    node.get_account.assert_not_awaited()
    node.submit_transaction.assert_not_awaited()


async def test_recovery_copies_only_original_binding_fields(recovery, request_body, store, key):
    @dataclass(frozen=True)
    class DeploymentBinding(AttoRecoveryBinding):
        extra: str = "not part of attribution"

    facilitator, binding = recovery
    binding.return_value = DeploymentBinding("caller", "operation")
    request_body["paymentPayload"]["extensions"] = deepcopy(OPERATION)
    assert (await facilitator.settle_request(request_body)).success
    assert asdict(store.get(key).recovery) == {
        "caller_scope": "caller",
        "request_binding": "operation",
        "identifier": "test_operation_001",
    }


async def test_preflight_rejection_retries_transient_release_and_allows_recovery(
    facilitator, request_body, node, key, store, transaction, clock, monkeypatch
):
    real_release = store.release
    release_calls = 0
    clock[0] = int(transaction["block"]["timestamp"]) - 600_000

    def flaky_release(claim_key, claim_id):
        nonlocal release_calls
        release_calls += 1
        if release_calls == 1:
            raise RuntimeError("transient release failure")
        return real_release(claim_key, claim_id)

    monkeypatch.setattr(store, "release", flaky_release)
    first = await facilitator.settle_request(request_body)
    assert first.error_reason == TIMESTAMP
    assert release_calls == 2
    assert store.get(key) is None
    node.submit_transaction.assert_not_awaited()

    clock[0] = int(transaction["block"]["timestamp"])
    assert (await facilitator.verify_request(request_body)).is_valid is True
    second = await facilitator.settle_request(request_body)
    assert second.success is True
    assert second.transaction == key.hash
    node.submit_transaction.assert_awaited_once()


async def test_preflight_rejection_fails_closed_when_release_stays_unavailable(
    facilitator, request_body, node, key, store, transaction, clock, monkeypatch
):
    clock[0] = int(transaction["block"]["timestamp"]) - 600_000
    monkeypatch.setattr(store, "release", Mock(side_effect=RuntimeError("store down")))
    result = await facilitator.settle_request(request_body)
    assert result.error_reason == SETTLE_ERROR
    assert store.get(key).state == "in-flight"
    node.submit_transaction.assert_not_awaited()


@pytest.mark.parametrize(
    ("relative_path", "extra_sys_path"),
    [
        ("examples/python/facilitator/advanced/all_networks.py", None),
        ("e2e/facilitators/python/main.py", "e2e/facilitators/python"),
    ],
)
def test_http_facilitator_apps_run_hooks_and_wire_errors(
    relative_path, extra_sys_path, request_body, node, transaction, key, clock, monkeypatch
):
    import importlib.util
    from pathlib import Path
    from types import SimpleNamespace

    from fastapi.testclient import TestClient

    repo_root = Path(__file__).resolve().parents[6]
    module_path = repo_root / relative_path
    if extra_sys_path is not None:
        monkeypatch.syspath_prepend(str(repo_root / extra_sys_path))
    monkeypatch.setenv("ATTO_NODE_URL", "http://127.0.0.1:1")
    monkeypatch.setenv("ATTO_NETWORK", key.network)
    monkeypatch.delenv("ATTO_RPC_URL", raising=False)
    for var in (
        "CARDANO_BLOCKFROST_PROJECT_ID",
        "CARDANO_SIGNER_SEED",
        "EVM_PRIVATE_KEY",
        "FACILITATOR_EVM_PRIVATE_KEY",
        "SVM_PRIVATE_KEY",
        "FACILITATOR_SVM_PRIVATE_KEY",
        "TVM_PRIVATE_KEY",
        "FACILITATOR_TVM_PRIVATE_KEY",
    ):
        monkeypatch.delenv(var, raising=False)

    if extra_sys_path is not None:
        monkeypatch.setenv("ATTO_RPC_URL", "http://127.0.0.1:1")

    spec = importlib.util.spec_from_file_location("atto_http_app_under_test", module_path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)

    fake_node = SimpleNamespace(
        get_account=Mock(return_value=node.get_account.return_value),
        get_transaction=Mock(return_value=None),
        submit_transaction=Mock(return_value=transaction),
    )
    monkeypatch.setattr(module.atto_facilitator._scheme, "_node", fake_node)
    clock[0] = int(transaction["block"]["timestamp"])

    events: list[str] = []
    module.facilitator.on_before_verify(lambda _ctx: events.append("before_verify"))
    module.facilitator.on_after_verify(lambda _ctx: events.append("after_verify"))
    module.facilitator.on_before_settle(lambda _ctx: events.append("before_settle"))
    module.facilitator.on_after_settle(lambda _ctx: events.append("after_settle"))

    client = TestClient(module.app)

    assert client.post("/verify", json={}).json() == {
        "isValid": False,
        "invalidReason": "invalid_x402_version",
    }
    assert client.post("/settle", json={}).json() == {
        "success": False,
        "errorReason": "invalid_x402_version",
        "transaction": "",
        "network": "",
    }

    missing_network = deepcopy(request_body)
    del missing_network["paymentRequirements"]["network"]
    assert client.post("/verify", json=missing_network).json() == {
        "isValid": False,
        "invalidReason": "invalid_network",
    }
    assert client.post("/settle", json=missing_network).json() == {
        "success": False,
        "errorReason": "invalid_network",
        "transaction": "",
        "network": "",
    }

    verify_res = client.post("/verify", json=request_body)
    assert verify_res.status_code == 200
    assert verify_res.json()["isValid"] is True

    settle_res = client.post("/settle", json=request_body)
    assert settle_res.status_code == 200
    assert settle_res.json()["success"] is True
    assert settle_res.json()["transaction"] == key.hash
    assert events == ["before_verify", "after_verify", "before_settle", "after_settle"]


@pytest.mark.parametrize(
    ("relative_path", "extra_sys_path"),
    [
        ("examples/python/facilitator/advanced/all_networks.py", None),
        ("e2e/facilitators/python/main.py", "e2e/facilitators/python"),
    ],
)
async def test_http_facilitator_apps_do_not_block_event_loop(
    relative_path, extra_sys_path, request_body, node, transaction, key, clock, monkeypatch
):
    import importlib.util
    import threading
    from pathlib import Path
    from types import SimpleNamespace

    import httpx

    repo_root = Path(__file__).resolve().parents[6]
    module_path = repo_root / relative_path
    if extra_sys_path is not None:
        monkeypatch.syspath_prepend(str(repo_root / extra_sys_path))
        monkeypatch.setenv("ATTO_RPC_URL", "http://127.0.0.1:1")
    else:
        monkeypatch.delenv("ATTO_RPC_URL", raising=False)
    monkeypatch.setenv("ATTO_NODE_URL", "http://127.0.0.1:1")
    monkeypatch.setenv("ATTO_NETWORK", key.network)
    for var in (
        "CARDANO_BLOCKFROST_PROJECT_ID",
        "CARDANO_SIGNER_SEED",
        "EVM_PRIVATE_KEY",
        "FACILITATOR_EVM_PRIVATE_KEY",
        "SVM_PRIVATE_KEY",
        "FACILITATOR_SVM_PRIVATE_KEY",
        "TVM_PRIVATE_KEY",
        "FACILITATOR_TVM_PRIVATE_KEY",
    ):
        monkeypatch.delenv(var, raising=False)

    spec = importlib.util.spec_from_file_location("atto_http_async_under_test", module_path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)

    entered = threading.Event()
    release = threading.Event()

    def slow_account(_network, _pub):
        entered.set()
        assert release.wait(timeout=2.0), "event loop was blocked waiting for Atto verify"
        return node.get_account.return_value

    fake_node = SimpleNamespace(
        get_account=slow_account,
        get_transaction=Mock(return_value=None),
        submit_transaction=Mock(return_value=transaction),
    )
    monkeypatch.setattr(module.atto_facilitator._scheme, "_node", fake_node)
    clock[0] = int(transaction["block"]["timestamp"])

    transport = httpx.ASGITransport(app=module.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        verify_task = asyncio.create_task(client.post("/verify", json=request_body))
        await asyncio.to_thread(entered.wait, 2.0)
        assert entered.is_set()
        health = await client.get("/health")
        assert health.status_code == 200
        release.set()
        verify_res = await verify_task
        assert verify_res.status_code == 200
        assert verify_res.json()["isValid"] is True
