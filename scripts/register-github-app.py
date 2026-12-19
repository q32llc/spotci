#!/usr/bin/env python3
"""Register a private, customer-owned GitHub App and securely store its credentials."""
import argparse
import html
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
import stat
from pathlib import Path
import secrets
import subprocess
import time
import tempfile
from urllib.parse import parse_qs, quote, urlencode, urlsplit


def command(args, data=None):
    result = subprocess.run(args, input=data, text=True, capture_output=True)
    if result.returncode:
        raise RuntimeError(f"{args[0]} {args[1]} failed (exit {result.returncode})")
    return result.stdout


def store_secret(gcloud, project, name, value):
    for attempt in range(3):
        try:
            command([gcloud, "secrets", "versions", "add", name,
                     "--project", project, "--data-file=-", "--quiet"], value)
            return
        except RuntimeError:
            if attempt == 2:
                raise
            time.sleep(2)


def secure_directory(path):
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise ValueError("Credential directory must be owned by the caller with permissions 0700")


def write_private(path, value):
    # Never replace a credential from an earlier registration. Retrying a
    # callback after partial success is safe if the original value matches.
    data = value.encode("utf-8")
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
    try:
        fd = os.open(path, flags, 0o600)
    except FileExistsError:
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("Existing credential file is not private")
        if path.read_bytes() != data:
            raise ValueError("Existing credential file has a different value")
        return
    with os.fdopen(fd, "wb") as stream:
        stream.write(data)
        stream.flush()
        os.fsync(stream.fileno())


def make_manifest(name, origin, webhook_url, relay):
    manifest = {
        "name": name,
        "url": "https://github.com/q32llc/spotci",
        "redirect_url": origin + "/callback",
        "public": False,
    }
    if relay:
        manifest["default_permissions"] = {"actions": "write"}
    else:
        if not webhook_url:
            raise ValueError("A real HTTPS webhook URL is required")
        hook = {"active": True, "url": webhook_url}
        manifest.update({
            "hook_attributes": hook,
            "default_permissions": {
                "actions": "write", "organization_self_hosted_runners": "write", "contents": "read",
            },
            "default_events": ["workflow_job"],
        })
    return manifest


def store_aws_secret(aws, profile, arn, path):
    args = [aws]
    if profile:
        args.extend(["--profile", profile])
    # File URI keeps the secret contents out of process arguments and logs.
    command(args + ["secretsmanager", "put-secret-value", "--secret-id", arn,
                    "--secret-string", "file://" + str(path.resolve())])


def store_aws_credentials(args, app):
    if not app.get("pem") or not app.get("webhook_secret"):
        raise ValueError("GitHub App conversion did not return key and webhook secret")
    if args.secret_dir:
        write_private(args.secret_dir / "github-app-key.pem", app["pem"])
        write_private(args.secret_dir / "github-webhook-secret", app["webhook_secret"])
        return "private local credential files"
    with tempfile.TemporaryDirectory(prefix="spotci-app-") as directory:
        path = Path(directory)
        key = path / "github-app-key.pem"
        secret = path / "github-webhook-secret"
        write_private(key, app["pem"])
        write_private(secret, app["webhook_secret"])
        store_aws_secret(args.aws, args.aws_profile, args.aws_key_secret_arn, key)
        store_aws_secret(args.aws, args.aws_profile, args.aws_webhook_secret_arn, secret)
    return "AWS Secrets Manager"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--provider", choices=("gcp", "aws"), default="gcp")
    parser.add_argument("--project", help="Existing GCP project for GCP secret storage")
    parser.add_argument("--aws-account", help="Expected 12-digit AWS account ID for direct secret storage")
    parser.add_argument("--secret-dir", type=Path, help="Private AWS credential directory (0700)")
    parser.add_argument("--aws-key-secret-arn", help="Existing Secrets Manager ARN for the private key")
    parser.add_argument("--aws-webhook-secret-arn", help="Existing Secrets Manager ARN for the webhook secret")
    parser.add_argument("--aws-profile", help="AWS CLI profile for direct secret storage")
    parser.add_argument("--aws", default="aws")
    parser.add_argument("--port", type=int, default=0, help="Local callback port (default: OS-selected)")
    parser.add_argument("--org", required=True)
    parser.add_argument("--webhook-url")
    parser.add_argument("--relay-repo", help="Store a separate Actions-only relay App credential in this core repository")
    parser.add_argument("--name", default="SpotCI")
    parser.add_argument("--gcloud", default="gcloud")
    parser.add_argument("--result", type=Path, required=True)
    args = parser.parse_args()
    if args.provider == "aws" and args.relay_repo:
        parser.error("AWS registration is for the runner App, not relay mode")
    if args.provider == "gcp" and not args.project:
        parser.error("--project is required for GCP registration")
    if args.webhook_url and (urlsplit(args.webhook_url).scheme != "https" or not urlsplit(args.webhook_url).netloc):
        parser.error("Webhook URL must be HTTPS")
    if args.provider == "aws":
        if not args.webhook_url:
            parser.error("--webhook-url is required for AWS registration; reserve the controller HTTP API first")
        direct = bool(args.aws_key_secret_arn or args.aws_webhook_secret_arn)
        if bool(args.secret_dir) == direct:
            parser.error("Select --secret-dir or both AWS secret ARN flags")
        if args.secret_dir:
            secure_directory(args.secret_dir)
            for name in ("github-app-key.pem", "github-webhook-secret"):
                if os.path.lexists(args.secret_dir / name):
                    parser.error("Credential files already exist; choose a fresh private directory")
        else:
            if not args.aws_key_secret_arn or not args.aws_webhook_secret_arn:
                parser.error("Direct AWS storage requires both secret ARN flags")
            if not args.aws_account or not args.aws_account.isdigit() or len(args.aws_account) != 12:
                parser.error("Direct AWS storage requires --aws-account")
            prefix = [args.aws]
            if args.aws_profile:
                prefix.extend(["--profile", args.aws_profile])
            account = json.loads(command(prefix + ["sts", "get-caller-identity", "--output", "json"]))["Account"]
            if account != args.aws_account:
                parser.error("AWS caller account differs from --aws-account")
            for arn in (args.aws_key_secret_arn, args.aws_webhook_secret_arn):
                parts = arn.split(":", 5)
                if len(parts) != 6 or parts[2] != "secretsmanager" or parts[4] != account or not parts[5].startswith("secret:"):
                    parser.error("Secret ARN does not belong to the selected AWS account")
                command(prefix + ["secretsmanager", "describe-secret", "--secret-id", arn])
        if os.path.lexists(args.result):
            parser.error("Result already exists; choose a fresh result file")
        if not args.result.parent.is_dir():
            parser.error("Result directory does not exist")
    elif args.relay_repo:
        if args.webhook_url or args.relay_repo.split("/", 1)[0].lower() != args.org.lower():
            parser.error("Relay mode requires a repository in the selected organization and no webhook URL")
        command(["gh", "api", f"repos/{args.relay_repo}", "--jq", ".full_name"])
    else:
        if not args.webhook_url or urlsplit(args.webhook_url).scheme != "https":
            parser.error("HTTPS webhook URL required")
        for name in ("spotci-github-app-key", "spotci-github-webhook-secret"):
            command([args.gcloud, "secrets", "describe", name, "--project", args.project])
    state = secrets.token_urlsafe(32)
    completed = False
    app = None

    class Registration(BaseHTTPRequestHandler):
        def log_message(self, *unused):
            # The callback URL contains a one-time GitHub registration code.
            pass

        def page(self, title, body, status=200):
            content = f"<!doctype html><html lang=en><meta charset=utf-8><title>{html.escape(title)}</title><main><h1>{html.escape(title)}</h1>{body}</main></html>".encode()
            self.send_response(status)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Referrer-Policy", "no-referrer")
            self.send_header("Content-Length", str(len(content)))
            self.end_headers()
            self.wfile.write(content)

        def do_GET(self):
            nonlocal completed, app
            parsed = urlsplit(self.path)
            origin = f"http://127.0.0.1:{self.server.server_port}"
            if parsed.path == "/":
                manifest = make_manifest(args.name, origin, args.webhook_url, args.relay_repo)
                action = f"https://github.com/organizations/{quote(args.org, safe='')}/settings/apps/new?{urlencode({'state': state})}"
                target = f"Cloud project {args.project}" if args.provider == "gcp" else (f"AWS account {args.aws_account}" if args.aws_account else "AWS installation")
                self.page("Register SpotCI", f'<p>Organization {html.escape(args.org)} · {html.escape(target)}</p><form method="post" action="{html.escape(action, quote=True)}"><input type="hidden" name="manifest" value="{html.escape(json.dumps(manifest), quote=True)}"><button type="submit">Create private GitHub App</button></form>')
                return
            if parsed.path != "/callback":
                self.page("Page unavailable", "", 404)
                return
            query = parse_qs(parsed.query)
            if query.get("state") != [state] or not query.get("code"):
                self.page("Registration denied", "<p>Invalid or missing registration state.</p>", 400)
                return
            try:
                if app is None:
                    code = quote(query["code"][0], safe="")
                    app = json.loads(command(["gh", "api", "--method", "POST", f"app-manifests/{code}/conversions"]))
                if app.get("owner", {}).get("login", "").lower() != args.org.lower():
                    raise RuntimeError("GitHub App owner does not match the selected organization")
                if args.relay_repo:
                    command(["gh", "secret", "set", "SPOTCI_RELAY_PRIVATE_KEY", "--repo", args.relay_repo], app["pem"])
                    command(["gh", "variable", "set", "SPOTCI_RELAY_CLIENT_ID", "--repo", args.relay_repo, "--body", app["client_id"]])
                    destination = f"Actions secrets in {args.relay_repo}"
                elif args.provider == "aws":
                    destination = store_aws_credentials(args, app)
                else:
                    store_secret(args.gcloud, args.project, "spotci-github-app-key", app["pem"])
                    store_secret(args.gcloud, args.project, "spotci-github-webhook-secret", app["webhook_secret"])
                    destination = f"Secret Manager in project {args.project}"
                result = {"app_id": app["id"], "slug": app["slug"], "org": args.org}
                if args.provider == "aws":
                    write_private(args.result, json.dumps(result, indent=2) + "\n")
                else:
                    args.result.write_text(json.dumps(result, indent=2) + "\n")
                url = f"https://github.com/apps/{quote(app['slug'], safe='')}/installations/new"
                self.page("GitHub App created", f'<p>Credentials stored in {html.escape(destination)}.</p><p>App ID {int(app["id"])}</p><a href="{html.escape(url, quote=True)}">Install on the selected private repository</a>')
                if args.provider == "aws":
                    print(f"App {app['id']} ({app['slug']}) registered.", flush=True)
                else:
                    print(f"App {app['id']} registered; credentials stored in {destination}.", flush=True)
                completed = True
                app = None
            except Exception as err:
                # Avoid printing a conversion response or credentials in logs.
                print(f"Registration could not finish ({type(err).__name__}); retry callback after repairing access.", flush=True)
                self.page("Registration failed", "<p>Credential storage or registration failed. Retry this page after resolving the error.</p>", 500)

    with HTTPServer(("127.0.0.1", args.port), Registration) as server:
        server.timeout = 1
        print(f"http://127.0.0.1:{server.server_port}/", flush=True)
        deadline = time.monotonic() + 900
        while not completed and time.monotonic() < deadline:
            server.handle_request()
    if not completed:
        raise SystemExit("GitHub App registration timed out")


if __name__ == "__main__":
    main()
