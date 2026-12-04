# Docket

A small, independent ticketing system for humans and API clients. External integrations add their own work orchestration and access policies without coupling the core to Pi or a particular agent framework.

## Language

**Project**: A grouping of tickets presented through a project board or list.

**Ticket**: A described unit of requested work tracked within a project.

**Subticket**: A ticket with one parent ticket in the same project. Only top-level tickets can be parents, and the parent link is fixed at creation. Subtickets remain visible as ordinary board/list items.

**Assignee**: An optional free-text label on a ticket. It is not an account, verified identity, or permission.

**Archived**: A reversible organizational state for a project or ticket. It removes the record from active UI views without deleting it, hiding its API routes, or making it read-only.

**Status**: A configurable progress state for a ticket.

**Label**: A named, project-scoped classification a ticket may carry. Labels are defined in project settings; a ticket may use only labels its own project defines.

**Comment**: An attributed contribution to a ticket's discussion.

**History**: The recorded changes to a ticket and their attribution.

**Change event**: A durable notification of a change that external integrations can consume.

**CLI**: A short-lived HTTP client of Docket's existing service. It shares API validation and history, never opens the database for client commands, and does not implement integration ownership/delegation policies.

**Folder binding**: A canonical folder-to-project/server association in the private user registry at `~/.docket/registry.json`, created by `project init`. It is a convenience, not authorization or a Pi ownership receipt.

**Release version**: The executable’s stable `vMAJOR.MINOR.PATCH` identifier, distinct from a record’s integer mutation version. Local builds default to `dev`.

**Integration**: An external client that uses Docket's API and events to add its own behavior.

**Owner**: The sole human operator of a Docket instance, not an authenticated account in v1.

## Relationships

- A **Project** contains **Tickets**.
- A top-level **Ticket** may have multiple **Subtickets**. Subtickets cannot have children. Status, assignee, comments, history, versions, and archiving are independent; there are no automatic rollups or archive cascades.
- A **Ticket** has a current **Status**, optional **Assignee**, zero or more **Labels**, **Comments**, and **History**.
- A **Project** defines the **Labels** its tickets may use. A ticket carries at most eight.
- Projects and tickets may be **Archived** independently. Archiving a project preserves its tickets and their individual archive states.
- **Change events** let **Integrations** react without making the integration part of the ticketing system.
- The CLI **Folder binding** is separate from the Pi **Integration**'s repository pin, parent-session ownership, agent delegation, and assigned-ticket-only access. Updating the home registry never changes those integration policies or markers.

## Example dialogue

> **Developer:** Does moving a **Ticket** cause Docket to launch a worker?
> **User:** No. Docket records the change and exposes a durable **Change event**. Our separate **Integration** handles delegation.

## Flagged ambiguities

- "Board" previously referred to both the Pi session message board and the ticket interface. Docket's project board is distinct from Pi's message inbox.
- Authentication decision superseded: v1 has no accounts, password login, browser authentication sessions, or API keys. Authentication and project-level authorization are deferred to TODO.md.
- Anyone able to reach the unauthenticated server can access its exposed boards and operations. Project URLs identify boards; they are not access credentials.
- Repository integration scope resolved: pin each repo to its configured project URL, derive board identity from that configuration rather than agent input, reject cross-board ticket references, and preserve the scope for subagents. These are accidental-access guards, not security isolation against unrestricted shell/network access.
- Event delivery resolved: integrations consume a durable, cursor-based change feed, save their own position, and replay missed changes after downtime. No outgoing webhooks in v1.
- "Copy project" means copying its stable URL, not duplicating records. "Delete" currently means reversible archiving, for both projects and tickets; permanent deletion is not implemented.
- Live browser updates use bounded, visible-tab polling of project change events. Draft edits retain their original version and are never silently replaced by remote changes.

- A parent **Ticket** is a domain relationship, not the separate Pi integration's parent-session ownership. Reparenting existing tickets and deeper nesting are not supported.

- CLI initialization resolved: first init creates a project and records a folder binding in the home registry. Re-init displays counts including archived tickets and subtickets; the choices are keep (default), create another while preserving the old project, or archive old and replace. Archived keys remain reserved. Replacement is a journaled multi-step operation, not one cross-HTTP/filesystem transaction; incomplete work blocks implicit scope until explicitly reconciled.

- User-registry storage resolved: one private `~/.docket` directory per user, with a versioned `registry.json` and init recovery journal. Commands match the nearest canonical registered ancestor within the current Git boundary, never a global last-used board. Conflicting or pending registry state fails closed.

- Self-update resolved: `docket update` is explicit local maintenance, independent of folder bindings and the Docket service API. It replaces only the invoked executable using verified stable GitHub assets; services/data are not changed or restarted. Development/unversioned builds require explicit `--force`; known equal/newer stable builds are not downgraded. Updates use a private exclusive lock and atomic same-directory replacement, with no automatic write retries or stale-lock stealing.
- Release platform scope: Linux x86-64 and Apple Silicon macOS 14+. CI uses separate native Linux/macOS jobs, stamped release versions, and matching source-commit receipts; publication requires both binaries and one combined checksum list. macOS uses ad-hoc signing, not Developer ID signing/notarization. The repository installer and self-updater select the device’s own artifact and reject unsupported platforms. The first two-platform release uses a fresh tag containing these changes; `v0.0.1` remains untouched, with no Linux-only repair compatibility added to the new workflow.
- Release helper resolved: `scripts/release.sh [patch|minor|major|hotfix]` uses existing Node build tooling, defaults to the next unused patch across local/remote stable Git tags, previews and confirms, and atomically pushes the pinned master commit and an annotated tag. `hotfix` is ordinary patch arithmetic with a `(hotfix)` tag annotation, never tag reuse, so a published version always identifies one immutable artifact set. Failed tags reserve versions. It never auto-commits, force-pushes, overwrites/deletes tags, falls back to separate pushes, or retries writes; uncertain outcomes retain the local tag for inspection. CI still owns testing, builds, and publication.
- Release CI cleanup resolved: use checkout’s commit output rather than a separate recording step; Linux artifact/security/portability targets share the validated `BUILD_VERSION` and run sequentially to reuse the stamped Docker build. Matrix fail-fast cancels unnecessary work after one platform fails. No verification gates are removed, and publishing still requires both platform builds.
- Push validation resolved: every branch push (not tags) runs native Linux/Apple Silicon frontend, Go race/vet, real executable, vulnerability, and baseline CPU/SQLite smoke checks with a `dev` stamp and read-only permissions. The Go suite is not repeated under QEMU. New pushes cancel stale validation on the same branch. Release first requires the latest successful Validation run and both native check jobs/steps for the exact tagged commit and run attempt; missing, pending, failed, skipped, or unreadable proof fails immediately without polling. Native builds then check out that approved commit, stamp/sign/package artifacts, and publish without repeating tests, vet, frontend type checks, scans, or QEMU. The shared build recipe has release-only packaging/uploads; only the small gate gains `actions: read`, and only the separate publisher gains write access. Push and validate master before invoking the release helper; its atomic push does not wait for CI.
- Ticket editor resolved: the ticket ID/archive/close header and Save/Reload footer stay outside a single scrolling body on desktop and mobile. Descriptions display bounded Markdown by default, switch to raw editing on focus/click, and render again only after a successful save; polling and failures preserve drafts. Raw HTML, embedded images, automatic linkification and typography are disabled in pinned markdown-it 15.0.3; its historical advisories and current dependency findings are documented in SECURITY.md. New comments are capped at 2,000 Unicode code points in the UI and API with a live counter; existing longer comments remain intact and descriptions retain the 16,000-byte storage bound.

- Label vocabulary resolved: labels are a closed, project-scoped list managed in project settings, never free text on a ticket. Names are trimmed, lowercased, and limited to 32 UTF-8 bytes of letters, digits, and single hyphens, so `UI` matches an existing `ui` instead of creating a second label. A ticket carries at most eight and may only use labels its project defines; an unknown label fails with the offending names and the project's available labels so a client can correct itself in one retry without a discovery read. Removing a label still in use is rejected, matching statuses. Labels are classification only: no issue types, priority, components, versions, or per-type workflows are implied, and the epic/type/parent decision remains deferred.
- Self-update verification resolved: releases keep `-trimpath`, and because Go omits `-ldflags` from recorded build metadata under that flag, the stable version is also stamped as a `docketversion_*` build tag. The updater verifies the tag for the selected release plus checksum, architecture, and module path without executing the candidate. Fixtures in the update tests are built with the real release flag set, so build/verifier drift fails tests instead of shipping. Releases before v0.0.7 lack the tag and need one verified replacement from the published asset before `docket update` works.
- CLI diagnostics resolved: failures print one readable `docket: …` line when stderr is an interactive terminal and stay single JSON objects when stderr is piped, redirected, or captured, which is the agent path. `--json` forces the JSON form even on a terminal; `--json=false` is rejected. Exit codes, stdout emptiness on failure, and the no-auto-retry rules are unchanged.
- Images belong to the ticket description, not to a separate panel: the description field owns upload, paste, and drop, and inserting places a Markdown reference at the cursor (rendering the image inline). There is no separate image section; unused bytes are removed through the API/CLI, and a reference whose bytes are gone degrades to escaped alt text.
- Images are attachments stored as bytes inside SQLite (schema 5, `attachments` table), not files on disk, so a single `VACUUM INTO` backup stays complete and the 512 MiB database cap bounds total storage. PNG, JPEG, and GIF only; SVG and HTML are rejected because they can carry script. The stored type is derived from magic bytes and confirmed with `image.DecodeConfig`, never from the client's header. Limits: 5 MiB per image, 8 per ticket, 12000 pixels per side, filenames are display labels only.
- Uploads and deletions are not state transitions: they record `attachment.created`/`attachment.deleted` events but do not bump the ticket version, so an open editor is not forced to reload. The CLI attaches with `attachment add --file` (raw body, stdin supported) because agents cannot paste screenshots into a browser.
- Description Markdown renders an image only when its source is exactly one of that ticket's own `/api/.../attachments/{id}` paths; every other source degrades to escaped alt text, and CSP `img-src 'self'` is the backstop. Image bytes are served with the detected type, `nosniff`, `default-src 'none'; sandbox`, and an immutable digest-keyed cache.
- Service management is part of the binary: `docket service install` writes a marker-owned user service and waits for health; `status|start|stop|restart|logs|uninstall` manage it. Linux uses a systemd unit in `~/.config/systemd/user/` with `systemctl --user`; macOS uses a LaunchAgent plist in `~/Library/LaunchAgents/` with `launchctl` and a log file because launchd has no journal. It never uses sudo, never writes a system-wide service, refuses a file it did not write unless `--force` backs it up, and refuses other platforms or a missing `systemctl`/`launchctl` instead of pretending.
- Project settings are a wide two-pane dialog: a fixed-height shell with a section rail (General, Statuses, Labels, Epics, Delete) and one independently scrolling panel, so switching sections never resizes or reflows the dialog. On phones the rail becomes a scrollable tab strip. Epics are managed there (add, rename, archive, restore) as well as from a ticket.
- Epic: a project-scoped grouping (`epics` table, schema 7) that a ticket references at most once (`tickets.epic_id`). It is not a work item — no status, no board column, no subticket relation — so it can group independent tickets without touching their workflow. Names are unique per project; archived epics keep their tickets but accept no new ones. Use epics instead of prefixing titles with an area name.
- Ticket ownership lives in Docket, not in the harness: `tickets.owner_mode` (`open`|`scoped`) plus `owner_session`, set from the caller-supplied `X-Docket-Session` at creation (no header → `open`). A scoped ticket refuses updates from other sessions with `409` naming the owner; comments and attachments stay open so notes never dead-end. Ownership is coordination, not authentication, and the unauthenticated owner endpoint is the human override in the UI. `docket migrate ownership` converts legacy Pi claims once.
- Agent surface ships in the binary: `docket mcp` serves MCP over stdio from the same API client as the CLI, so OpenCode and any MCP client get projects, tickets, comments, history, events, and image uploads with the same ownership rules. Scope resolves from `project_id`, `--project`, or the folder binding; tickets created through it are scoped to `DOCKET_SESSION`. The Pi extension remains separate local tooling.
- CLI output split, final shape: errors and the person-facing `doctor`/`update` results print prose on an interactive terminal, while stdout stays one JSON object for every command when piped, redirected, or captured, and `--json` forces JSON everywhere. Ticket, project, comment, event, and attachment reads stay JSON in all cases, because their consumers are agents and scripts. On a terminal, writes print one summary line (`Ticket #12 “Add login” · To Do · v3`); piped output keeps the full object.
