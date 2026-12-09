import base64

import pytest

from x402.mechanisms.atto import AttoWorkRequest, decode_atto_address, encode_atto_address
from x402.mechanisms.atto.block import decode_transaction, verify_signature
from x402.mechanisms.atto.constants import MAX_HEIGHT, MAX_TIMESTAMP, MIN_TIMESTAMP
from x402.mechanisms.atto.work import (
    INITIAL_INSTANT_MS,
    INITIAL_LIVE_THRESHOLD,
    generate_atto_work,
    verify_work,
    work_difficulty,
    work_threshold,
)


def test_spec_vector(transaction):
    payment = decode_transaction(transaction, "atto:local")
    assert len(payment.send.block_bytes) == 134
    assert payment.send.block_hash.hex().upper() == (
        "DEDCDD3B58E06441BD653FA01B917A943C05EAFAABF140B24BADB07B2BD2EEE0"
    )
    assert verify_signature(payment)
    request = AttoWorkRequest("atto:local", payment.send.timestamp, payment.send.block["previous"])
    assert work_difficulty(payment.work + bytes.fromhex(request.previous)) == 253745989609579
    assert verify_work(request, payment.work)
    assert not verify_work(
        AttoWorkRequest("atto:live", request.timestamp, request.previous), payment.work
    )
    assert not verify_work(request, payment.work[:-1])


def test_address_codec_checks_checksum_algorithm_and_padding(transaction):
    address = transaction["block"]["address"]
    key = decode_atto_address(address)
    assert encode_atto_address(key) == address
    alphabet = "abcdefghijklmnopqrstuvwxyz234567"
    wrong_pad = address[:-1] + alphabet[alphabet.index(address[-1]) + 1]
    decoded = base64.b32decode(address[7:].upper() + "===")
    wrong_algo = base64.b32encode(b"\1" + decoded[1:]).decode().lower().rstrip("=")
    for invalid in (
        address.upper(),
        address + "\n",
        address[:-2] + "ac",
        wrong_pad,
        "atto://" + wrong_algo,
        address + "=",
        None,
        42,
    ):
        with pytest.raises(ValueError, match="address"):
            decode_atto_address(invalid)
    with pytest.raises(ValueError, match="32 bytes"):
        encode_atto_address(b"")


@pytest.mark.parametrize(
    ("field", "value"),
    [
        ("type", "RECEIVE"),
        ("version", False),
        ("version", 0.0),
        ("version", 1),
        ("algorithm", "V2"),
        ("receiverAlgorithm", None),
        ("receiverPublicKey", None),
        ("publicKey", None),
        ("publicKey", "FF" * 32),
        ("receiverPublicKey", "FF" * 32),
        ("height", "1"),
        ("height", str(MAX_HEIGHT + 1)),
        ("height", True),
        ("balance", "18000000000000000001"),
        ("balance", "-1"),
        ("balance", "+0"),
        ("amount", "0"),
        ("amount", "01"),
        ("amount", "١"),
        ("amount", 1),
        ("amount", "9" * 21),
        ("timestamp", "-0"),
        ("timestamp", "1E0"),
        ("timestamp", str(MIN_TIMESTAMP - 1)),
        ("timestamp", str(MAX_TIMESTAMP + 1)),
        ("timestamp", "1\n"),
        ("previous", "0x" + "00" * 32),
    ],
)
def test_invalid_send_field(transaction, field, value):
    transaction["block"][field] = value
    with pytest.raises(ValueError):
        decode_transaction(transaction, "atto:local")


def test_compatibility_and_hex_are_normalized(transaction):
    canonical = decode_transaction(transaction, "atto:local")
    transaction["block"].update(
        publicKey=canonical.send.public_key.hex(),
        receiverAlgorithm="V1",
        receiverPublicKey=canonical.send.receiver_public_key.hex(),
        previous=transaction["block"]["previous"].lower(),
    )
    transaction.update(signature=transaction["signature"].lower(), work=transaction["work"].lower())
    assert decode_transaction(transaction, "atto:local") == canonical
    transaction["block"]["receiverAddress"] = transaction["block"]["address"]
    with pytest.raises(ValueError, match="sender or recipient"):
        decode_transaction(transaction, "atto:local")


@pytest.mark.parametrize("timestamp", [MIN_TIMESTAMP, MAX_TIMESTAMP])
def test_native_integer_boundaries(transaction, timestamp):
    transaction["block"].update(
        timestamp=str(timestamp), balance="18000000000000000000", height=str(MAX_HEIGHT)
    )
    decoded = decode_transaction(transaction, "atto:local")
    assert decoded.send.timestamp == timestamp
    assert decoded.send.height == MAX_HEIGHT
    assert decoded.send.balance == 18_000_000_000_000_000_000
    assert int.from_bytes(decoded.send.block_bytes[53:61], "little", signed=True) == timestamp


def test_threshold_boundaries_and_work_search(transaction):
    assert work_threshold("atto:local", INITIAL_INSTANT_MS - 1) is None
    assert work_threshold("atto:live", INITIAL_INSTANT_MS) == INITIAL_LIVE_THRESHOLD
    year_2029 = 1_861_920_000_000
    assert work_threshold("atto:beta", year_2029 - 1) == INITIAL_LIVE_THRESHOLD * 10 // 4
    assert work_threshold("atto:beta", year_2029) == INITIAL_LIVE_THRESHOLD * 10 // 5
    assert work_threshold("atto:dev", 8_640_000_000_000_000) == 0
    assert work_threshold("atto:local", MAX_TIMESTAMP) == 0
    request = AttoWorkRequest("atto:local", INITIAL_INSTANT_MS, transaction["block"]["previous"])
    assert verify_work(request, bytes.fromhex(generate_atto_work(request)))
    with pytest.raises(ValueError, match="schedule"):
        generate_atto_work(AttoWorkRequest("atto:local", 0, request.previous))
