# Inspect a job

Open the SpotCI console origin from the installation outputs and sign in with the Google identity authorized for that installation. The job ID is the numeric value at the end of a GitHub Actions job URL. Use `https://YOUR-CONSOLE/jobs/JOB_ID` to jump straight to the corresponding timeline.

The page displays observed events and their elapsed durations, status and the actual GitHub job URL. Refreshes preserve the existing evidence and show a failed or stale observation. Missing worker or GitHub fields appear as unknown observations.

Build the local CLI from this checkout.

```sh
go build -o bin/spotci ./cmd/spotci
export SPOTCI_URL=https://YOUR-CONSOLE
bin/spotci jobs get JOB_ID --json
```

The CLI uses the selected gcloud identity. Set `SPOTCI_ACCOUNT` or pass `--account EMAIL` to choose the intended identity. `SPOTCI_GCLOUD` selects an alternate gcloud executable.

Cloud Run IAP must allow the OAuth client used for programmatic access. If the default gcloud token is denied, provide a short-lived IAP-compatible identity token through the `SPOTCI_ID_TOKEN` environment variable. See [Google Cloud's programmatic authentication instructions](https://docs.cloud.google.com/iap/docs/authentication-howto). Keep the token outside saved client configuration.

For a local MCP client, configure a stdio server pointing to your built executable.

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

The C1 read-only `explain_job` tool accepts a numeric `job_id` and returns the same job object as the CLI with the console link. Its stdout is reserved for protocol messages. The complete remote MCP authorization and queue explanation experience follows C2.
