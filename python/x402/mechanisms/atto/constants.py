"""Native Atto protocol constants."""

from dataclasses import dataclass

ATTO_ASSET = "atto"
ATTO_DECIMALS = 9
ATTO_CAIP_FAMILY = "atto:*"
ATTO_MAX_AMOUNT = 18_000_000_000_000_000_000
MAX_HEIGHT = (1 << 64) - 1
MIN_TIMESTAMP = -(1 << 63)
MAX_TIMESTAMP = (1 << 63) - 1
MAX_FUTURE_MS = 60_000
SCHEME_EXACT = "exact"


@dataclass(frozen=True)
class NativeNetwork:
    name: str
    byte: int
    threshold_factor: int


ATTO_NETWORKS = {
    "atto:live": NativeNetwork("LIVE", 0, 1),
    "atto:beta": NativeNetwork("BETA", 1, 10),
    "atto:dev": NativeNetwork("DEV", 2, 100),
    "atto:local": NativeNetwork("LOCAL", 3, 100_000),
}


def is_atto_network(network: object) -> bool:
    return isinstance(network, str) and network in ATTO_NETWORKS
