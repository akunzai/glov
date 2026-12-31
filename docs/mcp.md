# MCP and the agent skill

## Connect an MCP client

Point the client at `glov mcp`. For Claude Code:

```sh
claude mcp add glov -- glov mcp
```

The tools are `vm_list`, `vm_status`, `vm_configure`, `vm_start`, `vm_stop`, `vm_reboot` and `vm_wait`; `screenshot`, `click`, `move`, `drag`,
`type`, `key` and `scroll`; `exec`, `exec_start`, `exec_read` and `exec_kill`; `file_read`, `file_write`, `copy_to_vm`
and `copy_from_vm`; `share_sync`; `snapshot_list`, `snapshot_create`, `snapshot_revert` and `snapshot_delete`; and, for
isolated VMs, `egress_list`, `egress_allow`, `egress_remove` and `egress_log` (changes are refused until
`glov egress mcp <vm> on`). Secrets (`glov secret`, model-API keys included) have no MCP tool.

On a Windows host, `glov mcp` (`claude mcp add glov -- glov mcp` there too) serves the tools of the features that
edition has, with the same names and input schemas: the `vm_*` tools, `exec`, `exec_start`, `exec_read`, `exec_kill`,
`file_read`, `file_write`, `copy_to_vm`, `copy_from_vm`, `share_sync`, the `snapshot_*` tools (disk-only: the VM must be
stopped), and `egress_list`, `egress_allow`, `egress_remove` and `egress_log` for isolated VMs (changes refused until
`glov egress mcp <vm> on`). They drive its Windows VMs (`glov vm create <vm> --os windows`) too, except the egress ones.
`screenshot`, `click`, `move`, `drag`, `type`, `key` and `scroll` are for those Windows VMs; a Linux VM there has no
screen and refuses them. It differs in these ways:

- `exec` and `exec_start` take no `stdin`, and `as` defaults to root (LocalSystem in a Windows guest). `exec` keeps no log file on the host: its reply
  holds the last 50 lines and the line count, and `exec_read` from cursor 0 reads the whole output from glovd's
  last 16 MiB.
- `vm_reboot` takes no `force`.
- `copy_to_vm` and `copy_from_vm` take host paths in the VM's shares (a `rw` one when copying from the guest) or
  `%LOCALAPPDATA%\glov\scratch`, and `glov` reads and writes them as the user, as `glov cp` does.

Each call opens its own connection to glovd, which checks the caller is its owner, as it does for the CLI.

## Agent skill

[`skills/glov`](../skills/glov/SKILL.md) teaches a coding agent what `glov --help` does not: readiness checks,
`exec`/`cp`/`share` pitfalls and troubleshooting. Install it with
[Skills Manager](https://github.com/akunzai/skills-manager): `skills add akunzai/glov --skill glov`.
The same text is built into `glov`: `glov guide` prints the skill, `glov guide troubleshooting` its reference.
Product behaviour and exit codes (for example `glov exec --as user` exits 75 until someone has signed in) are in `glov <command> --help`.
