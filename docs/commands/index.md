# Command Reference

`tnctl` groups its functionality into focused subcommands. Run any command with `--help` for inline
usage, or follow the links below for full documentation.

## At a glance

| Command | Aliases | Description |
| --- | --- | --- |
| [`login`](login.md) | | Log in to the Teknoir platform via OAuth2 device flow. |
| [`add`](add.md) | | Add a resource (currently `add domain`). |
| [`domain`](domain.md) | | Select the active domain. |
| [`ns`](ns.md) | | Select the active namespace from the teamspaces of your account. |
| [`device`](device.md) | `dev` | Print detailed status for a device; `disable`, `enable`, `remove` (teamspace admin). |
| [`devices`](devices.md) | `devs` | Print a summary list of devices in the namespace. |
| [`robots`](robots.md) | | List the robots of the teamspace, or show one (`robot <name>`); `add`, `disable`, `enable`, `remove`. |
| [`config`](config.md) | | Read and override a robot's configuration: values, images, versions, revisions. |
| [`exec`](exec.md) | | Run a command on a device over WireGuard and pass its exit code through. |
| [`logs`](logs.md) | | Show the logs of a workload on a robot. |
| [`inspect`](inspect.md) | | Read a robot's pods, logs and installed Helm releases without opening a session. |
| [`chat`](chat.md) | | Chat with a TeknoirBot's council (a new chat asks the bot's default, or the one named with `--roster`) or with one of its members (`--member`), or list the bot's chat threads (`chat threads`). |
| [`mqtt`](mqtt.md) | | Follow the MQTT messages of the teamspace's devices. |
| [`mcp`](mcp.md) | | Run the read-only MCP server (stdio) for AI agents; `--council` adds the TeknoirBot council tools. |
| [`routine`](routine.md) | | A person's commands for a TeknoirBot's routines: list, show, create, apply, export, run, pause, resume, renew, take over, delete, pause all, and the runs and notices. |
| [`approval`](approval.md) | | A TeknoirBot's commands for the writes that wait for its creator's OK: `get`, `wait`. A bot's own; exit 10 and 11 are the approval states. |
| [`host`](host.md) | | A TeknoirBot's command to run one command as root on its own computer (`host run -- <command…>`), through the host agent and the same approval. A bot's own. |
| [`council`](council.md) | | A person's commands to read and change a TeknoirBot's council: `council role` (the members, [council-roles.md](council-roles.md)), `council roster` (the councils, [council-roster.md](council-roster.md)) and `council apply` (members and councils from a YAML file). `council serve` is the bot's own, hidden. |
| [`api`](api.md) | | Call the fleet API directly. |
| [`whoami`](whoami.md) | | Show who this `tnctl` works as: a person, or a TeknoirBot. |
| [`agent`](agent.md) | | Install the Teknoir agent kit (skills, MCP server, guard hook) for Claude Code, Codex and OpenCode. |
| [`ssh`](ssh.md) | | Open an interactive SSH session on a device through its tunnel. |
| [`port-forward`](port-forward.md) | | Forward a local port to a service on a device (`port-forward <device>` lists its services). |
| [`wg status`](wg.md) | | Show whether and how a device is reachable through its WireGuard tunnel, and which services it publishes. |
| [`ansible`](ansible.md) | | Run `ansible` / `ansible-playbook` with the devices as inventory (also `ansible-inventory`). |
| [`socks-proxy`](socks-proxy.md) | | Establish a SOCKS5 proxy via a device (legacy SSH tunnel only). |
| [`bootstrap`](bootstrap.md) | | Generate device provisioning scripts. |

## Who may do what

`tnctl` asks the platform's fleet API for everything: the teamspaces your account is in, the devices of your
organisation units, and the device login. The platform decides; `tnctl` shows what it answers. What each command
needs in the teamspace:

| Command | Needs |
| --- | --- |
| `ns`, `devices`, `device`, `robots`, `robot`, `config get/diff/links`, `logs`, `wg status`, `port-forward <device>` (list services) | Any device role (viewer, developer or admin). |
| `whoami`, `api` | Any logged-in account; `api` shows whatever the fleet API shows the account. |
| `inspect pod/logs/release` | The same access as opening a terminal in the robot (`pods/exec`), and `write` in the teamspace. |
| `mqtt stream`, `mqtt sample` | Any device role; the platform decides which topics the account may follow. |
| `chat` | Who may chat is who may open the bot's desktop: the bot's creator, and at Read only and Off also the teamspace's admins. The caller also needs a device role in the teamspace and permission to open a terminal (`pods/exec`) there, and the bot must be in your organisation units (outside them it is not found, exit 3). Anyone else is refused with the platform's reason, exit 6: `chat` prints `you cannot chat with <bot>: <reason>` (without a device role, the reason alone), and `chat threads` the reason alone. `--roster` on a chat someone else started is refused (`not_author`) unless you are the bot's creator: `Only the author of this chat or the bot's creator can change its council.` |
| `mcp` | Each tool needs what its command needs: `inspect_*` as `inspect pod/logs/release`, `mqtt_sample` and `mqtt_get_sample` as `mqtt stream`, `mqtt_read` reads the server's own captures and needs nothing more, `whoami` any logged-in account, the rest any device role. The `council_*` tools (with `--council`): `council_info`, `council_roles` and `council_routines` need any device role (viewer, developer or admin) and the bot in your organisation units (for `council_roles`, when it names one); `council_ask`, `council_run` and `council_result` need what `chat` needs. |
| `council role list/get/export`, `council roster list/get` | Any device role (viewer, developer or admin) and, with `--bot`, the bot in your organisation units. The instructions of a bot's own member (`role get --bot`) and the file of a bot's own member or of one of the bot's own councils (`role export --bot`, `role get --bot -o yaml`, `roster get <name> --bot <bot> -o yaml`) need what `chat` needs. |
| `council role new/archive`, `council roster add/remove/use/delete`, `council apply` | For a bot's own members and councils, and for which council is the bot's default (`roster use`, which may name a premade council), the bot's creator or a teamspace admin, among those who may chat with the bot; for shared members, a teamspace admin. Premade members and councils are read-only. `council role new --dry-run` saves nothing: it needs any device role (viewer, developer or admin) and, with `--bot`, the bot in your organisation units. |
| `approval get/wait`, `host run` | A bot's own commands: they run outside bot mode as a usage error, with the bot's key. `host run` needs a council turn (`$TEKNOIRBOT_TURN` and `$TEKNOIRBOT_CLAIM`) and the platform's live check of every command. |
| `council serve` | A bot's own command: it runs with the bot's key and its access level, so it needs nothing a person's account has. |
| `routine list/get/runs/notices` | Any device role (viewer, developer or admin) and the bot in your organisation units; `get` shows the prompt only to someone who may drive the bot. `routine create/apply/export/run/renew/takeover/delete` need what driving the bot needs, and the routine's owner or a teamspace admin; `routine pause/pause-all` need the owner, the bot's creator or a teamspace admin. |
| `config set/unset/delete/reset/try/untry/wait/promote`, `exec`, `port-forward` (forward a service over WireGuard) | Developer role; opening a session also needs permission to open terminals (`pods/exec`). |
| `ssh`, `bootstrap`, `ansible*`, legacy `port-forward`, `socks-proxy` | Developer role **and** permission to open terminals: they read the device login (user name, key, password) from the platform, which gives it only to those. A viewer gets a clear `403`. |
| `robot add` | Developer role in the teamspace. |
| `robot`/`device` `disable`, `enable`, `remove` | Teamspace admin. Everyone else gets `403` and exit code 6. |

A device outside your organisation units does not exist for you: the platform answers `404`, the same as for
a name that is not there.

### Errors that name the cause

| You see | Cause | What helps |
| --- | --- | --- |
| `Your tnctl login has expired. Run: tnctl login` (exit 6, `-o json` code `session_expired`) | The platform refused the stored refresh token (revoked, user disabled, idle for more than the offline idle timeout, login service reset). | `tnctl login`. `tnctl login --check` tests the stored login. |
| `not logged in or token expired: run tnctl login` (exit 6) | No token, or the platform rejected it (HTTP 401). | `tnctl login`. |
| `not allowed for this account or teamspace: <reason>` (exit 6) | Your account is fine but may not do this (HTTP 403), for example a viewer asking for a device login (`need the developer role`). | **Logging in again does not help.** Ask a teamspace admin for the role the message names. |
| `the platform refused the request: not logged in, the token was rejected, or your account may not do this here` (exit 6) | An older gateway answers 401 and 403 alike with a redirect to the login page, so `tnctl` cannot tell which one it was. | `tnctl login` first; if that does not help, ask a teamspace owner. |
| `this platform does not support tnctl <version> yet` (exit 2) | The platform has no fleet API (production and airgapped installs on the classic portal). | Use `tnctl v0.0.9-beta` there (see [Installation](../installation.md#older-versions)) or ask your platform admin to update. |
| `too many requests` (HTTP 429, exit 9) | Device logins are limited to 30 calls per minute and user. | Wait the `Retry-After` time. |
| `device <d> is disabled...` (exit 5, `-o json` code `device_disabled`) | A teamspace admin disabled the device: its MQTT key and sessions are withdrawn and Tunneling is off, so it cannot be reached. Its apps keep running. | A teamspace admin enables it with `tnctl device enable <d>`. |
| `Waiting for the person's OK on approval apr_…` (exit 10, `-o json` code `approval_pending`) | Inside a TeknoirBot, a risky write (a delete, a disable, turning something off, a dangerous host command) waits for the bot's creator's OK, which they give in the bot's chat. | The bot runs `tnctl approval wait apr_…` to keep waiting, then the write runs. A write from an unattended run is not waited for: it runs when the person approves it. |
| `The person said no to approval apr_…` / `Approval apr_… expired before anyone answered` (exit 11, `-o json` code `approval_declined`) | The bot's creator refused the held write, or nobody answered before it expired. | Ask the person in the bot's chat; running the write again asks again. |

Every request carries `User-Agent: tnctl/<version> (<os>/<arch>)`, so the platform's logs show which `tnctl`
made a call.

## Tunnels

`ssh`, `port-forward` and `socks-proxy` reach a device through its tunnel, chosen automatically: WireGuard
when the device has an active WireGuard tunnel, otherwise the legacy SSH tunnel (deprecated; the
fallback goes away after production has moved to WireGuard). The `Tunnel` column of `tnctl devices` shows
`wireguard`, `legacy`, `off`, or the WireGuard state (for example `enrolling`) while it is being set up.

## Global flags

Every command accepts these persistent flags:

| Flag | Shorthand | Description |
| --- | --- | --- |
| `--domain` | `-d` | Teknoir domain (default `teknoir.cloud`). |
| `--namespace` | `-n` | Target namespace. |
| `--device` | | Target device ID. |
| `--config` | | Path to config file (default `~/.tnctl.yaml`). |
| `--debug` | | Enable verbose debug output (on stderr). |
| `--output` | `-o` | Output format of the commands that support it: table, json or yaml (default table); other commands ignore it. council role export prints YAML only; chat, chat threads, council role list, council roster list, routine list, routine runs and mqtt stream\|sample take --json instead. Data goes to stdout, progress to stderr. |

## Interactive selection

Many commands accept an optional positional argument (e.g. a device or namespace name). **If you omit
it**, `tnctl` launches an interactive fuzzy-finder so you can pick from live results — start typing to
filter, press <kbd>Enter</kbd> to select.

!!! tip
    Combine interactive selection with the saved context for the fastest workflow:

    ```bash
    tnctl ns        # pick a namespace
    tnctl ssh       # pick a device and connect
    ```
