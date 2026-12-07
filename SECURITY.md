# Security

## Trust boundary

The local operator controls the configuration, executable, project registration and tunnel access. Start with specific project roots and run Uplink as an unprivileged user. Keep its configuration and audit log in a private directory outside registered projects. Each authenticated caller can inspect every registered alias. HTTP binds only to loopback, checks the request Host and rejects browser Origin headers. When HTTP bearer authentication is configured, Uplink compares fixed-size token hashes in constant time and strips the Authorization header before MCP dispatch. Missing and invalid credentials receive the same challenge. Authorization headers stay out of tool audit records and authentication errors. Without a token, other local processes can access the loopback endpoint. Prefer stdio with Secure MCP Tunnel when the tunnel client can launch Uplink. Restrict who can use the tunnel or plugin.

Uplink pins registered roots at startup and when registration changes. Reads resolve relative paths from pinned directory descriptors and refuse symbolic links, special files and regular files with multiple hard links. Linux uses `openat2` with `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS`. macOS uses `openat` with `O_NOFOLLOW_ANY`. Path checks reject absolute paths, parent traversal, control characters and noncanonical components. File identity and type are checked when opening path components so replacement races fail closed. An already opened file or directory can remain readable if it is moved after opening. Register only roots on filesystems you trust, with known mount contents and local writers you trust. Mount points inside a registered root are part of that root's visible tree. A privileged local process can change those mounts or the host itself.

The HTTP token must come from the process environment or a private file outside project roots. It is loaded once at startup. Restart Uplink to apply token changes. Provision a separate token for the local hop and keep it out of repositories and tool inputs.

## Configuration reload

The server checks the configuration file once per second. The file must be a regular, single-link file owned by the server user with mode `0600` or `0400`. Its path and audit directories must have trusted local owners and restrictive write permissions. Sticky, root-owned temporary ancestors are permitted. Keep any filesystem ACLs on those directories consistent with these restrictions.

An update is published only after its settings validate and all new roots have been opened. On failure the last valid snapshot stays in effect. Removing the configuration file is a failed update. Remove a project with the CLI or publish a valid empty project table to revoke access. Revocation is immediate once the new snapshot is published. In-flight calls affected by a root or exclusion change are cancelled, and any result they have yet to hand to the MCP transport is discarded. Calls already handed to the transport may still arrive at the client. Retired descriptors stay open until their last request finishes. Unchanged registrations retain their original pinned directory even if another directory takes its place on disk.

## Data exposure

Default exclusions cover Git metadata, common credential stores, environment files, private keys and common sensitive configuration names. Global and per-project exclusions are additive and apply to directory listing, filename discovery, reads, search, repository inspection and project context. Globs match case-insensitively after Unicode normalisation. For nested relative patterns, use `**/name` when a rule should apply at any level. `.gitignore` is a discovery filter for listing, search and untracked status, so use security exclusions for files that should never be readable.

Exclusion patterns cannot detect every secret embedded in source code, documentation, historical blobs, descriptions, branch names or filenames. Review what the workspace can access, including the repository's history. Tool responses may be transmitted to OpenAI when you use the tunnel. Uplink labels retrieved data as untrusted in its MCP instructions. File contents can include prompt injection and should be handled as data.

## Git and search

Git inspection reads ordinary SHA-1 repositories with a local `.git` directory. It reads references, the index and objects through a read-only, descriptor-bound adapter. Linked worktrees, Git metadata symlinks, alternate object directories, submodule objects and SHA-256 repositories are outside current support. Staged and historical output is filtered by each entry's project-relative path and mode before a blob is read. History omits free-form commit messages and author details. Renames can appear as a deletion and an addition. Git filters, external diff drivers, text converters, hooks and Git configuration includes never execute.

If ripgrep is present at a standard trusted installation path, it can rule out literal matches in larger text files. It receives only already validated text on stdin, uses fixed flags and an explicit pattern argument, and returns a match status. Uplink generates matching lines itself. Small files and regular expressions use Go. Maintain control of the executable at the chosen installation path.

## Limits and audit

Defaults are 1 MiB per readable file, 256 KiB per tool response, 100 items per page, four active tool requests and a 15-second deadline. The server also limits HTTP body size, traversal depth, per-directory entries, Git paths and history traversal. Deadlines are checked during traversal and I/O, but the kernel can delay returning a filesystem call. Repository data is parsed locally, so keep the binary and its dependencies updated.

By default, the audit file is local JSON Lines with owner-only permissions. It records dispatched tool name, known project alias, allowed requested relative path, outcome and duration. Unrecognised aliases and excluded or invalid paths are redacted. Query strings, tool result contents, revisions, credentials and absolute request paths are omitted. Filenames and aliases are still sensitive metadata. SDK schema rejections and pre-dispatch HTTP rejections never enter the tool audit. The active log rotates to a single `.1` archive at `audit_max_bytes` (4 MiB per file by default). A private advisory lock serialises append and rotation across local Uplink processes. When auditing is enabled, a write or rotation failure is reported on stderr and the tool returns an audit error in place of its result. Repair the log directory or file permissions and retry. Log files reopen on each call.

Report security issues privately to the project maintainer.
