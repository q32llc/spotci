"""Configure the dedicated verification App's real webhook without exposing its key."""
import base64
import json
from pathlib import Path
import subprocess
import time
import urllib.error
import urllib.request


def b64(data):
    return base64.urlsafe_b64encode(data).decode().rstrip("=")


def app_jwt(app_id, key):
    now = int(time.time())
    payload = {"iat": now - 60, "exp": now + 540, "iss": str(app_id)}
    signing = (b64(b'{"alg":"RS256","typ":"JWT"}') + "." +
               b64(json.dumps(payload, separators=(",", ":")).encode())).encode()
    signature = subprocess.run(["openssl", "dgst", "-sha256", "-sign", str(key)],
                               input=signing, capture_output=True, check=True).stdout
    return signing.decode() + "." + b64(signature)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def github(method, path, token, body=None):
    req = urllib.request.Request("https://api.github.com" + path, method=method,
                                 data=json.dumps(body).encode() if body is not None else None,
                                 headers={"Authorization": "Bearer " + token,
                                          "Accept": "application/vnd.github+json",
                                          "Content-Type": "application/json",
                                          "X-GitHub-Api-Version": "2022-11-28"})
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=30) as response:
            raw = response.read(2 << 20)
            return json.loads(raw) if raw else None
    except urllib.error.HTTPError as error:
        raise RuntimeError(f"GitHub App configuration returned HTTP {error.code} for {path}") from None


def configure_webhook(config, outputs, key, secret_file):
    token = app_jwt(config["github_app_id"], Path(key))
    app = github("GET", "/app", token)
    if (str(app["id"]) != str(config["github_app_id"]) or app.get("public") is True or
            app.get("owner", {}).get("login", "").lower() != config["github_org"].lower() or
            "workflow_job" not in app.get("events", [])):
        raise RuntimeError("App identity, owner, or required event does not match dedicated verification App")
    installs = github("GET", "/app/installations?per_page=100", token)
    if (len(installs) != 1 or installs[0]["id"] != config["github_installation_id"] or
            installs[0].get("repository_selection") != "selected"):
        raise RuntimeError("Use an App installed only on the selected verification repository")
    installation = github("POST", f"/app/installations/{config['github_installation_id']}/access_tokens", token)
    repos = github("GET", "/installation/repositories?per_page=100", installation["token"])
    if repos["total_count"] != 1 or repos["repositories"][0]["full_name"].lower() != config["github_repository"].lower():
        raise RuntimeError("App installation admits additional repositories")
    prior = github("GET", "/app/hook/config", token)
    secret = Path(secret_file).read_text().strip()
    if not secret:
        raise RuntimeError("Webhook secret file is empty")
    response = github("PATCH", "/app/hook/config", token, {
        "url": outputs["webhook_url"], "content_type": "json", "insecure_ssl": "0", "secret": secret,
    })
    if response.get("url") != outputs["webhook_url"]:
        raise RuntimeError("GitHub App webhook URL was not updated")
    return {"app_id": app["id"], "webhook_url": response["url"], "previous_url": prior.get("url")}


def restore_webhook(config, previous_url, key, secret_file):
    if not previous_url:
        return False
    token = app_jwt(config["github_app_id"], Path(key))
    response = github("PATCH", "/app/hook/config", token, {
        "url": previous_url, "content_type": "json", "insecure_ssl": "0",
        "secret": Path(secret_file).read_text().strip(),
    })
    return response.get("url") == previous_url
