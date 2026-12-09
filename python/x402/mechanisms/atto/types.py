"""The address-based payment profile and trusted node interfaces."""

from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from inspect import isawaitable
from typing import Literal, Protocol, TypeAlias, TypedDict, TypeVar

T = TypeVar("T")
MaybeAwaitable: TypeAlias = T | Awaitable[T]


async def resolve(result: MaybeAwaitable[T]) -> T:
    """Accept an immediate result or await an asynchronous adapter."""
    return await result if isawaitable(result) else result


def record(value: object) -> dict[str, object]:
    return value if isinstance(value, dict) else {}


class AttoSendBlock(TypedDict):
    type: Literal["SEND"]
    network: str
    version: Literal[0]
    algorithm: Literal["V1"]
    address: str
    height: str
    balance: str
    timestamp: str
    previous: str
    receiverAddress: str
    amount: str


class AttoTransaction(TypedDict):
    block: AttoSendBlock
    signature: str
    work: str


@dataclass(frozen=True)
class AttoAccount:
    height: int
    balance: int
    version: int
    last_transaction_hash: str
    last_transaction_timestamp: int


@dataclass(frozen=True)
class AttoWorkRequest:
    network: str
    timestamp: int
    previous: str


AttoWorkGenerator = Callable[[AttoWorkRequest], MaybeAwaitable[str]]


class AttoAccountReader(Protocol):
    def get_account(self, network: str, public_key: str) -> MaybeAwaitable[AttoAccount | None]:
        """Read the confirmed frontier, or return None for an unopened account."""
        ...


class AttoNode(AttoAccountReader, Protocol):
    def get_transaction(self, network: str, tx_hash: str) -> MaybeAwaitable[AttoTransaction | None]:
        """Look up a transaction in canonical history."""
        ...

    def submit_transaction(
        self, network: str, transaction: AttoTransaction
    ) -> MaybeAwaitable[AttoTransaction | None]:
        """Relay a signed transaction and return its confirmation when available."""
        ...
