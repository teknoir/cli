# `tnctl approval`

A TeknoirBot's **risky writes** wait for its creator's OK. Deleting a robot, disabling a device,
turning a resource off: the platform does not refuse them and does not run them, it holds them and
asks the person in the bot's chat. The bot is told so: the write answers with the approval's id and
exit code **10**, and the bot runs `tnctl approval wait <id>` to wait for the answer.

`tnctl approval` is a **bot's own** group: outside bot mode it is a usage error (exit 2),

```text
Error: only a TeknoirBot waits for approvals; people answer them in the bot's chat
```

A person answers the approval in the bot's chat, or on the bot's page; `tnctl` has no command for
it. Inside a TeknoirBot every approval request carries the bot's key.

## Synopsis

```bash
tnctl approval get <id> [-o json|yaml]
tnctl approval wait <id> [--timeout 100s]
```

## The approval

An approval is one held write. Its states are `pending` (waiting for a person), `approved` (the
person said yes; the platform runs it), `executing`, `done` (it ran; the result is stored),
`failed` (it ran and was refused), `denied` (the person said no) and `expired` (nobody answered in
time). `live` says whether it is linked to an open chat turn: a live approval expires with the turn
plus two minutes; one from a routine waits 24 hours.

## `approval get`

Show one approval: its id, state, the summary the platform rendered from the stored request, who
decided it, and the stored result (the HTTP status of a platform write, or the exit code of a host
command). `-o json` prints the platform's view; `-o yaml` the same as YAML.

```bash
tnctl approval get apr_01JABCDEF
```

stdout:

```text
ID         apr_01JABCDEF
STATE      pending
SUMMARY    Delete robot scout
DECIDED BY -
RESULT     -
```

## `approval wait`

Poll the approval every 2s until it is decided or the wait is over, then print the write's result.
The wait is **100s** by default, counted from the start of the `tnctl` process (not from the wait),
so the whole command stays inside the caller's own time limit. `$TNCTL_APPROVAL_WAIT` sets it (a Go
duration such as `3m`; `0` means do not wait) and `--timeout` overrides both. The most is **20m**.

```bash
tnctl approval wait apr_01JABCDEF
tnctl approval wait apr_01JABCDEF --timeout 10m
```

When the person approves it, the platform runs the stored write **itself**, as the bot, with all of
the bot's own limits, and `approval wait` prints the response it got, as the write's own command
would have:

```text
{
  "deleted": true
}
```

and on stderr `Approved by a@b.c; done.` A write that ran but was refused (the resource left your
unit meanwhile, a validation failed) prints the platform's answer and exits with **that status's**
code, as the write itself would have.

## Exit codes

| Exit | Meaning |
| --- | --- |
| 0 | `get`: the approval was read. `wait`: the write ran, and its result is printed. |
| 1 | `wait`: the stored write failed, with no code of its own (an error, or a 5xx). |
| 2 | Wrong arguments: no approval id, or a negative `--timeout`. Outside bot mode, every request is this. |
| 3 | No such approval (or not this bot's); also a stored write that answered 404. |
| 5 | The stored write was refused by validation (400, 422). |
| 6 | The platform refused the stored write (401, 403). |
| 8 | The stored write conflicted (409). |
| 9 | Too many requests (429). |
| 10 | Waiting for a person's OK, still `pending`, or — for a host approval — already `approved` (run the same `tnctl host run` again) (`-o json` code `approval_pending`). |
| 11 | The person said no (now, or to the same write a moment ago: a 429 `ApprovalDeclinedRecently`), or the approval expired (`-o json` code `approval_declined`). |

A failed write exits with the code of its stored status: 3, 5, 6, 8, 9, or 1. It is never the
"re-create the bot" advice: the approval was the bot's, and the platform ran it and said why not.

When the approval is a **host** command (`kind: host`), `wait` prints the command's output and
exits with the command's exit code, as `tnctl host run` does; a command's own 6, 8, 9, 10 or 11
becomes 1 with `the command itself exited N` on stderr. The hub stores a host command's exit code
as the result's `status` and its output as its `body`, and `approval get` shows "exit N" for it.
A host command is run by the bot's **computer**, not the hub: an approval the person gave is final
for `wait`, which then exits **10** at once,

```text
Error: Approved: run the same "tnctl host run" again now; it runs once.
```

because the command runs when it is asked again — `tnctl approval wait` never starts it.

The same two codes come out of any other bot command whose write the platform holds: exit 10 with
the id and how to keep waiting, exit 11 when the person refused it.

```text
Error: Waiting for the person's OK on approval apr_01JABCDEF: Delete robot scout. Run "tnctl approval wait apr_01JABCDEF" to keep waiting; do not run the command again.
```

After a **no**, the platform refuses the same write for ten minutes. That refusal is a 429 with the
error name `ApprovalDeclinedRecently`, and tnctl reports it as exit **11** (a plain 429 stays exit
9), with the advice to ask the person first:

```text
Error: The person said no to this a moment ago; ask them before you try again.
```

A write from an **unattended** run (a routine) is not linked to a chat turn (`live` is false): the
bot does not wait for it, it says so and stops, exit 10:

```text
Error: Asked for the person's OK on approval apr_01JABCDEF: Delete robot scout. It runs when they approve it; nothing to do now.
```

## See also

- [`host`](host.md) - `tnctl host run`, the same approval protocol for commands on the bot's computer.
- [`chat`](chat.md) - the chat where the person approves.
- [Bot mode](../bot-mode.md).
