---
name: serial-mcp
description: Use when the user wants to list serial ports, read or write UART/COM ports, send text/hex/base64 frames, continuously monitor serial output, or debug RTS/DTR/status-line behavior.
---

# Serial MCP

Use the `serial-mcp` MCP tools for local serial-port work:

- Use `serial_list_ports` first when the user has not provided a port name.
- Use `serial_exchange` for command/response device protocols.
- Use `serial_monitor` when the user wants to watch unsolicited output.
- Use `serial_open_session`, `serial_read_session`, `serial_write_session`, and `serial_close_session` when the user wants continuous listening or a port held open across multiple actions.
- Use `serial_signals` for RTS/DTR, break, CTS/DSR/RI/DCD, or line-status checks.

Default to `baudRate: 115200`, `dataBits: 8`, `parity: "none"`, and `stopBits: "one"` unless the user provides different settings.
