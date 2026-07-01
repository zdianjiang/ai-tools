---
name: ssh-mcp
description: Use when the user wants to run SSH commands, keep an SSH shell open across multiple turns, continuously listen to remote output, or transfer files with SCP.
---

# SSH MCP

Use the `ssh-mcp` MCP tools for SSH work:

- Use `ssh_exec` for one-shot command execution.
- Use `ssh_open_session`, `ssh_write_session`, `ssh_read_session`, and `ssh_close_session` when the user wants multi-turn shell interaction or continuous listening.
- Use `scp_download` and `scp_upload` for SCP-style file transfer, including recursive directory copy.
- Use `ssh_list_sessions` to inspect persistent sessions held by this MCP server process.

Authentication supports either `password` or `privateKey`. Prefer `privateKey` when the user provides key material or a key path.
