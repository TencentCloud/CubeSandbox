"""Offline synthetic credential tests."""

from base64 import b64encode
from unittest import TestCase
from unittest.mock import Mock, patch

from broker.kms import AWS, GCP, Azure, Envelope, Transit, credential_aad

DATA = b"synthetic-credential-0123456789"
KEY = bytes(range(32))
WRAPPED = b"vault:v1:c3ludGhldGlj"
AAD = credential_aad("workspace-a", "credential-a", 1)


class EnvelopeTests(TestCase):
    def setUp(self):
        self.kms = Mock()
        self.kms.wrap.return_value = WRAPPED
        self.box = Envelope(self.kms)
        self.blob = self.box.seal(DATA, AAD)
        self.key = self.kms.wrap.call_args.args[0]
        self.kms.unwrap.return_value = self.key

    def test_round_trip_and_freshness(self):
        self.assertEqual(self.box.open(self.blob, AAD), DATA)
        self.kms.unwrap.assert_called_once_with(WRAPPED)
        self.assertNotIn(DATA, self.blob)
        self.assertNotIn(self.key, self.blob)
        self.assertEqual(len(self.key), 32)
        other = self.box.seal(DATA, AAD)
        self.assertNotEqual(self.key, self.kms.wrap.call_args.args[0])
        self.assertNotEqual(self.blob[6:18], other[6:18])

    def test_context_binding(self):
        for context in [
            ("workspace-b", "credential-a", 1),
            ("workspace-a", "credential-b", 1),
            ("workspace-a", "credential-a", 2),
        ]:
            self.assertRaises(ValueError, self.box.open, self.blob, credential_aad(*context))
        self.assertRaises(ValueError, self.box.seal, DATA, b"")
        self.assertRaises(ValueError, self.box.open, self.blob, b"")
        self.assertNotEqual(credential_aad("a:b", "c", 1), credential_aad("a", "b:c", 1))

    def test_tampering_and_truncation(self):
        for i, byte in enumerate(self.blob):
            changed = self.blob[:i] + bytes([byte ^ 1]) + self.blob[i + 1 :]
            self.assertRaises(ValueError, self.box.open, changed, AAD)
        for blob in (b"", self.blob[:10], self.blob[:-1], self.blob + b"x"):
            self.assertRaises(ValueError, self.box.open, blob, AAD)
        self.kms.unwrap.return_value = b"x" * 16
        self.assertRaises(ValueError, self.box.open, self.blob, AAD)

    def test_provider_errors_are_redacted(self):
        client = Mock()
        client.encrypt.side_effect = RuntimeError(DATA)
        provider = AWS(client, "test-key")
        for fn, args in [(provider.wrap, (KEY,)), (Envelope(provider).seal, (DATA, AAD))]:
            with self.assertRaises(ValueError) as caught:
                fn(*args)
            self.assertEqual(str(caught.exception), "credential operation failed")
            self.assertIsNone(caught.exception.__context__)


class AdapterTests(TestCase):
    def check_adapter(self, provider):
        self.assertEqual(provider.wrap(KEY), WRAPPED)
        self.assertEqual(provider.unwrap(WRAPPED), KEY)

    def test_aws(self):
        client = Mock()
        client.encrypt.return_value = {"CiphertextBlob": WRAPPED}
        client.decrypt.return_value = {"Plaintext": KEY}
        self.check_adapter(AWS(client, "test-key"))
        params = {"KeyId": "test-key", "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"}
        client.encrypt.assert_called_once_with(Plaintext=KEY, **params)
        client.decrypt.assert_called_once_with(CiphertextBlob=WRAPPED, **params)

    def test_gcp(self):
        client = Mock()
        client.encrypt.return_value.ciphertext = WRAPPED
        client.decrypt.return_value.plaintext = KEY
        self.check_adapter(GCP(client, "test-key"))
        client.encrypt.assert_called_once_with(request={"name": "test-key", "plaintext": KEY})
        client.decrypt.assert_called_once_with(request={"name": "test-key", "ciphertext": WRAPPED})

    def test_azure(self):
        sdk, client = Mock(), Mock()
        sdk.KeyWrapAlgorithm.rsa_oaep_256 = "RSA-OAEP-256"
        client.wrap_key.return_value.encrypted_key = WRAPPED
        client.unwrap_key.return_value.key = KEY
        with patch.dict("sys.modules", {"azure.keyvault.keys.crypto": sdk}):
            self.check_adapter(Azure(client))
        client.wrap_key.assert_called_once_with("RSA-OAEP-256", KEY)
        client.unwrap_key.assert_called_once_with("RSA-OAEP-256", WRAPPED)

    def test_transit(self):
        client = Mock()
        transit = client.secrets.transit
        encoded = b64encode(KEY).decode("ascii")
        transit.encrypt_data.return_value = {"data": {"ciphertext": WRAPPED.decode("ascii")}}
        transit.decrypt_data.return_value = {"data": {"plaintext": encoded}}
        self.check_adapter(Transit(client, "test-key"))
        transit.encrypt_data.assert_called_once_with(name="test-key", plaintext=encoded)
        transit.decrypt_data.assert_called_once_with(
            name="test-key", ciphertext=WRAPPED.decode("ascii")
        )
        transit.decrypt_data.return_value = {"data": {"plaintext": "invalid!"}}
        self.assertRaises(ValueError, Transit(client, "test-key").unwrap, WRAPPED)
