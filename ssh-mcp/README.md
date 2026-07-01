# SSH MCP

Local Codex plugin that exposes SSH command execution, persistent interactive sessions, and SCP-style file transfer through an MCP stdio server implemented in Go.

## What this plugin is

A Codex plugin is the package format: `.codex-plugin/plugin.json` contains metadata and tells Codex what the plugin contributes.

This plugin contributes an MCP server. MCP is the tool protocol Codex uses here to call the Go process over stdio. The Go binary receives JSON-RPC messages from Codex, performs SSH and SCP operations, then returns tool results.

## Install

### Codex plugin install

Windows:

```powershell
codex.exe plugin add ssh-mcp@personal
```

If `codex.exe` resolves to the WindowsApps stub or PowerShell says `codex`/`codex.exe` is not recognized, find the real CLI first:

```powershell
Get-ChildItem "$env:LOCALAPPDATA\OpenAI\Codex\bin" -Recurse -File -Filter codex.exe |
  Select-Object -ExpandProperty FullName
```

Then run `plugin add` with the discovered path, for example:

```powershell
& "codex.exe" plugin add ssh-mcp@personal
```

Linux/macOS:

```bash
codex plugin add ssh-mcp@personal
```

`codex plugin add` installs the Codex plugin entry from the configured marketplace. The plugin runtime itself lives under `~/plugins/ssh-mcp` and uses `.codex-plugin/plugin.json`, `skills/`, `bin/`, and a platform-specific `.mcp.json`.

### Codex Desktop verification

After installation:

1. Check the plugin status:

```powershell
& "codex.exe" plugin list
```

`ssh-mcp@personal` should show `installed, enabled`.

2. Fully quit Codex Desktop and reopen it.
3. Start a brand-new thread before testing newly added MCP tools.

### Generic MCP install

For other MCP clients such as Claude Code, OpenCode, or custom hosts, use this project as a plain MCP server instead of a Codex plugin.

1. Build the binary for the host platform.
2. Copy the project or at least the `bin/` output to a stable location.
3. Add an MCP server entry in that client using an absolute binary path.

Windows example:

```json
{
  "mcpServers": {
    "ssh-mcp": {
      "command": "C:\\path\\to\\ssh-mcp\\bin\\ssh-mcp.exe",
      "args": []
    }
  }
}
```

Linux/macOS example:

```json
{
  "mcpServers": {
    "ssh-mcp": {
      "command": "/path/to/ssh-mcp/bin/ssh-mcp",
      "args": []
    }
  }
}
```

Ready-to-edit templates are included in:

- `mcp.server.windows.json`
- `mcp.server.linux.json`

### Codex runtime templates

The repo includes separate Codex MCP templates:

- `.mcp.windows.json`
- `.mcp.linux.json`

The install scripts copy the right one into the runtime directory as `.mcp.json`.

## Tools

- `ssh_exec`: open an SSH connection, run one command, and close it.
- `ssh_open_session`: open a persistent interactive shell session with background output buffering.
- `ssh_write_session`: write text to an open session, optionally appending a newline.
- `ssh_read_session`: read and clear buffered output from an open session.
- `ssh_list_sessions`: inspect open SSH sessions and buffer sizes.
- `ssh_close_session`: close a persistent session.
- `scp_download`: download one remote file, or recursively download a remote directory.
- `scp_upload`: upload one local file or inline content, or recursively upload a local directory.

Use the session tools for multi-turn dialogue and continuous listening. Session state lives inside the running MCP server process, so it persists while Codex keeps the plugin server alive.

## Recursive copy behavior

- For `scp_download` with `recursive: true`, `remotePath` must be a remote directory and `localPath` is the local destination directory. The remote directory basename is recreated under `localPath`.
- For `scp_upload` with `recursive: true`, `localPath` must be a local directory and `remotePath` is the remote destination directory. The local directory basename is recreated under `remotePath`.

## Linux support

- Remote Linux hosts are supported and are the primary target for recursive transfer features.
- Linux and macOS plugin hosts are also supported after building the native binary with `./scripts/build.sh` and using `.mcp.linux.json` as the runtime `.mcp.json`.
- Recursive transfer currently assumes the remote host provides `tar`, `scp`, `mkdir`, and `sh`.
