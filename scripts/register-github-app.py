#!/usr/bin/env python3
"""Create a customer-owned GitHub App and store generated secrets directly in GCP."""
import argparse
import html
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import secrets
import subprocess
import time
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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project", required=True)
    parser.add_argument("--org", required=True)
    parser.add_argument("--webhook-url")
    parser.add_argument("--relay-repo", help="Store a separate Actions-only relay App credential in this core repository")
    parser.add_argument("--name", default="SpotCI")
    parser.add_argument("--gcloud", default="gcloud")
    parser.add_argument("--result", type=Path, required=True)
    args = parser.parse_args()
    if args.relay_repo:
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
                manifest = {
                    "name": args.name,
                    "url": "https://github.com/q32llc/spotci",
                    "redirect_url": origin + "/callback",
                    "public": False,
                }
                if args.relay_repo:
                    manifest["default_permissions"] = {"actions": "write"}
                else:
                    manifest.update({
                        "hook_attributes": {"url": args.webhook_url, "active": True},
                        "default_permissions": {"actions": "write", "organization_self_hosted_runners": "write", "contents": "read"},
                        "default_events": ["workflow_job"],
                    })
                action = f"https://github.com/organizations/{quote(args.org, safe='')}/settings/apps/new?{urlencode({'state': state})}"
                self.page("Register SpotCI", f'<p>Organization {html.escape(args.org)} · Cloud project {html.escape(args.project)}</p><form method="post" action="{html.escape(action, quote=True)}"><input type="hidden" name="manifest" value="{html.escape(json.dumps(manifest), quote=True)}"><button type="submit">Create private GitHub App</button></form>')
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
                else:
                    store_secret(args.gcloud, args.project, "spotci-github-app-key", app["pem"])
                    store_secret(args.gcloud, args.project, "spotci-github-webhook-secret", app["webhook_secret"])
                    destination = f"Secret Manager in project {args.project}"
                result = {"app_id": app["id"], "slug": app["slug"], "org": args.org}
                args.result.write_text(json.dumps(result, indent=2) + "\n")
                url = f"https://github.com/apps/{quote(app['slug'], safe='')}/installations/new"
                self.page("GitHub App created", f'<p>Credentials stored in {html.escape(destination)}.</p><p>App ID {int(app["id"])}</p><a href="{html.escape(url, quote=True)}">Install on the selected private repository</a>')
                print(f"App {app['id']} registered; credentials stored in {destination}.", flush=True)
                completed = True
                app = None
            except Exception as err:
                # Avoid printing a conversion response or credentials in logs.
                print(f"Registration could not finish ({type(err).__name__}); retry callback after repairing access.", flush=True)
                self.page("Registration failed", "<p>Credential storage or registration failed. Retry this page after resolving the error.</p>", 500)

    with HTTPServer(("127.0.0.1", 0), Registration) as server:
        server.timeout = 1
        print(f"http://127.0.0.1:{server.server_port}/", flush=True)
        deadline = time.monotonic() + 900
        while not completed and time.monotonic() < deadline:
            server.handle_request()
    if not completed:
        raise SystemExit("GitHub App registration timed out")


if __name__ == "__main__":
    main()
