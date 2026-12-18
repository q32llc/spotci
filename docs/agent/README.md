# Connect a SpotCI agent

Open **Connect agent** in your installation's console and copy its generated URL or client configuration. For a remote client that supports Streamable HTTP and MCP OAuth, add that URL as an MCP server and sign in with your authorized Google account.

For a local client, first sign in with gcloud, then create an installation profile in your config directory (usually ~/.config/spotci/profiles/dev.json).

```json
{"url":"https://ci.example.org","account":"you@example.org"}
```

Use your actual installation URL and account. This profile selects a gcloud account without modifying its global configuration. Existing SpotCI operator credentials can be selected with an optional auth_file field.

Check the selected identity:

```sh
spotci whoami --profile dev
spotci doctor --profile dev
```

For Claude Desktop or another stdio client, add:

```json
{"mcpServers":{"spotci":{"command":"spotci","args":["mcp","serve","--stdio","--profile","dev"]}}}
```

For Codex CLI:

```sh
codex mcp add spotci -- spotci mcp serve --stdio --profile dev
```

Ask “Why is my oldest job waiting?” The agent should identify the same waiting job as the console Overview and `spotci jobs explain --profile dev`. A failed identity check requires selecting the correct profile or signing in again. Stale observations and missing lifecycle events must be reported explicitly.
