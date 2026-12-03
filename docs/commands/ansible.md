# ansible

Run Ansible against the devices of a namespace, with `tnctl` as the dynamic inventory. Login and domain/namespace
selection are the same as for every other `tnctl` command, and devices are reached over WireGuard where it is
active, else through the legacy SSH tunnel (deprecated).

```bash
tnctl ansible [args...]            # runs: ansible -i <inventory> args...
tnctl ansible-playbook [args...]   # runs: ansible-playbook -i <inventory> args...
tnctl ansible-inventory --list     # the inventory itself (Ansible dynamic-inventory protocol)
tnctl ansible-inventory --host <device>
```

tnctl replaces the Teknoir Ansible inventory plugin (`inventory.py` and `install.sh` in
[teknoir/ansible](https://github.com/teknoir/ansible)), which is deprecated. The playbooks in that repo run through
`tnctl ansible-playbook`. On a platform with the fleet API the old `inventory.py` no longer finds device logins in
the catalog and stops with an error; use tnctl.

`ansible` / `ansible-playbook` must be installed and in `PATH`. With `ansible-core` alone, also install the
collections the Teknoir playbooks use: `ansible-galaxy collection install ansible.posix community.general`. All arguments are passed through untouched; only
tnctl's own `-d`, `-n`, `--config` and `--debug` are accepted in front of them.

```bash
tnctl -d teknoir.cloud -n teknoir-demo ansible all -m ping
tnctl ansible-playbook site.yml --limit device_group_test
tnctl ansible teknoir_demo -b -m command -a 'uptime'
```

## Inventory

Hosts are the devices of the active domain and namespace (`-d`/`-n`, or the saved context). Groups:

- the namespace, with `-` and `.` replaced by `_` (`teknoir-demo` is `teknoir_demo`);
- every label as `<label>_<value>`, with `-` and `.` replaced by `_` (`device-group=test` is `device_group_test`).

A device needs a login name and a private key on the platform. `tnctl` reads the logins of the reachable devices
from the platform in one call (at most 200 devices per call), which the platform allows only for the developer
role with permission to open terminals; a viewer gets the platform's `403` and nothing else. The password is optional; it only sets
`ansible_become_pass` / `ansible_sudo_pass` (always with `ansible_become_user=root`, `ansible_become_flags=-E`).
A device without login data, or without a usable transport (see below), is left out of the inventory and its groups,
with one line on stderr per device (`tnctl: device "x" is not reachable (...)`), so a run only targets devices it can
reach.

`ansible_teknoir_login_user` holds the platform user, also when you log in as someone else with
`-e ansible_user=...`.

## Become (sudo)

`-b` runs tasks as root through sudo. The device bootstrap gives the platform user passwordless sudo when the platform
holds no password for it (key-only login, the default); otherwise the inventory supplies the device password from the
platform. A device bootstrapped before passwordless sudo existed needs one re-bootstrap (see `playbooks/rebootstrap-device.yml`
in teknoir/ansible) or `-e ansible_user=<another sudoer>` until then.

## synchronize (rsync)

`ansible.posix.synchronize` runs its own `ssh` for rsync. Pass `use_ssh_args: true` so it uses the inventory's transport
(the WireGuard `ProxyCommand` or the legacy tunnel), and `verify_host: true` so it keeps the host key check: without it the
module puts `StrictHostKeyChecking=no` in front of the inventory's options, and ssh uses the first value.

```bash
tnctl ansible <device> -b -m synchronize -a "src=/var/log/syslog dest=./ mode=pull use_ssh_args=yes verify_host=yes"
```

Private keys are written to `<user cache dir>/tnctl/ansible/<domain>/<namespace>/<device>.pem` (directories `0700`,
files `0600`) and rewritten when the key on the platform changes.

## Transports

`TNCTL_ANSIBLE_TRANSPORT` selects the transport:

| Value | Behaviour |
| --- | --- |
| `auto` (default) | WireGuard when the device's tunnel is WireGuard-enabled and its WireGuard status is `active` (annotation `ztna.teknoir.org/wireguard` is `enabled`); otherwise the legacy SSH tunnel when it is open. The same rule as `tnctl ssh`. |
| `wireguard` | WireGuard only; other devices get no host variables. |
| `tunnel` | The legacy SSH tunnel only (`ncat --ssl` through `deadend-<namespace>.<domain>:2222`). **Deprecated:** it goes away after production has moved to WireGuard. |

The chosen transport is in the host variable `ansible_teknoir_transport`.

With WireGuard, `ansible_ssh_args` carries a `ProxyCommand` that runs [`tnctl wg-proxy`](wg.md) (the same one as
`tnctl ssh` over WireGuard), a per-device known_hosts file filled from the host key the hub vouches for, and
`StrictHostKeyChecking=yes`. SSH connection sharing (`ControlPersist=120s`) keeps one WireGuard session per host for a
play. The hub URL is `https://wg.<domain>`; override it with `TNCTL_WG_HUB`, and the TURN server with
`TNCTL_WG_TURN_SERVER`.

| Variable | Description |
| --- | --- |
| `TNCTL_ANSIBLE_TRANSPORT` | `auto`, `wireguard` or `tunnel`. |
| `TNCTL_WG_HUB` | WireGuard hub URL (default `https://wg.<domain>`). |
| `TNCTL_WG_TURN_SERVER` | TURN `host:port` override. |
| `TNCTL_NAMESPACE` | Namespace, as for other commands. |

## In a TeknoirBot (bot mode)

At Act as me with device access, `tnctl ansible` / `tnctl ansible-playbook` run against the devices of the bot's
namespace with the platform's logins, one device check for the whole run:

1. `--list-hosts` runs first, with a listing inventory of the namespace's device names and no login.
2. One device check covers every selected device. `ansible-playbook` also sends the main playbook's path and
   sha256; the playbook is copied to a hidden `0600` file next to the original and the copy is what runs, so the
   approved sha is the bytes ansible reads (when the directory cannot be written, the original is re-hashed right
   before the start and a changed one is refused with exit 2). A run becomes root when its argv has `-b`,
   `--become`, `--become-user` or `-K`, or when the playbook sets `become: yes`/`true`.
3. The platform hands out each device's login for the grant, and `tnctl` writes the inventory, every device's public
   key and a signing agent in a `0700` temporary directory. The private key never reaches the bot's computer.
4. The run is capped at 10m, and `tnctl` ends each host's shared connection (`ssh -O exit`) when it is done.

A bot's run is limited to **16 devices** and **16 forks**: each host's shared ssh connection holds one hub client
session, and the hub admits 20 per bot. A run over more devices is refused with exit 2 after the listing and before
the device check (`a TeknoirBot runs ansible on at most 16 devices at a time: split the run with --limit`), and so is
`--forks` above 16.

The argv may not replace the connection, the user, the key, the inventory or the playbook directory the platform
gives it. These are refused with exit 2, in every spelling (`-i x`, `-ix`, `--inventory=x`, `--inventory-file x`,
and so on): `-i`/`--inventory`/`--inventory-file`, `-c`/`--connection`, `-u`/`--user`,
`--private-key`/`--key-file`, `--ssh-common-args`, `--ssh-extra-args`, `--scp-extra-args`, `--sftp-extra-args`,
`--become-method`, `-M`/`--module-path`, `--playbook-dir`,
`--connection-password-file`/`--conn-pass-file`, and `-k`/`--ask-pass`.

**Full option names only.** ansible's own parser accepts any unique prefix of a long option (`--priv` is
`--private-key`, `--extra` is `--extra-vars`), so a bot's argv must spell every long option in full and use only
options tnctl knows: `--priv=/k`, `--extra=ansible_user=root`, `--e x` and an unknown `--foo` are all refused with
exit 2 (`use the full option name: --foo is not one tnctl knows`). Short flags likewise: only ansible's own are
accepted, and `-e=VALUE` (and `-ve=VALUE`) is read as argparse reads it, with one leading `=` dropped.

A bot's `-e`/`--extra-vars` is read strictly, because ansible's own reading has escapes and quoting that are easy to
spell differently. Only these forms are accepted (`use -e key=value, -e '{...}' or -e @file` names them in every
refusal):

- `key=value` words separated by spaces, each key a plain name (`^[A-Za-z][A-Za-z0-9_]*$`), quotes allowed around a
  value (`msg='hello world'`). A value may not contain a backslash, a line break or a tab, and may not start with
  whitespace (`ansible\x5fconnection=local` and ` {c: x}` are refused, since ansible would decode or strip them).
- Inline JSON/YAML: the value's **first byte** must be `{` (no leading whitespace; ansible decides on it), and it
  must be a map. A value starting `[` is refused: a top-level list is never a var map. A value with a backslash
  anywhere is refused, and so is a top-level key starting `ansible_` in any case.
- `@file`: the file must be a map with no top-level `ansible_` key (any case). tnctl copies the file's bytes into
  the run's directory (`ev-<n>.yml`, `0600`) and runs that copy, so a change to the original after the check cannot
  reach the run.
- No YAML tags, anchors or merge keys, inline or in an `@file` (`use -e key=value, -e '{...}' or -e @file without
  YAML tags, anchors or merge keys`). ansible's loader acts on a tag or a merge key even when tnctl's map read does
  not: `{!!merge x: {ansible_become: true}}`, `{!!merge : {a: 1}}`, `{? !!merge x : {a: 1}}`, `{<<: {a: 1}}`,
  `{"<<": {a: 1}}`, `{a: !!str 1}` and `{a: !unsafe x}` are refused, as are an anchor and its alias
  (`{a: &x 1, b: *x}`). JSON has none of these, so ordinary JSON passes.

**tnctl's pins win over files and vars.** After the argv tnctl appends its own `-e @<run dir>/pin.json` as the last
arguments of both the listing and the run, so it beats every inventory variable, every `host_vars/`/`group_vars/`
file next to the playbook or the inventory, and every play var. The pin sets **every variable of every
connection/ssh option, aliases included** (the union of ansible-core 2.18.20 and 2.21.5), plus the sudo become
options' executable and flags, because ansible keeps the last name of an option's `vars:` list that is defined,
whatever its precedence: pinning `ansible_user` alone would leave `ansible_ssh_user` free, and
`ansible_private_key_file` would leave `ansible_ssh_private_key_file`, `ansible_ssh_pass`,
`ansible_sftp_executable` and the rest free. The only vars it leaves alone are `inventory_hostname` (the magic name
ansible always defines, first in the host option's list), `ansible_become_user` (the user the person asked to
become; root detection already covers it) and `ansible_sudo_chdir` (only the remote working directory). So
`ansible_host`/`ansible_ssh_host` (and `delegated_vars['ansible_host']`), `ansible_user`/`ansible_ssh_user` and
`ansible_ssh_args` all come from a tnctl-owned `tnctl_hosts` map in the same file; every other variable
(`ansible_port`/`ansible_ssh_port` 22, `ansible_ssh_executable`/`ansible_sftp_executable`/`ansible_scp_executable`,
all `*_extra_args` and `*_common_args`, every password, private-key, pkcs11 and passphrase variable, the pipelining,
timeout, retry, transfer-method and verbosity variables) is pinned to a safe fixed or empty value, and the become
method set to `ansible_become_method: sudo` with `ansible_become_exe`/`ansible_sudo_exe` `sudo` and
`ansible_become_flags`/`ansible_sudo_flags` `-H -S -n`. A root grant's `ansible_become_pass`, `ansible_become_password`
and `ansible_sudo_pass` are the only values that carry a secret; they are removed from both the inventory and the
pin as soon as the tool exits. A `--` is refused: everything after it is positional, and tnctl's `-e` would be too.

ansible's configuration is pinned for the run: tnctl drops every inherited `ANSIBLE_*` variable except
`ANSIBLE_HOME`, `ANSIBLE_LOCAL_TEMP`, `ANSIBLE_HOST_KEY_CHECKING`, `ANSIBLE_RETRY_FILES_ENABLED`,
`ANSIBLE_FORCE_COLOR` and `ANSIBLE_NOCOLOR`, and points `ANSIBLE_CONFIG` at a `0600` file in the run's temporary
directory whose only section is `[defaults]`. Neither `./ansible.cfg` nor `~/.ansible.cfg` is read. The bot's own
computer (`tb-*`) is never in the listing inventory. The tool runs in a process group of its own: a signal to tnctl,
and the 10m cap, reach the whole group, which gets 5s to end before it is killed (`SIGKILL` for the cap).

Exit codes: 3 when no device matches (`no device matches`) or a selected device has no usable login; a wg-proxy
refusal of any host is printed and answers with its own code; `ansible` exiting 8 is exit 1 with
`ansible exited 8 (a host was unreachable or failed)`, and its 6, 9, 10 and 11 are exit 1 too
(`the command itself exited N`), since those are tnctl's own codes. Any other status is passed through, and a run
that ends a risky play (as root, or a playbook with `become: yes`) waits for the person's OK first, like every change.

The device's `ansible_ssh_args` carry the run's signing agent (`IdentityAgent`), the device's public key
(`IdentityFile`, `IdentitiesOnly`), connection sharing for the run (`ControlMaster=auto`, `ControlPersist=30`,
`ControlPath`), and a `tnctl wg-proxy` `ProxyCommand` with the grant in its environment. `ansible_become_pass` is
present only for a root grant.

## Using the inventory without `tnctl ansible`

`tnctl ansible` writes a small executable shim at `<cache>/tnctl/ansible/<domain>/<namespace>/inventory`:

```sh
#!/bin/sh
exec '/usr/local/bin/tnctl' -d teknoir.cloud -n teknoir-demo ansible-inventory "$@"
```

Point plain Ansible at it, for example in `ansible.cfg`:

```ini
[defaults]
inventory = ~/.cache/tnctl/ansible/teknoir.cloud/teknoir-demo/inventory
```

or write your own shim with the domain and namespace you want. Because the inventory calls `tnctl`, an expired login
is refreshed (or reported) there; run `tnctl login` first if needed.
