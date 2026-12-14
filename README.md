# wc-harness

Runs one task from `<workspace>/PROMPT.md` through an OpenAI-compatible model and the tools staged in a `wc-tools` tree.

```sh
wc-harness -tools /path/to/tools /workspace
```

## Configuration (Required)

The workspace must contain `PROMPT.md`.

Env vars `WC_LLM_BASE_URL`, `WC_LLM_MODEL`, and `WC_LLM_API_KEY` must be populated.

## MCP tools

Pass `-mcp-config` to expose remote MCP tools to the model.
An empty path disables MCP.

For example,

```yaml
servers:
  - name: argocd
    url: https://argocd-mcp-dev.ericzhu.me/mcp
    token_env: ARGOCD_MCP_TOKEN # optional; Bearer by default
    timeout_seconds: 120 # optional, default 120
  - name: jenkins
    url: https://jenkins-dev.ericzhu.me/mcp-server/mcp
    token_env: JENKINS_MCP_AUTH
    auth: raw # token_env already contains "Basic ..."
    timeout_seconds: 120
```

`auth: bearer` (the default) sends `Authorization: Bearer <token_env>`.
`auth: raw` sends the `token_env` value verbatim, for servers whose value already carries a scheme.
`transport` defaults to `streamable-http`; `sse` selects the legacy transport.

Each session makes its own connection to the MCP server, which closes when the session ends.
MCP capabilities will be exposed as tools named as `<server name>_<tool>`.
The harness refuses to start up when an MCP server is unreachable.

Connection attempts emit an `mcp.connect` span and log line with the server, URL, tool count, and duration.
Each attempt also upserts a `session_mcp` row for the web UI's `/mcp` dashboard and session pages.
Tokens, tool arguments, and tool output shall not be logged.
