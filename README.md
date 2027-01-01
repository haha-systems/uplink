# Uplink

Uplink is a local MCP server for software projects that you register. Read-only access is the default. You can enable file changes and predefined tasks for each project in local configuration. It supports Streamable HTTP and stdio on macOS 13 or later and Linux 5.6 or later. It runs as a single executable.

## Install and register a project

Release archives cover macOS and Linux on ARM64 and AMD64. Each contains a single executable and example configuration. Search has no external runtime dependency.

### Install an approved release archive

In [GitHub Releases](https://github.com/haha-systems/uplink/releases), download the archive for your platform and its `SHA256SUMS`. Versions listed in Actions artifacts are candidates. On macOS and Linux, `uname -m` reports `arm64` or `aarch64` for ARM64, and `x86_64` for AMD64. This example uses the macOS ARM64 archive:

```sh
archive=uplink_0.1.0_darwin_arm64.tar.gz
awk -v file="$archive" '$2 == file { print }' SHA256SUMS | shasum -a 256 -c - &&
  tar -xzf "$archive" &&
  install -d "$HOME/.local/bin" &&
  install -m 0755 "${archive%.tar.gz}/uplink" "$HOME/.local/bin/uplink"
export PATH="$HOME/.local/bin:$PATH"
uplink version
```

Linux systems without `shasum` can use `sha256sum -c -` in the checksum command. Run the extraction only after verification succeeds.

### Install with Homebrew

Once the maintainer publishes the matching formula in a tap, use its owner and tap name:

```sh
brew install OWNER/TAP/uplink
uplink version
```

The formula selects the archive and checksum for your platform. The release build supplies the formula and its matching checksums. [Release process](RELEASE.md)

### Build from source

Use Go 1.27.1 or later. The repository selects Go 1.27.4 for development and release builds.

```sh
make install
export PATH="$HOME/.local/bin:$PATH"
```

### Register your first project

```sh
uplink init
uplink project add ruga /absolute/path/to/ruga "Ruga source and tests"
uplink project list
uplink doctor
uplink serve
```

The default configuration is `$XDG_CONFIG_HOME/uplink/config.toml` when that variable is an absolute path, or `~/.config/uplink/config.toml` otherwise. Use `uplink --config /path/to/config.toml COMMAND` to select a different file. See [the example configuration](examples/config.toml) for all settings.

`init` starts with zero projects. Use `uplink project remove ALIAS` to revoke registration. Running HTTP and stdio servers check the file once per second. A valid update takes effect without restarting. At publication, removals, root changes, and exclusion changes cancel affected requests. Invalid updates leave the last valid configuration in effect and report the reason on stderr. Use `uplink doctor` to check the saved configuration. Changing `transport`, `listen`, or `audit_path` requires a restart. Use `uplink version` to identify the binary.

Keep the configuration file owned by the server user with mode `0600` or `0400`. Save manual edits by atomically replacing the file, as the project commands do. Register a specific project directory. Broad roots such as your home directory are rejected.

The HTTP endpoint is `http://127.0.0.1:8765/mcp`. Keep it on loopback. A local MCP client can also launch:

```sh
uplink serve --transport stdio
```

STDOUT is reserved for MCP traffic in stdio mode.

## Authenticate local HTTP

Set one credential source in the Uplink process environment before starting HTTP:

- `UPLINK_HTTP_TOKEN` contains a randomly generated bearer token. Use at least 32 random bytes encoded as hex or base64url.
- `UPLINK_HTTP_TOKEN_FILE` is the absolute path to a user-owned file with mode `0600` or `0400`. Put the raw token on one line, outside all authorised project roots.

Send the token in the `Authorization: Bearer …` header of every MCP HTTP request. Uplink reads the credential at startup. Restart the HTTP process to rotate the credential. `uplink doctor` reports the authentication mode and checks the selected source. Uplink warns on startup when neither variable is set and HTTP is open to local processes. Keep tokens out of TOML, command arguments, and shell history.

## Use the tools

| Tool | Typical arguments |
| --- | --- |
| `list_projects` | No arguments. Returns aliases and descriptions. |
| `list_directory` | `project`, optional `path`, `depth` (default 1) |
| `find_files` | `pattern`, optional `project`. An exact filename can return candidates from several projects. |
| `read_file` | `project`, `path`, optional inclusive `start_line` and `end_line` (1-based). Returns `content_hash` (base64url SHA-256) in metadata. |
| `search` | `query`, optional `project`, `glob`, `regex`. Search is case-sensitive. Regex uses Go syntax. |
| `git_status` | `project`, optional `path`. Reports staged, unstaged and untracked changes. |
| `git_diff` | `project`, optional `path`, `staged`, `base`. Defaults to index versus working tree. Set `staged` for HEAD versus index, or specify a base branch, tag, ref or full SHA-1. |
| `git_log` | `project`, optional `path`, `limit`. Returns commit IDs and timestamps for commits that changed visible paths relative to their first parent. |
| `get_project_context` | `project`. Returns a README excerpt, two levels of the tree and a Git working tree summary when available. |
| `apply_patch` | `project`, `patch` (unified diff), optional `expected_hashes` (map of relative path to base64url SHA-256). Requires `allow_write = true`. |
| `run_task` | `project`, `task` (name from local config). Starts the task asynchronously and returns `task_id`. Requires `allow_tasks = true`. |
| `clio_chat` | Optional [Clio chat](#optional-clio-chat) with `message`, optional `history` and `max_tokens`. |
| `get_task_result` | `task_id`, optional `project`. Returns status, exit code, stdout, stderr, duration, and whether output was truncated. |

Git diff bases are limited to commits reachable from HEAD or visible branch, tag, or remote-tracking refs. Set `allow_unreachable_git_history = true` under a specific project in local TOML if you need to compare against a dangling commit by its full object ID. `git_log` still follows HEAD. Path exclusions and resource limits apply in both modes.

Use slash-separated paths relative to the alias. Use `.` for the top-level directory. Name patterns apply to the basename when they contain no slash. Other globs apply to the full relative path, and `**` can span directories. Discovery and search respect nested `.gitignore` files by default. A directly named file remains readable unless a security exclusion applies.

List, find, read, search, and Git results accept `offset` and `limit`. Pass `next_offset` with the same arguments to continue. For `find_files` and `list_directory`, prefer passing `next_cursor` as `cursor` with the same query and an omitted or zero offset. The cursor resumes after the last entry without reopening earlier subtrees. Results read live state, so edits between calls can shift page boundaries.

When a `read_file` or `search` line has a `continuation`, call `read_file` with its project and path, the line number as `start_line`, and the returned `byte_offset` and `line_version`. Append each returned fragment in order. Repeat while a continuation is present. Omit the page offset when resuming a line. Each call reapplies the current project rules and verifies that the line's text still matches its version.

`truncated` marks a page or line that did not fit in full. `incomplete` and `notice` identify data that could not be inspected, such as oversized search candidates, unreadable directories, or missing Git history. Git diffs can return change summaries without text edits for binary, oversized, or unreadable files.

Try “Find allocator.go and review it,” “What has Codex changed in Ruga?”, or “Search Ghostdive for references to encryption” after registering those repositories.

## Enable write access and tasks

Projects are read-only by default. To allow edits or predefined tasks, edit your local `config.toml`:

```toml
task_timeout_seconds = 60
task_max_output_bytes = 65536

[projects.example]
root = "/absolute/path/to/example"
description = "Example project"
allow_write = true
allow_tasks = true

[projects.example.tasks.test]
command = ["go", "test", "./..."]
description = "Run unit tests"
timeout_seconds = 30
max_output_bytes = 65536
```

`allow_write` and `allow_tasks` are independent flags. Remote clients cannot change permissions or task definitions.

Call `read_file` before `apply_patch` to get each existing file's `content_hash`. Supply those hashes in `expected_hashes`. If any hash does not match, Uplink rejects the entire patch. If a write fails partway through a patch, Uplink rolls back earlier changes.

## Optional Clio chat

Set these environment variables on the Uplink process that can reach your
OpenAI-compatible model server. Replace the example IP, port and model ID.
Use the exact ID from the server's GET /v1/models response.

```sh
export UPLINK_CLIO_BASE_URL='http://127.0.0.1:8000/v1'
export UPLINK_CLIO_MODEL='your-loaded-model-id'
export UPLINK_CLIO_SYSTEM='You are Clio, an independent research reviewer. Separate observations from predictions. Never claim experiments you did not run.'
```

The first two variables enable clio_chat. The system instruction is optional.
Supply UPLINK_CLIO_API_KEY through the local service environment if required.
Use HTTPS for sensitive data. Plain HTTP exposes prompts and tokens on the network.
Only loopback or private IP literals are accepted. No redirects or environment proxies.

Restart Uplink and refresh the MCP tool list. To disable chat, remove the base URL
and restart. Every authorised Uplink client can use the model when enabled.
The normal Uplink timeout applies. For long answers consider timeout_seconds = 90
in the top-level config. This affects all tools. Use a smaller max_tokens if needed.

Example clio_chat arguments for a follow-up:

```json
{
  "message": "What would falsify that prediction?",
  "history": [
    {"question": "Which control would you add?", "answer": "A random permutation."}
  ],
  "max_tokens": 512
}
```

Omit history for an independent review. Each call uses only the configured system
instruction and the supplied text. Uplink keeps no conversation state, sends no
tools or project files automatically and never executes model output. This API
does not join an existing Desktop session. Treat replies as untrusted text.
The normal audit log records timing and outcome without prompts or replies.
The upstream server may have its own logs.

Limits are eight history pairs, 64 KiB of encoded input, 4096 output tokens
(default 512), 1 MiB of upstream JSON and the usual Uplink response budget.
Read items[0].answer and check truncated before using the answer.

## Connect ChatGPT over Secure MCP Tunnel

1. Open [Platform tunnel settings](https://platform.openai.com/settings/organization/tunnels). Create a tunnel and associate it with the Platform organisation and ChatGPT workspace you plan to use. Tunnel creation requires **Tunnels Read + Manage**. Running a tunnel or selecting it in ChatGPT requires **Tunnels Read + Use**. The ChatGPT workspace must permit custom MCP servers.
2. Create a separate restricted runtime key whose principal has **Tunnels Read + Use** for the tunnel. Load it from your local secret store into the tunnel client's `CONTROL_PLANE_API_KEY` environment. Keep the key out of the Uplink configuration, repository, command history and launch agent. Use an admin key only for tunnel management when the management CLI requires it.
3. Install the supported [official tunnel-client release](https://github.com/openai/tunnel-client/releases/latest). Prefer stdio when the tunnel client can launch Uplink on the same machine. The client starts and supervises the Uplink process without opening a local HTTP port. Set `CONTROL_PLANE_TUNNEL_ID` to the tunnel ID and give the client the absolute path to the executable.

   ```sh
   tunnel-client init \
     --sample sample_mcp_stdio_local \
     --profile uplink-local \
     --tunnel-id "$CONTROL_PLANE_TUNNEL_ID" \
     --mcp-command '/absolute/path/to/uplink serve --transport stdio'
   tunnel-client doctor --profile uplink-local --explain
   tunnel-client run --profile uplink-local
   ```

4. Check the client’s local `/healthz`, `/readyz`, and `/ui` on the health address it reports. Keep the daemon running during plugin discovery and use. If the tunnel is missing in ChatGPT, check its workspace association and **Tunnels Read + Use** permissions.
5. In [ChatGPT Plugins](https://chatgpt.com/plugins), select **+** → **Add custom MCP server** → **Tunnel** and select the tunnel or enter its ID. For these profiles, choose the option for a plugin without its own authentication. OpenAI authenticates the tunnel separately, and the client supplies any local HTTP credential. Create the plugin privately and test it with a harmless file read.

### Use authenticated HTTP behind the tunnel

Use this setup when the tunnel client needs to connect to an independently managed Uplink server. Start Uplink on loopback with one of the credential sources described above. In the tunnel client's environment, load the same token into `UPLINK_HTTP_TOKEN` from your local secret store and keep the separate OpenAI runtime key in `CONTROL_PLANE_API_KEY`.

```sh
export UPLINK_MCP_AUTHORIZATION="Bearer $UPLINK_HTTP_TOKEN"
export MCP_EXTRA_HEADERS='Authorization: env:UPLINK_MCP_AUTHORIZATION'
export MCP_OAUTH_DISCOVERY=disabled

tunnel-client init \
  --sample sample_mcp_remote_no_auth \
  --profile uplink-http \
  --tunnel-id "$CONTROL_PLANE_TUNNEL_ID" \
  --mcp-server-url http://127.0.0.1:8765/mcp
tunnel-client doctor --profile uplink-http --explain
tunnel-client run --profile uplink-http
```

The client sends the static header only to the configured MCP origin. Keep connector-side OAuth disabled for this static credential setup, since connector-forwarded headers can override the static header. Bearer forwarding was verified with the official tunnel client's local dev proxy. A hosted connection requires your tunnel credentials and workspace access. [Tunnel client configuration](https://github.com/openai/tunnel-client/blob/master/docs/configuration.md) · [Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels)

## Run Uplink with launchd on macOS

After `uplink init`, copy [the example plist](examples/com.uplink.server.plist) to `~/Library/LaunchAgents/com.uplink.server.plist`. Replace the username and paths with your absolute paths. Stop any foreground server on port 8765, then run:

```sh
plutil -lint "$HOME/Library/LaunchAgents/com.uplink.server.plist"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.uplink.server.plist"
launchctl print "gui/$(id -u)/com.uplink.server"
```

After changing the listening address, transport, audit path, or binary, restart with `launchctl kickstart -k "gui/$(id -u)/com.uplink.server"`. Unload with `launchctl bootout "gui/$(id -u)/com.uplink.server"`. This launch agent runs Uplink. Run the official tunnel client separately with the runtime key provisioned through your local secret store.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| The binary will not start | Check `uname -m` and the archive name. Uplink requires macOS 13 or a Linux kernel with `openat2` support, normally Linux 5.6 or later. Linux containers must permit that syscall. |
| `doctor` rejects the configuration | Confirm the server user owns the file and its mode is `0600` or `0400`. Use a regular file in a trusted directory. Check the path specified by `--config`. |
| A project change does not appear | Allow one reload interval, then inspect the server's stderr for a rejected update. A failing update leaves the previous authorised project set active. |
| HTTP returns 401 or 403 | For 401, supply the configured bearer token. For 403, use the loopback Host and port configured for Uplink. Browser Origin headers are rejected. |
| Git results are incomplete | Run the request with a narrower path. Check [supported Git formats and limits](SECURITY.md#git-and-search) if the data remains unavailable. |
| Responses report an audit error | Check free space, ownership and permissions in the local audit directory. Uplink withholds tool data until auditing works again. |
| The tunnel is missing or cannot find tools | Confirm `tunnel-client doctor` succeeds and the runtime is ready. Check the tunnel's workspace association and your permissions. For stdio, pass an absolute path to the Uplink binary and configuration. |

## Development

Run `make check` for formatting validation, linting, race-enabled tests, vet, and a clean executable build. Use `make lint` to apply formatting and rerun lint. Run `make ci-tools` to install the pinned check tools, `make vuln` to scan packages and the built binary, and `make fuzz` to exercise the fuzz targets. See the [release checklist](RELEASE.md) for distribution and security acceptance. Tests use synthetic temporary projects and repositories. The Git executable is used only to construct test fixtures.

See [Security](SECURITY.md) for the trust boundary and limits, and [Benchmarks](BENCHMARKS.md) for measured results and the reproduction command.
