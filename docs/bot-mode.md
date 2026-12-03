# Bot mode

A **TeknoirBot** is a computer with an AI council for a person. Inside it, `tnctl` runs in **bot mode**:
every fleet API call goes to the bot API with the bot's own key, instead of to the platform with the user's
Keycloak login. The bot works only in its own teamspace and cannot read device logins. At **Act as me** with
device access on, it runs device commands with its creator's rights (see [What a bot may do](#what-a-bot-may-do)).

A person's `tnctl` and a bot's `tnctl` are the same binary; the environment decides which it is.

## When bot mode is on

Bot mode is on when **both** of these variables are set and non-empty:

| Variable | Meaning |
| --- | --- |
| `TEKNOIRBOT_API` | The bot API's base, for example `https://tb-api.teknoir.cloud:8085/api/device/bot/v1`. |
| `TNCTL_BOT_KEY_FILE` | The file holding the bot's key. |

Two more are set for a bot:

| Variable | Meaning |
| --- | --- |
| `TEKNOIRBOT_NAMESPACE` | The bot's teamspace. **Required** in bot mode: without it every fleet call is a usage error (exit 2). |
| `TEKNOIR_DOMAIN` | The platform's domain. Informational (it appears in `-o json`), never used to reach anything. |

With bot mode on, `tnctl` never reads `~/.tnctl.yaml` and never uses the user's login: a `$HOME/.tnctl.yaml`
that names another domain or teamspace is ignored. `-n/--namespace` (or `TNCTL_NAMESPACE`) that names another
teamspace than `TEKNOIRBOT_NAMESPACE` is refused: _a TeknoirBot works only in its own teamspace
(`teknoir-demo`)_.

## Where the key comes from

The key is **a file in the bot's computer**, at the path `$TNCTL_BOT_KEY_FILE` (on a bot's computer,
`/run/teknoirbot/key`). A bot gets its key when its computer is made; re-creating the bot gives it a new
computer and a new key. `tnctl` reads the file on every request. It never prints, logs or reports the key.
When the file is missing or empty, every fleet call is refused before any request. Nothing goes to stdout.
stderr, exit 6:

```text
Error: the bot key is missing or empty (/run/teknoirbot/key): this computer predates the agent; re-create the bot
```

## What a bot may do

What a person's `tnctl` does with the fleet API, except `chat` and a person's `council` commands (refused,
below): `robots`, `robot` (show, `add`, `disable`, `enable`, `remove`), `config`, `devices`, `device`, `whoami`,
`api`, `inspect`, `mqtt stream`, `mqtt sample` and `mcp` (limited to the bot's teamspace). The platform decides
what the bot's creator may do in the teamspace (`whoami` reports `access none`, `read` or `creator`).

It also runs the one command that is the bot's own: [`council serve`](commands/council.md), the process of its
council image, which takes the chat turns the platform queues for the bot and answers them with the bot's key.
Every other `council` command is refused (see the table below). `tnctl council` itself and the `--help` of any
council command (or `tnctl help council …`) still print their help, and a mistyped subcommand, a missing or extra
argument, an unknown flag or a flag value of the wrong type (`--version abc`) is a usage error first (exit 2).
Other wrong flags, such as `role new` without `--job` or `apply` without `-f`, get the exit-6 refusal.
A bot's `mcp` runs without the council tools: `--council` is for a person's own agent, and `tnctl mcp
--council` and `tnctl agent install --mcp --council` are both refused before anything starts (exit 2) with
`--council is for a person's own agent: a TeknoirBot cannot drive a council`.

### Device commands

At **Act as me** with device access on, a bot runs device commands the way its creator does, with the
creator's live rights: `exec`, `logs`, `wg status` and `config … --wait=applied|ready` /
`config wait … --for applied|ready`. Reads run at once, and a risky command waits for the person's OK:
`tnctl` exits **10**, an approval card appears in the bot's chat, and running the same command again keeps
waiting. Exit **11** means the person said no, or the approval already ran; exit **8** means it is already
running; exit **6** is a refusal (the platform's own sentence is printed). Exit **2** means the command was
run outside a council turn: device commands run only inside one.

- `tnctl exec <device|robot> [--root] -- <command>` is non-interactive: `--timeout` defaults to 2m and is 1s to 10m,
  and it bounds the command only, never the wait for a person's OK.
- `tnctl logs <target> <resource|pod> [--tail N]`; following needs `-f` with `--for <dur>` of at most 2m:
  `-f` without `--for` is refused (`follow with --for 1m, or read --tail N`).
- `tnctl config <target> … --wait=applied|ready` and `tnctl config wait <target> --for applied|ready`
  ask for one grant for the whole wait.

The exit codes 2, 6, 8, 9, 10 and 11 are always `tnctl`'s answers, never a command's: a command on the
device that exits with one of them is exit **1** with "the command itself exited N".

Risky device commands wait for the person's OK: `kubectl` and `helm` writes, container writes,
`systemctl start|stop|restart|enable|disable`, reboot/shutdown, a recursive or forced `rm` outside `/tmp`,
writes to system files, package installs/removals, network changes, `mount`/`mkfs`/`dd`, cron, downloading
into a shell, and sending data off the device. Device secrets (keys, k3s tokens, `/etc/shadow`, sudoers, the
WireGuard config, `kubectl get secret`) are refused. Never run an interactive `tnctl ssh`, `socks-proxy`, or
background a device command with `&`.

The device's private key never reaches the bot's computer: `tnctl` lists only the device's public key and asks
the platform to sign each SSH login (`tnctl wg status` shows whether the tunnel comes up).

- `tnctl port-forward <device> <service> -- <command>` opens one of the device's published services on a free
  loopback port for one command: the command sees `TNCTL_FORWARD_PORT` and `TNCTL_FORWARD_URL`
  (`http://127.0.0.1:<port>`), and `tnctl` exits with its exit code. The command runs at most 2m and never sees
  the device grant. `tnctl port-forward <device> <service> --for <1s..10m>` prints the URL and forwards until the
  time is up. Without `--` or `--for` it exits 2. `ssh` (service `ssh` or `22`), `--to`, the legacy
  `local-port:host:port` form and `--port` are refused: a bot reaches ssh through `tnctl exec`.
- `tnctl ansible …` / `tnctl ansible-playbook …` run against the devices the namespace lists, with one device check
  for the whole run: `--list-hosts` first (with the namespace's device names and no login; the bot's own `tb-*`
  computer is never one), then one grant for every selected device, then the play. A run is capped at 10m, covers at
  most 16 devices (split it with `--limit`; each host's shared ssh connection holds one hub session and the hub
  admits 20 per bot) and takes at most `--forks 16`: more is exit 2 before the device check. `ansible-playbook`
  copies the main playbook next to the original and runs the copy, so the sha256 the check carried is what runs (a
  directory it cannot write falls back to re-hashing the original right before the start, exit 2 on a change). The argv
  may not set its own connection, user, key, inventory or playbook directory: `-i/--inventory/--inventory-file`,
  `-c/--connection`, `-u/--user`, `--private-key/--key-file`, `--ssh-common-args`, `--ssh-extra-args`,
  `--scp-extra-args`, `--sftp-extra-args`, `--become-method`, `-M/--module-path`, `--playbook-dir`,
  `--connection-password-file/--conn-pass-file` and `-k/--ask-pass` are refused with exit 2, and so is any
  `-e/--extra-vars` that sets a top-level `ansible_*` variable. A bot's `-e` is read strictly: only `key=value`
  words (plain names, no backslash or line break, no leading whitespace), inline JSON/YAML whose first byte is `{`
  and which is a map, and `@file` (copied into the run's directory and run from there) are accepted; anything else
  is exit 2 with `use -e key=value, -e '{...}' or -e @file`. YAML tags, anchors and merge keys are refused too,
  inline and in an `@file` (`use -e key=value, -e '{...}' or -e @file without YAML tags, anchors or merge keys`):
  ansible's loader acts on `{!!merge x: {ansible_become: true}}`, `{<<: {a: 1}}`, `{a: &x 1, b: *x}` and the like
  even when a plain map read does not. In bot mode every long option is spelled in full: a
  prefix (`--priv`, `--extra`) or an unknown option (`--foo`) is refused with exit 2, `-e=VALUE` is read as argparse
  reads it, and `--` is refused. tnctl's pins win over files and vars: it appends its own `-e @<run dir>/pin.json`
  as the last arguments, so `ansible_connection`, every variable of every ssh connection option and its aliases
  (`ansible_user` and `ansible_ssh_user`, `ansible_host` and `ansible_ssh_host`, `ansible_private_key_file` and
  `ansible_ssh_private_key_file`, the ssh/sftp/scp executables, every extra-args and password variable), the become
  method with `sudo` and its executable and flags, and each host's login and ssh args, are tnctl's whatever the
  inventory, a `host_vars/`/`group_vars/` file or the argv says. ansible's configuration is pinned too: every inherited
  `ANSIBLE_*` variable is dropped except a few benign ones, and `ANSIBLE_CONFIG` is the run's own `[defaults]`-only
  file. An argv that selects no device exits 3
  (`no device matches`), and so does a device with no usable login. `ansible` exiting 8 (a host was unreachable
  or failed) is exit 1 with `ansible exited 8 (a host was unreachable or failed)`; its 6, 9, 10 and 11 are exit 1
  too (`the command itself exited N`), since those codes are tnctl's own. A risky play (one that runs as root, or
  whose playbook sets `become: yes`) waits for the person's OK like any other change.

At Read only, Off, or Act as me with device access off, device commands are refused (exit 6): give the person
the exact command.

### Refused commands

A bot may **not** run the commands that hold a device login, nor a person's `chat` and `council` commands.
They are refused before anything runs, with exit code 6 and a message on stderr. Nothing goes to stdout.

| Refused | Why |
| --- | --- |
| `login` | A bot has no user login to make. |
| `ssh` (interactive), `socks-proxy` | They need an interactive terminal or a whole-network proxy a bot does not have: `"tnctl ssh" is not available to a TeknoirBot: a bot has no terminal: use tnctl exec <device> -- <command>.` `exec`, `logs`, `wg status`, `port-forward` and `ansible` work at Act as me with device access. |
| `wg-proxy`, `ansible-inventory` run by hand | They are a bot's own children: `tnctl` starts them from a device command, with the run's device grant. |
| the other `wg` subcommands, `ansible-inventory` run by hand | `wg` other than `status` opens tunnels no grant covers; `ansible-inventory` is a bot's own child (it needs the run's grant). |
| `bootstrap` (and its subcommands) | It generates the scripts that install a device. |
| `add` (and its subcommands), `domain` | They change where `tnctl` points, and a bot's platform is `$TEKNOIRBOT_API`. |
| `ns` **with** a teamspace | A bot has exactly one teamspace. `tnctl ns` without one (or with `--list`) lists them. |
| `chat` | It is the person's chat with a bot's council; a bot does not use it: `"tnctl chat" is not available to a TeknoirBot: a bot does not use the person chat.` |
| `council role …`, `council roster …`, `council apply` | Only a person reads and changes a bot's council: `"tnctl council role list" is not available to a TeknoirBot: only a person reads and changes a bot's council.` The quoted command is the command's path, without its arguments and flags. |

`--domain` and `--config` are refused with them (exit 2): a bot's platform comes from `$TEKNOIRBOT_API`.

A write that waits on the robot itself (`config … --wait`, and a bare `--wait`, which means `ready`) needs a
device shell: `--wait=published` always works, and `applied` and `ready` work at Act as me with device access.
Without device access they are refused before anything is written (exit 6).

A bot's **risky writes** wait for its creator's OK: a delete, a device disable, or turning a
resource off answers with the approval's id and **exit 10** (`-o json` code `approval_pending`), and
`tnctl approval wait <id>` ([`approval`](commands/approval.md)) waits for the answer, printing the
write's own result. A refusal is **exit 11** (`approval_declined`). A command run as root on the
bot's own computer goes through [`tnctl host run`](commands/host.md), which follows the same
protocol.

Use [`tnctl inspect`](commands/inspect.md) for logs and pods, and the fleet API through
[`tnctl api`](commands/api.md) for anything no command covers.

Device logins are refused outright: `Credentials` and `CredentialsBulk` answer without a request, and
`tnctl api` refuses any path with a `credentials` segment, in both modes.

## Who am I

```bash
tnctl whoami
```

stdout of `tnctl whoami` in bot mode:

```text
bot teknoir-demo/scout for a@b.c, access read, unit Karlstad (se-karlstad)
```

The unit is `—` when the bot is not placed in an organisation unit; the id in brackets is what
`tnctl robot add --unit` takes. A bot set to `creator` whose creator may only view acts at `read`, and the line
ends the access with `(set to creator, but a@b.c may only view)`. `-o json` prints the platform's answer:

```json
{"mode":"bot","bot":{"namespace":"teknoir-demo","name":"scout","unit":"Karlstad","unitId":"se-karlstad","access":"read","configuredAccess":"read"},"creator":{"email":"a@b.c"},"domain":"teknoir.cloud"}
```

`access` is the level the bot acts at, `configuredAccess` the level its creator set.

Outside bot mode the same command prints the person: `user a@b.c on teknoir.cloud, teamspace teknoir-demo`.

## The routes in bot mode

The fleet root is the bot API's: `$TEKNOIRBOT_API/fleet`, and a teamspace's base is
`$TEKNOIRBOT_API/fleet/<namespace>`. Every fleet route keeps its path below that base, so
`tnctl api GET teknoir-demo/robots` works the same in both modes.

Every request carries `Authorization: Bearer <key>`, with the key file's content trimmed. `$TEKNOIRBOT_API`
must be `https` (only a loopback address may be plain `http`, which the tests use): the key must not travel
in clear text, so anything else exits 6 with _TEKNOIRBOT_API must be https_.

`-d` is the global `--domain`; send a body with `--data`.

## See also

- [`whoami`](commands/whoami.md), [`api`](commands/api.md), [`inspect`](commands/inspect.md), [`mqtt`](commands/mqtt.md), [`mcp`](commands/mcp.md), [`chat`](commands/chat.md), [`council`](commands/council.md)
- [Configuration](configuration.md) — the user's `~/.tnctl.yaml`, which bot mode ignores.
