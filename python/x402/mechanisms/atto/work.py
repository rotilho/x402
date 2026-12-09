"""Atto proof-of-work validation and bounded CPU search."""

import math
import struct
from datetime import datetime, timezone
from hashlib import blake2b

from .block import read_hex, to_hex
from .constants import ATTO_NETWORKS
from .types import AttoWorkRequest

INITIAL_INSTANT_MS = 1_704_067_200_000
INITIAL_LIVE_THRESHOLD = 8_589_934_591
# By 2200 every network's divisor exceeds its initial threshold.
ZERO_THRESHOLD_MS = 7_258_118_400_000


def work_threshold(network: str, timestamp: int) -> int | None:
    if timestamp < INITIAL_INSTANT_MS:
        return None
    if timestamp >= ZERO_THRESHOLD_MS:
        return 0
    years = datetime.fromtimestamp(timestamp // 1000, tz=timezone.utc).year - 2024
    initial = INITIAL_LIVE_THRESHOLD * ATTO_NETWORKS[network].threshold_factor
    return initial // math.isqrt(1 << years)


def work_difficulty(data: bytes | bytearray) -> int:
    return int.from_bytes(blake2b(data, digest_size=8).digest(), "little")


def verify_work(request: AttoWorkRequest, work: bytes) -> bool:
    threshold = work_threshold(request.network, request.timestamp)
    return (
        threshold is not None
        and len(work) == 8
        and work_difficulty(work + read_hex(request.previous, 32)) <= threshold
    )


def generate_atto_work(request: AttoWorkRequest) -> str:
    """Search up to one million nonces for work on a development network."""
    threshold = work_threshold(request.network, request.timestamp)
    if threshold is None:
        raise ValueError("Timestamp is outside the Atto work schedule")
    data = bytearray(8) + read_hex(request.previous, 32)
    for nonce in range(1_000_000):
        struct.pack_into("<Q", data, 0, nonce)
        if work_difficulty(data) <= threshold:
            return to_hex(bytes(data[:8]))
    raise ValueError("Atto CPU work search exhausted. Configure a work generator or worker URL")
