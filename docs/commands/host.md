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
Error: Root on this bot's computer is not ready yet: it arrives with the next update of the bot's computer.
```

## Synopsis

```bash
tnctl host run [--timeout 2m] [--cwd /root] -- <command…>
```

The words after `--` are one shell command. One word is sent as it is, so a pipe, a redirect or `&&`
inside it works; several words are each shell-quoted before they are joined with spaces, so a path
with a space stays one word. For pipes, redirects or `&&` pass one quoted string:

```bash
tnctl host run -- systemctl status k3s
tnctl host run -- rm -rf "/tmp/my dir"
tnctl host run -- 'apt-get update && apt-get install -y jq'
tnctl host run --timeout 5m --cwd /root -- make build
```

## What it does

The command goes to the bot's **host agent**, a server in a privileged pod on the bot's computer
(`hostPID`, one command at a time). The agent holds no key: it forwards the bot's key to the platform
and asks whether the command may run. The platform checks that the turn is this bot's and open, that
the claim matches, that the bot acts at Act as me, that its creator is a teamspace admin now, and
classifies the command:

- **allowed**: it runs. Safe commands run at once.
- **confirm**: the agent asks the person. As long as the answer is still waiting, `tnctl host run`
  asks again with the same request — the platform dedupes it and answers with the same approval —
  until the person decides, or `$TNCTL_APPROVAL_WAIT` runs out (**100s** by default, counted from
  the start of this `tnctl`; `0` asks once, and the most is **20m**). Only then does it exit **10**
  with the approval:

  ```text
  Error: Waiting for the person's OK (approval apr_01JABCDEF): reboot. Run the same "tnctl host run" again to keep waiting.
  ```

  So the command waits as long as a held platform write does. Running the same `tnctl host run`
  again continues the wait; once the person approves it, that run executes the command **once** (the
  approval is used up), and the agent reports the result to the platform.
- **declined** (the person said no, or it expired): exit **11**, and also when the person said no to
  the same command a moment ago.
- **refused**: the platform's reason (no host access, not an admin, the turn is closed, an
  unattended run, a forbidden path), exit **6**.

The command runs under `nsenter` in the host's namespaces, with `bash -lc`, working in `--cwd` (an
absolute path in the host's own file system, `/root` by default), with a minimal environment (`PATH`,
`HOME=/root`, `LANG=C.UTF-8`, `TERM=dumb`). Where the host has `systemd-run`, the command runs in a
transient scope so it leaves the agent pod's cgroup (and its memory limit). `--timeout` bounds it
(1s to 10m, 2m by default): it gets SIGTERM, then SIGKILL after 5s, and the exit code is 124. stdout
and stderr come back combined; the last 64 KiB are kept, and a note says when more came. If the
caller goes away while the command runs, the command is stopped and its result is still recorded for
the approval (exit 124, `stopped: the caller went away`).

## Output and exit codes

stdout is the command's own output. Its **exit code is tnctl's**, except for its own **6, 8, 9, 10
and 11**, which become **1** with `the command itself exited N` on stderr: those codes always mean
tnctl's own refusals and approval states, never the command's.

| Exit | Meaning |
| --- | --- |
| 0 | The command ran and exited 0. |
| *n* | The command ran and exited n (except 6, 8, 9, 10 and 11, which become 1). |
| 1 | The command exited 6, 8, 9, 10 or 11 (see stderr); root on this bot's computer is not ready yet; the platform could not be reached, or answered an error the agent calls `hub_unreachable`, `hub_error` or `exec_failed` (an error body from the platform replaces the agent's own text). |
| 2 | Wrong arguments, or outside bot mode, or outside a council turn, or a request the agent refused as `bad_request`. |
| 6 | The platform refused the command: the bot's key was refused, it is not at Act as me, the creator is not an admin, the turn is closed, an unattended run, or a forbidden path. |
| 8 | Another command is running (`busy`), or this approval is already running (`already_running`). |
| 9 | Too many approvals of this bot are waiting for an answer (`too_many_approvals`). |
| 10 | Waiting for a person's OK, after `$TNCTL_APPROVAL_WAIT` ran out: run the same `tnctl host run` again to keep waiting. |
| 11 | The person said no (now, or to the same command a moment ago), or the approval expired. |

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
