"""Own-device trust and server key backup helpers for the standalone client."""

import base64
import binascii
import functools
import json
from typing import Any

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

RECOVERY_ALPHABET = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"


def signed_by(value: dict[str, Any], user: str, key_id: str, public_key: str) -> bool:
    signature = value.get("signatures", {}).get(user, {}).get(key_id)
    if not isinstance(signature, str):
        return False
    payload = json.dumps(
        {key: item for key, item in value.items() if key not in ("signatures", "unsigned")},
        sort_keys=True,
        separators=(",", ":"),
        ensure_ascii=False,
    ).encode()
    try:
        public = base64.b64decode(public_key + "=" * (-len(public_key) % 4), validate=True)
        raw = base64.b64decode(signature + "=" * (-len(signature) % 4), validate=True)
        Ed25519PublicKey.from_public_bytes(public).verify(raw, payload)
    except (InvalidSignature, ValueError, binascii.Error):
        return False
    return True


def own_device_is_cross_signed(response: dict[str, Any], *, user: str, device, pinned_master: str) -> bool:
    """True only if the pinned master key vouches for this exact device."""
    if not pinned_master or getattr(device, "user_id", None) != user or getattr(device, "deleted", True):
        return False
    if str(getattr(device, "trust_state", "")).rsplit(".", 1)[-1].lower() == "blacklisted":
        return False
    master = response.get("master_keys", {}).get(user, {})
    master_id = "ed25519:" + pinned_master
    if master.get("keys", {}).get(master_id) != pinned_master:
        return False
    if not signed_by(master, user, master_id, pinned_master):
        return False
    signer = response.get("self_signing_keys", {}).get(user, {})
    signer_keys = signer.get("keys", {})
    if not signed_by(signer, user, master_id, pinned_master) or len(signer_keys) != 1:
        return False
    signer_id, signer_public = next(iter(signer_keys.items()))
    if signer_id != "ed25519:" + signer_public:
        return False
    device_id = getattr(device, "id", None)
    published = response.get("device_keys", {}).get(user, {}).get(device_id, {})
    keys = published.get("keys", {})
    if published.get("user_id") != user or published.get("device_id") != device_id:
        return False
    if keys.get(f"ed25519:{device_id}") != getattr(device, "ed25519", None):
        return False
    if keys.get(f"curve25519:{device_id}") != getattr(device, "curve25519", None):
        return False
    return signed_by(published, user, f"ed25519:{device_id}", device.ed25519) and signed_by(
        published, user, signer_id, signer_public
    )


def decode_recovery_key(value: str) -> bytes:
    number = 0
    for char in "".join(value.split()):
        number = number * 58 + RECOVERY_ALPHABET.index(char)
    data = number.to_bytes((number.bit_length() + 7) // 8, "big")
    if len(data) != 35 or data[:2] != b"\x8b\x01" or functools.reduce(lambda a, b: a ^ b, data, 0):
        raise ValueError("Invalid Matrix recovery key format/checksum")
    return data[2:34]


def decrypt_backup_record(decryptor, data: dict[str, Any], room_id: str, session_id: str) -> dict[str, Any]:
    import vodozemac

    encrypted = data["session_data"]
    message = vodozemac.Message.from_base64(encrypted["ciphertext"], encrypted["mac"], encrypted["ephemeral"])
    payload = json.loads(decryptor.decrypt(message))
    required = (
        "algorithm",
        "session_key",
        "sender_key",
        "sender_claimed_keys",
        "forwarding_curve25519_key_chain",
    )
    if not all(key in payload for key in required):
        raise ValueError("Missing exported Megolm session fields")
    if payload["algorithm"] != "m.megolm.v1.aes-sha2":
        raise ValueError("Unrecognized exported Megolm algorithm")
    return {**payload, "room_id": room_id, "session_id": session_id}
