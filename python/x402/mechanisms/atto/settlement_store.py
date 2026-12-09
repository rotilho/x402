"""Atomic settlement claims. Production stores must be shared and durable."""

from copy import deepcopy
from dataclasses import dataclass, replace
from threading import Lock
from typing import ClassVar, Literal, NamedTuple, Protocol

from .types import MaybeAwaitable


class AttoSettlementKey(NamedTuple):
    network: str
    hash: str


AttoSettlementState = Literal["in-flight", "pending", "confirmed", "rejected"]


@dataclass(frozen=True)
class AttoRecoveryBinding:
    """Authenticated caller scope and original application-operation fingerprint."""

    caller_scope: str
    request_binding: str


@dataclass(frozen=True)
class AttoRecoveryAttribution(AttoRecoveryBinding):
    identifier: str | None


@dataclass(frozen=True)
class AttoSettlementClaim:
    id: str
    state: AttoSettlementState
    terms: str
    recovery: AttoRecoveryAttribution | None = None
    resolution_id: str | None = None


ClaimResult = Literal["fresh", "capacity-exceeded"] | AttoSettlementClaim


class AttoSettlementStore(Protocol):
    """Persist claims across replicas and enforce uniqueness on (network, hash).

    Compare claim id and state atomically on transitions and releases. Persist a
    terminal resolution id with the state change. Keep unresolved claims until
    reconciliation and preserve replay protection across eviction and restart.
    Recovery requires a store that advertises `durable = True`.
    """

    def get(self, key: AttoSettlementKey) -> MaybeAwaitable[AttoSettlementClaim | None]: ...

    def claim(
        self, key: AttoSettlementKey, claim: AttoSettlementClaim
    ) -> MaybeAwaitable[ClaimResult]:
        """Atomically store a new claim and attribution or return the existing claim."""
        ...

    def transition(
        self,
        key: AttoSettlementKey,
        id: str,
        from_state: AttoSettlementState,
        to_state: AttoSettlementState,
        resolution_id: str | None = None,
    ) -> MaybeAwaitable[bool]:
        """Update only a matching claim and report whether this caller applied the change."""
        ...

    def release(self, key: AttoSettlementKey, id: str) -> MaybeAwaitable[None]:
        """Delete only the matching in-flight claim."""
        ...


class InMemoryAttoSettlementStore:
    """Bounded, process-local development store usable from sync and async schemes."""

    durable: ClassVar[bool] = False

    def __init__(self, max_entries: int = 4096):
        if type(max_entries) is not int or not 1 <= max_entries <= (1 << 53) - 1:
            raise ValueError("Atto settlement store capacity must be a positive safe integer")
        self._max_entries = max_entries
        self._claims: dict[AttoSettlementKey, AttoSettlementClaim] = {}
        self._lock = Lock()

    @staticmethod
    def _normalize(key: AttoSettlementKey) -> AttoSettlementKey:
        return AttoSettlementKey(key.network, key.hash.upper())

    def get(self, key: AttoSettlementKey) -> AttoSettlementClaim | None:
        with self._lock:
            return deepcopy(self._claims.get(self._normalize(key)))

    def claim(self, key: AttoSettlementKey, claim: AttoSettlementClaim) -> ClaimResult:
        key = self._normalize(key)
        with self._lock:
            existing = self._claims.get(key)
            if existing is not None:
                return deepcopy(existing)
            if len(self._claims) >= self._max_entries:
                terminal = next(
                    (
                        k
                        for k, stored in self._claims.items()
                        if stored.state in ("confirmed", "rejected")
                    ),
                    None,
                )
                if terminal is None:
                    return "capacity-exceeded"
                del self._claims[terminal]
            self._claims[key] = deepcopy(claim)
            return "fresh"

    def transition(
        self,
        key: AttoSettlementKey,
        id: str,
        from_state: AttoSettlementState,
        to_state: AttoSettlementState,
        resolution_id: str | None = None,
    ) -> bool:
        key = self._normalize(key)
        with self._lock:
            claim = self._claims.get(key)
            if claim is None or claim.id != id or claim.state != from_state:
                return False
            self._claims[key] = replace(
                claim,
                state=to_state,
                resolution_id=claim.resolution_id if resolution_id is None else resolution_id,
            )
            return True

    def release(self, key: AttoSettlementKey, id: str) -> None:
        key = self._normalize(key)
        with self._lock:
            claim = self._claims.get(key)
            if claim is not None and claim.id == id and claim.state == "in-flight":
                del self._claims[key]
