# Serial MCP

Local Codex plugin that exposes serial-port read, write, exchange, continuous monitor, and signal-line debugging tools through an MCP stdio server implemented in Go.

## What this plugin is

A Codex plugin is the package format: `.codex-plugin/plugin.json` contains metadata and tells Codex what the plugin contributes.

This plugin contributes an MCP server. MCP is the tool protocol Codex uses here to call the Go process over stdio. The Go binary receives JSON-RPC messages from Codex, performs local serial-port operations, then returns tool results.

## Install

### Codex plugin install

Then run `plugin add` with the discovered path, for example:

```powershell
& "codex.exe" plugin add serial-mcp@personal
```

Linux/macOS:

```bash
./scripts/install-codex.sh
codex plugin add serial-mcp@personal
```

### Codex Desktop verification

After installation:

1. Check the plugin status:

```powershell
& "codex.exe" plugin list
```

`serial-mcp@personal` should show `installed, enabled`.

2. Fully quit Codex Desktop and reopen it.
3. Start a brand-new thread.
4. Test the plugin with:

```text
[@serial-mcp](plugin://serial-mcp@personal) List available serial ports.
```

If the skill appears but MCP tools do not load in the thread, verify the installed runtime config under `C:\Users\<you>\plugins\serial-mcp\.mcp.json`. In our working setup, pointing the installed plugin config directly at `bin\serial-mcp.exe` was more reliable than going through a wrapper script.

## Tools

- `serial_list_ports`: list local serial ports and USB metadata when available.
- `serial_write`: open a port, write text/hex/base64 bytes, then close it.
- `serial_read`: open a port and read bytes for a bounded time window.
- `serial_exchange`: write bytes, wait briefly, then read the response.
- `serial_monitor`: collect timestamped serial chunks for debugging.
- `serial_signals`: set RTS/DTR, optionally send break, and report modem status bits.
- `serial_open_session`: open a port and keep it open with a background listener.
- `serial_write_session`: write bytes to an open session.
- `serial_read_session`: read and clear buffered bytes from an open session.
- `serial_list_sessions`: inspect open sessions and buffer sizes.
- `serial_close_session`: close an open session and release the port.

Use the session tools for continuous listening. Session state lives inside the running MCP server process, so it persists while Codex keeps the plugin server alive.
