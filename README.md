# Uplink

Uplink is a local, read-only MCP server for software projects you explicitly register. It supports Streamable HTTP and stdio on macOS and Linux 5.6 or later. It reads the current filesystem and Git repository on demand and runs as a single executable.

## Install and register a project

Build with Go 1.27.1 or later. Install ripgrep separately if you want it available for larger literal searches.

```sh
make install
export PATH="$HOME/.local/bin:$PATH"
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

## Use the tools

| Tool | Typical arguments |
| --- | --- |
| `list_projects` | No arguments. Returns aliases and descriptions. |
| `list_directory` | `project`, optional `path`, `depth` (default 1) |
| `find_files` | `pattern`, optional `project`. An exact filename can return candidates from several projects. |
| `read_file` | `project`, `path`, optional inclusive `start_line` and `end_line` (1-based) |
| `search` | `query`, optional `project`, `glob`, `regex`. Search is case-sensitive. Regex uses Go syntax. |
| `git_status` | `project`, optional `path`. Reports staged, unstaged and untracked changes. |
| `git_diff` | `project`, optional `path`, `staged`, `base`. Defaults to index versus working tree. Set `staged` for HEAD versus index, or specify a base branch, tag, ref or full SHA-1. |
| `git_log` | `project`, optional `path`, `limit`. Returns commit IDs and timestamps for commits that changed visible paths relative to their first parent. |
| `get_project_context` | `project`. Returns a README excerpt, two levels of the tree and a Git working tree summary when available. |

Use slash-separated paths relative to the alias. Use `.` for the top-level directory. Name patterns apply to the basename when they contain no slash. Other globs apply to the full relative path, and `**` can span directories. Discovery and search respect nested `.gitignore` files by default. A directly named file remains readable unless a security exclusion applies.

List, find, read, search and Git results accept `offset` and `limit`. When a response includes `next_offset`, pass it back with the same arguments. Results read live state, so changes between calls can shift page boundaries. Inspect `truncated`, `notice` and per-item omission markers. A very long line can be clipped. Diff edits include their old or new line numbers. Binary, oversized and unreadable files can have a change summary without text edits.

Try “Find allocator.go and review it,” “What has Codex changed in Ruga?”, or “Search Ghostdive for references to encryption” after registering those repositories.

## Connect ChatGPT over Secure MCP Tunnel

1. Open [Platform tunnel settings](https://platform.openai.com/settings/organization/tunnels). Create a tunnel and associate it with the Platform organisation and ChatGPT workspace you plan to use. Tunnel creation requires **Tunnels Read + Manage**. Running a tunnel or selecting it in ChatGPT requires **Tunnels Read + Use**. The ChatGPT workspace must permit custom MCP servers.
2. Create a separate restricted runtime key whose principal has **Tunnels Read + Use** for the tunnel. Load it from your local secret store into the tunnel client's `CONTROL_PLANE_API_KEY` environment. Keep the key out of the Uplink configuration, repository, command history and launch agent. Use an admin key only for tunnel management when the management CLI requires it.
3. Install the supported [official tunnel-client release](https://github.com/openai/tunnel-client/releases/latest). Run `uplink doctor` and start `uplink serve` in a separate terminal. Set `CONTROL_PLANE_TUNNEL_ID` to the tunnel ID and initialise an HTTP profile.

   ```sh
   tunnel-client help quickstart
   tunnel-client init \
     --sample sample_mcp_remote_no_auth \
     --profile uplink-local \
     --tunnel-id "$CONTROL_PLANE_TUNNEL_ID" \
     --mcp-server-url http://127.0.0.1:8765/mcp
   tunnel-client doctor --profile uplink-local --explain
   tunnel-client run --profile uplink-local
   ```

   For the official client's stdio mode, use `--sample sample_mcp_stdio_local` and replace `--mcp-server-url ...` with `--mcp-command '/absolute/path/to/uplink serve --transport stdio'`. The tunnel client launches Uplink for that profile.

4. Check the tunnel client's local `/healthz`, `/readyz` and `/ui` on the health address reported by the client. The standard health address is `127.0.0.1:8080`. Keep the daemon running during plugin discovery and use. If the tunnel is missing in ChatGPT, check its workspace association and **Tunnels Read + Use** permissions.
5. Open [ChatGPT Plugins](https://chatgpt.com/plugins), select **+** → **Add custom MCP server**, choose **Tunnel**, then select the tunnel or enter its ID. For the loopback configuration above, choose the option for a server without its own authentication. Review the plugin permissions and create it privately. Enable it in a chat and ask it to list projects, then find and read a known harmless file in one of them.

See the [Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels) and [tunnel-client onboarding](https://github.com/openai/tunnel-client/blob/master/docs/onboarding.md) for account and network diagnostics.

## Run Uplink with launchd on macOS

After `uplink init`, copy [the example plist](examples/com.uplink.server.plist) to `~/Library/LaunchAgents/com.uplink.server.plist`. Replace the username and paths with your absolute paths. Stop any foreground server on port 8765, then run:

```sh
plutil -lint "$HOME/Library/LaunchAgents/com.uplink.server.plist"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.uplink.server.plist"
launchctl print "gui/$(id -u)/com.uplink.server"
```

After changing the listening address, transport, audit path, or binary, restart with `launchctl kickstart -k "gui/$(id -u)/com.uplink.server"`. Unload with `launchctl bootout "gui/$(id -u)/com.uplink.server"`. This launch agent runs Uplink. Run the official tunnel client separately with the runtime key provisioned through your local secret store.

## Development

Run `make check` for formatting, linting, race-enabled tests, vet and a clean executable build. Tests use synthetic temporary projects and repositories. The Git executable is used only to construct test fixtures.

See [Security](SECURITY.md) for the trust boundary and limits.
