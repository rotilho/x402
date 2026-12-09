"""Canonical Atto address and SEND block encoding."""

import base64
import re
import struct
from dataclasses import dataclass
from hashlib import blake2b

from nacl.exceptions import BadSignatureError
from nacl.signing import VerifyKey

from .constants import ATTO_MAX_AMOUNT, ATTO_NETWORKS, MAX_HEIGHT, MAX_TIMESTAMP, MIN_TIMESTAMP
from .types import AttoSendBlock, AttoTransaction, record

DECIMAL_INTEGER = re.compile(r"(?:0|-?[1-9][0-9]*)")
HEX = re.compile(r"[0-9a-fA-F]+")
ADDRESS = re.compile(r"atto://[a-z2-7]{61}")
SEND_FORMAT = struct.Struct("<BBHB32sQQq32sB32sQ")


def to_hex(value: bytes) -> str:
    return value.hex().upper()


def read_hex(value: object, size: int) -> bytes:
    if not isinstance(value, str) or len(value) != size * 2 or not HEX.fullmatch(value):
        raise ValueError(f"Expected {size} bytes of Atto hex")
    return bytes.fromhex(value)


def read_integer(value: object, minimum: int, maximum: int) -> int:
    if not isinstance(value, str) or len(value) > 20 or not DECIMAL_INTEGER.fullmatch(value):
        raise ValueError("Expected a canonical Atto decimal integer")
    integer = int(value)
    if not minimum <= integer <= maximum:
        raise ValueError("Atto integer out of range")
    return integer


def encode_atto_address(public_key: bytes) -> str:
    if len(public_key) != 32:
        raise ValueError("An Atto V1 public key must have 32 bytes")
    data = b"\0" + public_key
    checksum = blake2b(data, digest_size=5).digest()
    return "atto://" + base64.b32encode(data + checksum).decode("ascii").rstrip("=").lower()


def decode_atto_address(address: object) -> bytes:
    if not isinstance(address, str) or not ADDRESS.fullmatch(address):
        raise ValueError("Invalid Atto address")
    data = base64.b32decode(address[7:].upper() + "===")
    public_key = data[1:33]
    if data[0] != 0 or encode_atto_address(public_key) != address:
        raise ValueError("Invalid Atto address")
    return public_key


@dataclass(frozen=True)
class DecodedSendBlock:
    block: AttoSendBlock
    block_bytes: bytes
    block_hash: bytes
    public_key: bytes
    receiver_public_key: bytes
    height: int
    balance: int
    timestamp: int
    amount: int


@dataclass(frozen=True)
class DecodedAttoPayment:
    send: DecodedSendBlock
    transaction: AttoTransaction
    signature: bytes
    work: bytes


def decode_send_block(value: object, network: str) -> DecodedSendBlock:
    block = record(value)
    native = ATTO_NETWORKS[network]
    version = block.get("version")
    if (
        block.get("type") != "SEND"
        or block.get("network") != native.name
        or type(version) is not int
        or version != 0
        or block.get("algorithm") != "V1"
    ):
        raise ValueError("Invalid Atto SEND block tag, network, version, or algorithm")
    address, receiver = block.get("address"), block.get("receiverAddress")
    public_key = decode_atto_address(address)
    receiver_key = decode_atto_address(receiver)
    if (
        public_key == receiver_key
        or ("publicKey" in block and read_hex(block["publicKey"], 32) != public_key)
        or ("receiverAlgorithm" in block and block["receiverAlgorithm"] != "V1")
        or (
            "receiverPublicKey" in block
            and read_hex(block["receiverPublicKey"], 32) != receiver_key
        )
    ):
        raise ValueError("Invalid Atto sender or recipient fields")
    height = read_integer(block.get("height"), 2, MAX_HEIGHT)
    balance = read_integer(block.get("balance"), 0, ATTO_MAX_AMOUNT)
    timestamp = read_integer(block.get("timestamp"), MIN_TIMESTAMP, MAX_TIMESTAMP)
    amount = read_integer(block.get("amount"), 1, ATTO_MAX_AMOUNT)
    previous = read_hex(block.get("previous"), 32)
    block_bytes = SEND_FORMAT.pack(
        2,
        native.byte,
        0,
        0,
        public_key,
        height,
        balance,
        timestamp,
        previous,
        0,
        receiver_key,
        amount,
    )
    normalized = AttoSendBlock(
        type="SEND",
        network=native.name,
        version=0,
        algorithm="V1",
        address=str(address),
        height=str(height),
        balance=str(balance),
        timestamp=str(timestamp),
        previous=to_hex(previous),
        receiverAddress=str(receiver),
        amount=str(amount),
    )
    return DecodedSendBlock(
        normalized,
        block_bytes,
        blake2b(block_bytes, digest_size=32).digest(),
        public_key,
        receiver_key,
        height,
        balance,
        timestamp,
        amount,
    )


def decode_transaction(value: object, network: str) -> DecodedAttoPayment:
    transaction = record(value)
    send = decode_send_block(transaction.get("block"), network)
    signature = read_hex(transaction.get("signature"), 64)
    work = read_hex(transaction.get("work"), 8)
    normalized = AttoTransaction(block=send.block, signature=to_hex(signature), work=to_hex(work))
    return DecodedAttoPayment(send, normalized, signature, work)


def verify_signature(payment: DecodedAttoPayment) -> bool:
    try:
        VerifyKey(payment.send.public_key).verify(payment.send.block_hash, payment.signature)
    except BadSignatureError:
        return False
    return True
