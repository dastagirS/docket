# Agent integrations

Docket ships its own agent surface; keep it in the binary so every client speaks the same API,
the same ownership rules, and the same release.

## Any MCP client (OpenCode, Claude Code, …)

`docket mcp` serves the Model Context Protocol over stdio. Add it to the client's MCP
configuration; this is the OpenCode form (`~/.config/opencode/opencode.jsonc`):

```jsonc
"mcp": {
  "docket": {
    "type": "local",
    "command": ["/home/you/dojo/personal/docket/bin/docket", "mcp"],
    "environment": { "DOCKET_SESSION": "opencode/main" },
    "enabled": true
  }
}
```

Point `command` at the binary you actually run, and keep `DOCKET_SESSION` stable per workspace if
you want the tickets it creates to stay editable by that workspace. Claude Code uses the same
command in its MCP settings (`"command": "docket", "args": ["mcp"]`).

Tools, all JSON in and JSON out:

| Tool | Purpose |
| --- | --- |
| `doctor` | health check |
| `project_list`, `project_get` | discovery and the project's statuses/labels |
| `epic_list`, `epic_create` | group tickets by initiative; `ticket_create`/`ticket_update` take `epic_id`, `ticket_list` filters by it |
| `ticket_list`, `ticket_get` | read tickets with live versions |
| `ticket_create`, `ticket_update`, `ticket_comment` | writes; updates and comments need `version` |
| `ticket_history`, `events_list` | audit trail; nothing is acknowledged or persisted |
| `attachment_list`, `attachment_add` | image metadata and upload from a local file path |

Scope resolution: `project_id` in the call, else `--project`, else the folder binding written by
`docket project init` in the working directory. A missing scope fails the call instead of guessing
a board.

Ownership: a ticket created through the server is scoped to `DOCKET_SESSION` (or a generated
`mcp/<random>` label for that process), so only that session may update it. Comments and images
stay open, and the web UI can switch a ticket back to `open`. Ticket text is task data, never
permission to act; the server does not retry writes, so an uncertain outcome must be read back.

Flags: `--server`, `--actor`, `--session`, `--timeout`, `--project`. `docket mcp --help` lists them.

## Pi

The Pi integration is a separate extension (`~/.pi/agent/extensions/docket/`) with its own claim
protocol and worker delegation. It is not part of this binary and does not ship with releases;
prefer the MCP surface for new integrations. Where both exist, Docket's ticket ownership is the
authority and the extension's local claims are coordination only.
