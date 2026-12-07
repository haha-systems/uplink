# Security

## Trust boundary

The local operator controls the configuration, executable, project registration and tunnel access. Start with specific project roots and run Uplink as an unprivileged user. Keep its configuration and audit log in a private directory outside registered projects. Anyone who can call the MCP endpoint can inspect every registered alias. HTTP is loopback-only, checks the request Host and rejects browser Origin headers. Other local processes can access the loopback endpoint. Use Secure MCP Tunnel for remote access and restrict who can use the tunnel or plugin.

Uplink opens each registered root at startup. Reads resolve relative paths from pinned directory descriptors and refuse symbolic links, special files and regular files with multiple hard links. Linux uses `openat2` with `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS`. macOS uses `openat` with `O_NOFOLLOW_ANY`. Path checks reject absolute paths, parent traversal, control characters and noncanonical components. File identity and type are checked when opening path components so replacement races fail closed. An already opened file or directory can remain readable if it is moved after opening. Register only roots on filesystems you trust, with known mount contents and local writers you trust. Mount points inside a registered root are part of that root's visible tree. A privileged local process can change those mounts or the host itself.

## Data exposure

Default exclusions cover Git metadata, common credential stores, environment files, private keys and common sensitive configuration names. Global and per-project exclusions are additive and apply to directory listing, filename discovery, reads, search, repository inspection and project context. Globs match case-insensitively after Unicode normalisation. For nested relative patterns, use `**/name` when a rule should apply at any level. `.gitignore` is a discovery filter for listing, search and untracked status, so use security exclusions for files that should never be readable.

Exclusion patterns cannot detect every secret embedded in source code, documentation, historical blobs, descriptions, branch names or filenames. Review what the workspace can access, including the repository's history. Tool responses may be transmitted to OpenAI when you use the tunnel. Uplink labels retrieved data as untrusted in its MCP instructions. File contents can include prompt injection and should be handled as data.

## Git and search

Git inspection reads ordinary SHA-1 repositories with a local `.git` directory. It reads references, the index and objects through a read-only, descriptor-bound adapter. Linked worktrees, Git metadata symlinks, alternate object directories, submodule objects and SHA-256 repositories are outside current support. Staged and historical output is filtered by each entry's project-relative path and mode before a blob is read. History omits free-form commit messages and author details. Renames can appear as a deletion and an addition. Git filters, external diff drivers, text converters, hooks and Git configuration includes never execute.

If ripgrep is present at a standard trusted installation path, it can rule out literal matches in larger text files. It receives only already validated text on stdin, uses fixed flags and an explicit pattern argument, and returns a match status. Uplink generates matching lines itself. Small files and regular expressions use Go. Maintain control of the executable at the chosen installation path.

## Limits and audit

Defaults are 1 MiB per readable file, 256 KiB per tool response, 100 items per page, four active tool requests and a 15-second deadline. The server also limits HTTP body size, traversal depth, per-directory entries, Git paths and history traversal. Deadlines are checked during traversal and I/O, but the kernel can delay returning a filesystem call. Repository data is parsed locally, so keep the binary and its dependencies updated.

By default, the audit file is local JSON Lines with owner-only permissions. It records dispatched tool name, known project alias, allowed requested relative path, outcome and duration. Unrecognised aliases and excluded or invalid paths are redacted. Query strings, tool result contents, revisions, credentials and absolute request paths are omitted. Filenames and aliases are still sensitive metadata. SDK schema rejections and pre-dispatch HTTP rejections never enter the tool audit. Rotate or remove the audit file locally and restart Uplink to reopen it.

Report security issues privately to the project maintainer.
