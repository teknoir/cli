# `tnctl host`

`tnctl host run` runs **one shell command as root on the TeknoirBot's own computer** (its VM), not on
a robot. A bot acts inside a council turn, and a dangerous command waits for the person's OK: the
platform checks every command, live, before anything runs.

`tnctl host` is a **bot's own** group: outside bot mode it is a usage error (exit 2),

```text
Error: only a TeknoirBot runs commands on its own computer: a person has a shell there
```

A bot may run it only **inside a council turn**, where the daemon set `TEKNOIRBOT_TURN` and
`TEKNOIRBOT_CLAIM`. Without them it is a usage error:

```text
Error: tnctl host run works only inside a council turn
```

When the bot has no host root (its creator is not a teamspace admin, or its access is below Act as
me) the agent says so, exit 6. When the bot's computer has no host agent yet, exit 1:

```text
Error: this bot's computer has no host agent yet
```

## Synopsis

```bash
tnctl host run [--timeout 2m] [--cwd /root] -- <command…>
```

The command is the words after `--`, joined with single spaces: one word is the command as given.

```bash
tnctl host run -- systemctl status k3s
tnctl host run --timeout 5m --cwd /work -- make build
```

## What it does

The command goes to the bot's **host agent**, a server in a privileged pod on the bot's computer
(`hostPID`, one command at a time). The agent holds no key: it forwards the bot's key to the platform
and asks whether the command may run. The platform checks that the turn is this bot's and open, that
the claim matches, that the bot acts at Act as me, that its creator is a teamspace admin now, and
classifies the command:

- **allowed**: it runs. Safe commands run at once.
- **confirm**: the agent asks the person. tnctl exits **10** with the approval:

  ```text
  Error: Waiting for the person's OK (approval apr_01JABCDEF): reboot. Run the same "tnctl host run" again to keep waiting.
  ```

  Running the same `tnctl host run` again asks again; the platform answers with the same approval
  until the person decides, and then runs the command once they approve it.
- **declined** (the person said no, or it expired): exit **11**.
- **refused**: the platform's reason (no host access, not an admin, the turn is closed, an
  unattended run, a forbidden path), exit **6**.

The command runs with `nsenter` in a shell, `bash -lc`, working in `--cwd` (absolute, `/root` by
default), with a minimal environment (`PATH`, `HOME=/root`, `LANG=C.UTF-8`, `TERM=dumb`). `--timeout`
bounds it (1s to 10m, 2m by default): it gets SIGTERM, then SIGKILL after 5s, and the exit code is
124. stdout and stderr come back combined; the last 64 KiB are kept, and a note says when more came.

## Output and exit codes

stdout is the command's own output. Its **exit code is tnctl's**, except for its own **10 and 11**,
which become **1** with `the command itself exited 10` on stderr: 10 and 11 always mean the approval
states, never the command's.

| Exit | Meaning |
| --- | --- |
| 0 | The command ran and exited 0. |
| *n* | The command ran and exited n (except 10 and 11, which become 1). |
| 1 | The command exited 10 or 11 (see stderr); or the bot's computer has no host agent yet. |
| 2 | Wrong arguments, or outside bot mode, or outside a council turn. |
| 6 | The platform refused the command: not at Act as me, the creator is not an admin, the turn is closed, an unattended run, a forbidden path, or a bad request the agent refused. |
| 10 | Waiting for a person's OK: run the same `tnctl host run` again to keep waiting. |
| 11 | The person said no, or the approval expired. |

## The host agent

`tnctl council host-agent --listen :8790` is the server itself (hidden; it is not a person's
command). It reads `$TEKNOIRBOT_API`, holds no key, and device-controller renders it as the
`teknoir-host-agent` Deployment in the bot's guest cluster. It serves `POST /v1/run` (the daemon's
calls) and `GET /healthz`, and its log has one line per request: the turn, the member, the decision,
the exit, the duration, and the command's SHA-256 and first 200 characters, never its output.

## A seatbelt, not a wall

The platform's classifier catches mistakes, not a hostile model: a command can be obfuscated. The
hard limits are the admin gate, the reset that follows a lower level (a computer that had root is
reset when its bot drops below Act as me, because root can leave a way back in), the VM boundary and
the audit.

## See also

- [`approval`](approval.md) - the approval protocol a risky write waits on.
- [Bot mode](../bot-mode.md).
