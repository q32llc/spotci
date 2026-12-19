import importlib.util
from pathlib import Path
import stat
import tempfile
import unittest
from types import SimpleNamespace

SCRIPT = Path(__file__).with_name("register-github-app.py")
SPEC = importlib.util.spec_from_file_location("register_github_app", SCRIPT)
registration = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(registration)


class RegistrationTests(unittest.TestCase):
    def test_private_aws_manifest_requires_real_webhook(self):
        with self.assertRaises(ValueError):
            registration.make_manifest("CI", "http://127.0.0.1:1234", None, False)
        manifest = registration.make_manifest("CI", "http://127.0.0.1:1234", "https://example.invalid/webhooks/github", False)
        self.assertFalse(manifest["public"])
        self.assertEqual(manifest["hook_attributes"], {"active": True, "url": "https://example.invalid/webhooks/github"})
        self.assertEqual(manifest["default_events"], ["workflow_job"])
        self.assertEqual(manifest["default_permissions"], {
            "actions": "write",
            "organization_self_hosted_runners": "write",
            "contents": "read",
        })
        self.assertEqual(manifest["redirect_url"], "http://127.0.0.1:1234/callback")

    def test_active_gcp_and_relay_manifest(self):
        manifest = registration.make_manifest("CI", "http://127.0.0.1:1234",
                                              "https://example.invalid/hook", False)
        self.assertEqual(manifest["hook_attributes"], {
            "active": True, "url": "https://example.invalid/hook",
        })
        relay = registration.make_manifest("Relay", "http://127.0.0.1:1234", None, True)
        self.assertNotIn("hook_attributes", relay)
        self.assertEqual(relay["default_permissions"], {"actions": "write"})

    def test_local_credential_files_are_private_and_idempotent(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "credentials"
            registration.secure_directory(path)
            args = SimpleNamespace(secret_dir=path)
            fixture = {"pem": "test key", "webhook_secret": "test secret"}
            registration.store_aws_credentials(args, fixture)
            registration.store_aws_credentials(args, fixture)
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o700)
            for name in ("github-app-key.pem", "github-webhook-secret"):
                self.assertEqual(stat.S_IMODE((path / name).stat().st_mode), 0o600)
            with self.assertRaises(ValueError):
                registration.store_aws_credentials(args, dict(fixture, pem="different"))
            self.assertEqual((path / "github-app-key.pem").read_text(), "test key")

    def test_never_follow_symlink(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "link"
            target = Path(root) / "target"
            target.write_text("untouched")
            path.symlink_to(target)
            with self.assertRaises(ValueError):
                registration.write_private(path, "replacement")
            self.assertEqual(target.read_text(), "untouched")


if __name__ == "__main__":
    unittest.main()
