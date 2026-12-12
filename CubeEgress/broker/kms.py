"""CubeSandbox host credentials. Derive AAD from trusted metadata on both paths."""

from base64 import b64decode, b64encode
from dataclasses import dataclass
from functools import wraps
from json import dumps
from os import urandom
from struct import Struct
from typing import Any, Protocol

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

_HEADER = Struct("!4sH12s")  # Format version, wrapped key length, nonce
_MAGIC = b"CSK1"


class KMS(Protocol):
    def wrap(self, key: bytes) -> bytes: ...
    def unwrap(self, wrapped: bytes) -> bytes: ...


def _guard(fn):
    @wraps(fn)
    def guarded(*args, **kwargs):
        try:
            result = fn(*args, **kwargs)
            if isinstance(result, bytes):
                return result
        except Exception:  # noqa: BLE001, S110 - replace all SDK errors at this boundary
            pass  # Raise outside the handler to discard provider exception context.
        raise ValueError("credential operation failed") from None

    return guarded


@_guard
def credential_aad(workspace: str, credential_id: str, version: int) -> bytes:
    if not all(isinstance(v, str) and v for v in (workspace, credential_id)):
        raise ValueError
    if type(version) is not int:
        raise ValueError
    return dumps([workspace, credential_id, version], separators=(",", ":")).encode()


@dataclass(frozen=True, repr=False)
class Envelope:
    kms: KMS

    @_guard
    def seal(self, data: bytes, aad: bytes) -> bytes:
        if not isinstance(aad, bytes) or not aad or not isinstance(data, bytes):
            raise ValueError
        key = AESGCM.generate_key(bit_length=256)
        nonce = urandom(12)
        wrapped = self.kms.wrap(key)
        if not isinstance(wrapped, bytes) or not wrapped:
            raise ValueError
        header = _HEADER.pack(_MAGIC, len(wrapped), nonce) + wrapped
        return header + AESGCM(key).encrypt(nonce, data, header + aad)

    @_guard
    def open(self, blob: bytes, aad: bytes) -> bytes:
        if not isinstance(aad, bytes) or not aad or not isinstance(blob, bytes):
            raise ValueError
        magic, size, nonce = _HEADER.unpack_from(blob)
        end = _HEADER.size + size
        if magic != _MAGIC or not size or len(blob) < end + 16:
            raise ValueError
        key = self.kms.unwrap(blob[_HEADER.size : end])
        if not isinstance(key, bytes) or len(key) != 32:
            raise ValueError
        return AESGCM(key).decrypt(nonce, blob[end:], blob[:end] + aad)


class AWS:
    def __init__(self, client, key_id):
        self.client = client
        self._params = {"KeyId": key_id, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"}

    @_guard
    def wrap(self, key: bytes) -> bytes:
        return self.client.encrypt(Plaintext=key, **self._params)["CiphertextBlob"]

    @_guard
    def unwrap(self, wrapped: bytes) -> bytes:
        return self.client.decrypt(CiphertextBlob=wrapped, **self._params)["Plaintext"]


@dataclass(frozen=True, repr=False)
class GCP:
    client: Any
    key_name: str

    @_guard
    def wrap(self, key: bytes) -> bytes:
        return self.client.encrypt(request={"name": self.key_name, "plaintext": key}).ciphertext

    @_guard
    def unwrap(self, wrapped: bytes) -> bytes:
        return self.client.decrypt(request={"name": self.key_name, "ciphertext": wrapped}).plaintext


class Azure:
    def __init__(self, crypto_client):
        from azure.keyvault.keys.crypto import KeyWrapAlgorithm

        self.client = crypto_client
        self.algorithm = KeyWrapAlgorithm.rsa_oaep_256

    @_guard
    def wrap(self, key: bytes) -> bytes:
        return self.client.wrap_key(self.algorithm, key).encrypted_key

    @_guard
    def unwrap(self, wrapped: bytes) -> bytes:
        return self.client.unwrap_key(self.algorithm, wrapped).key


@dataclass(frozen=True, repr=False)
class Transit:
    hvac_client: Any
    key_name: str

    @_guard
    def wrap(self, key: bytes) -> bytes:
        transit = self.hvac_client.secrets.transit
        response = transit.encrypt_data(
            name=self.key_name, plaintext=b64encode(key).decode("ascii")
        )
        return response["data"]["ciphertext"].encode("ascii")

    @_guard
    def unwrap(self, wrapped: bytes) -> bytes:
        transit = self.hvac_client.secrets.transit
        response = transit.decrypt_data(name=self.key_name, ciphertext=wrapped.decode("ascii"))
        return b64decode(response["data"]["plaintext"], validate=True)
