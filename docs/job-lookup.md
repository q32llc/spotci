# Inspect a job

Open the SpotCI console origin from the installation outputs and sign in with the Google identity authorized for that installation. The job ID is the numeric value at the end of a GitHub Actions job URL. Use `https://YOUR-CONSOLE/jobs/JOB_ID` to jump straight to the corresponding timeline.

The page displays observed events and their elapsed durations, status and the actual GitHub job URL. Refreshes preserve the existing evidence and show a failed or stale observation. Missing worker or GitHub fields appear as unknown observations.

Build the local CLI from this checkout.

```sh
go build -o bin/spotci ./cmd/spotci
export SPOTCI_URL=https://YOUR-CONSOLE
bin/spotci jobs get JOB_ID --json
```

## Sign in from the CLI

Use your installation's Google Web OAuth client that protects Cloud Run IAP. Register the exact redirect URI `http://127.0.0.1:8765/callback` in the client and download its JSON configuration to a private local file.

```sh
export SPOTCI_URL=https://YOUR-CONSOLE
bin/spotci auth login --client-id-file /path/to/web-client.json
```

Open the URL printed by the command, sign in with the authorized Google account, grant the identity scopes and return to the terminal. The login uses Google's authorization code flow with PKCE and requests only `openid` and `email` scopes, with offline access so later CLI and MCP requests can refresh the identity token automatically. Cloud Run IAP still enforces the installation's viewer permissions on each request.

The client secret and refresh credential stay in the local owner-only `~/.config/spotci/operator-credentials.json` (or the equivalent XDG configuration directory). Supply `--auth-file PATH` to choose a different credential file, then set `SPOTCI_AUTH_FILE` to the same path for CLI or MCP commands. Setting `SPOTCI_URL` during login binds the saved credential to that installation. Do not commit either local credential file or the downloaded OAuth client JSON.

The refresh credential remains subject to Google's revocation and OAuth policies. The basic `openid` and `email` scopes are exempt from the seven-day refresh-token expiry that applies to external OAuth apps in Testing with broader scopes. If refresh fails, run `spotci auth login` again. Operator credentials are independent of the hosted CI and deployment identities. See [Google OAuth token expiration](https://developers.google.com/identity/protocols/oauth2#expiration).

Without stored credentials, the CLI uses the selected gcloud identity. Set `SPOTCI_ACCOUNT` or pass `--account EMAIL` to choose an identity, and `SPOTCI_GCLOUD` to select an alternate gcloud executable. You can override authentication for one command using a short-lived IAP-compatible `SPOTCI_ID_TOKEN` environment variable. See [Google Cloud's programmatic authentication instructions](https://docs.cloud.google.com/iap/docs/authentication-howto).

For a local MCP client, configure a stdio server pointing to your built executable. The same stored operator credential is used automatically, including refresh.

```json
{
  "mcpServers": {
    "spotci": {
      "command": "/absolute/path/to/bin/spotci",
      "args": ["mcp", "serve", "--stdio", "--url", "https://YOUR-CONSOLE"]
    }
  }
}
```

The read-only `explain_job` tool accepts a numeric `job_id` or diagnoses the oldest waiting job. It returns observations, the capacity constraint and next step, with a console link. Its stdout is reserved for protocol messages. To explore fleet state and see the available commands, use `spotci fleet --json`, `spotci jobs list --json` and `spotci doctor --json`.

For remote MCP, open **Connect agent** in the console and use the URL provided for your installation. Sign in with your authorized Google account and grant read access. See the [agent connection guide](agent/README.md).

The fleet and doctor responses include `runner_parity`, a read-only comparison of provider inventory, recorded worker and container registrations, and the configured GitHub runner groups. Physical workers, container hosts and logical slots have separate counts. The inventory runs periodically during reconciliation; these commands read the saved observations. Check `status` for aligned, drift, partial, unknown or stale, and `last_complete_age_seconds` for the age of the last complete comparison. Missing counts indicate unavailable evidence. The `issues` list identifies observed discrepancies, including unknown runners in a configured group. Review those identities before taking action. Parity observation never removes registrations.
