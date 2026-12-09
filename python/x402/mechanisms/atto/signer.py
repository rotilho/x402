"""Ed25519 signing for local payer keys."""

from typing import Protocol

from nacl.signing import SigningKey

from .block import encode_atto_address, read_hex, to_hex
from .types import MaybeAwaitable


class AttoSigner(Protocol):
    @property
    def address(self) -> str: ...

    def sign_block_hash(self, block_hash: bytes) -> MaybeAwaitable[str]: ...


class LocalAttoSigner:
    """Signs block hashes using a raw 32-byte Ed25519 seed."""

    def __init__(self, private_key: str | bytes):
        self._key = SigningKey(
            read_hex(private_key, 32) if isinstance(private_key, str) else private_key
        )
        self.address = encode_atto_address(bytes(self._key.verify_key))

    def sign_block_hash(self, block_hash: bytes) -> str:
        if len(block_hash) != 32:
            raise ValueError("An Atto block hash must have 32 bytes")
        return to_hex(self._key.sign(block_hash).signature)
