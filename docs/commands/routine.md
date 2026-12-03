# `tnctl routine`

A routine is a question a TeknoirBot's council answers on a schedule: a prompt, when it runs (a cron
in a time zone, when a problem opens on a robot the bot can see, or only when you run it), and the
council that answers. Each run happens in a chat of its own and is checked by the council's reviewer;
a routine stops at its expiry unless it is renewed.
A routine runs read-only unless it is set to **Can make changes** (`--may-change` at create, or
`mayChange: true` in the YAML `apply` reads): it then runs at the bot's level, and its risky changes
wait for the owner's OK in Notices. Only a bot at Act as me may run one. The web UI documents
routines in its Council routines page (`council-routines`).

`tnctl routine` is a person's group: a TeknoirBot cannot run any of its subcommands, and every one
needs `--bot <bot>`, because tnctl has no default bot. Inside a TeknoirBot each command is refused
before any request, exit 6, with
`"tnctl routine list" is not available to a TeknoirBot: only a person reads and changes a bot's routines.`
(the command's path, without its arguments); its `--help` still prints.

The commands are `list`, `get`, `create`, `apply`, `export`, `run`, `pause`, `resume`, `renew`,
`takeover`, `delete`, `pause-all`, `runs` and `notices`; a person's AI agent reads a bot's routines
with the `council_routines` tool of `tnctl mcp --council` ([`mcp`](mcp.md#the-council-tools---council)).

## Synopsis

```bash
tnctl routine list --bot <bot> [--json]
tnctl routine get <name> --bot <bot> [-o json|yaml]
tnctl routine create <name> --bot <bot> [--template <name>] [--prompt "…" | --prompt-file <file|->]
                            [--cron "0 6 * * 1-5" | --manual | --on-problem [--kinds <a,b>]
                            [--min-severity warning|critical] [--robot <name>]... [--open-for DUR]
                            [--quiet DUR]] [--tz <zone>] [--roster <name>] [--members <a,b>]
                            [--max-tokens <n>] [--no-notify] [--expires-in <days>]
                            [--may-change] [--dry-run]
tnctl routine apply -f <file|->
tnctl routine export <name> --bot <bot> [--version <n>]
tnctl routine run <name> --bot <bot> [--problem <id>] [--wait] [--timeout DUR]
tnctl routine pause <name> --bot <bot>
tnctl routine resume <name> --bot <bot>
tnctl routine renew <name> --bot <bot> [--days <n>]
tnctl routine takeover <name> --bot <bot>
tnctl routine delete <name> --bot <bot> [--yes]
tnctl routine pause-all --bot <bot> --yes
tnctl routine runs <name> --bot <bot> [--limit <n>] [--json]
tnctl routine notices --bot <bot> [--unread]
```

## `routine list`

List a bot's routines: each one's `NAME`, `STATE` (`active`, `paused` with the reason in brackets, or
`expired`), `SCHEDULE`, `NEXT` and `LAST` run, `TOKENS` (the last run and the average of the last ten),
`OWNER`, `CHANGES` (whether the routine may make changes: `yes`, `read-only` when the setting is on
but cannot act now, or `-` for no) and `ATTENTION` (unread notices, or a pause only a person can
lift). A line on stderr sums up the bot's routines: how many are active, the next run, the routine
tokens spent today and the runs of the last hour.

```bash
tnctl routine list --bot scout
```

stdout:

```text
NAME           STATE   SCHEDULE        NEXT                  LAST  TOKENS  OWNER  CHANGES  ATTENTION
fleet-digest   active  Weekdays 06:00  2030-01-01 10:00 UTC  -     -/-     anna   -        ●●
```

`--json` prints the routines as the platform sent them, as JSON, and no line on stderr: the summary
is in the answer's `summary` field, and each routine's unread count in its `unread`. The global `-o`
is ignored here: `--json` is this command's machine-readable form.

## `routine get`

Show one routine: its state and owner, the schedule with the next 5 runs and the daylight-saving
note, the council and any pinned members, whether it may make changes, the budget, the tokens spent,
the expiry, the version, its template, and the prompt when you may drive the bot. `may change: yes`
with `runs read-only: <reason>` says the setting is on but the bot is no longer at Act as me (or its
council is older), so its runs make no changes. A problem routine also shows `Watches:` (its kinds,
the least severity, its robots, how long a problem stays open first and the least time between two
runs) and, when the platform sent it, `Watching:` (whether it is watching now, and when it last
checked). `-o json` prints the routine as the platform answered it, and `-o yaml` its export file, as
[`routine export`](#routine-export) prints it.

```bash
tnctl routine get fleet-digest --bot scout
```

## `routine create`

Create a routine: what it asks the council (`--prompt`, or `--prompt-file` for a file or `-` for
stdin), when it runs (`--cron "0 6 * * 1-5"` in `--tz`, `--on-problem` when a problem opens, or
`--manual` for only when you run it), and the council it asks (`--roster`, and `--members` to pin
members). tnctl asks the platform to draft it, prints the draft (its name, schedule, the next runs,
the daylight-saving note, the cost estimate and the warnings), and saves it unless `--dry-run`.

`--template <name>` starts from a premade routine: the template brings the prompt, the council and the
schedule, and a flag you give overrides it. **Without `--cron`, `--manual` or `--on-problem`,
`--template` keeps the template's schedule**, in the time zone `--tz` gives (or this computer's): a
template that runs weekdays at 06:00 runs weekdays at 06:00, a manual template stays manual, and a
problem template keeps watching the problems it watches. Exactly one of `--cron`, `--manual` and
`--on-problem` may be given, and a routine that neither brings nor is given a schedule is refused.

`--on-problem` makes the routine run when a problem (an alert in the fleet's bell) opens on a robot
the bot can see, and stays open: `--kinds` picks the kinds that start a run (comma separated; the
availability ones by default), `--min-severity warning` (the default) or `critical` the least
severity, `--robot` (repeatable, up to 20) the robots it watches (every robot the bot can see by
default), `--open-for` how long a problem must stay open first (2m to 240m, 10m by default, whole
minutes), and `--quiet` the least time between two of its problem runs (15m to 24h, 30m by default,
whole minutes). A problem routine only reads: `--may-change` and `--tz` are refused with it, and the
platform answers `problem_read_only` when it is set in the file `apply` reads. The platform may have
problem triggers off (`problem_triggers_off`), and a bot may have at most three problem routines.

```bash
tnctl routine create fleet-digest --bot scout --prompt "Summarize yesterday's fleet faults" --cron "0 6 * * 1-5" --tz Europe/Stockholm
```

`--max-tokens` sets the routine's soft cap for one run (60000 to 400000; the platform's 250000 by
default), `--expires-in` stops it after 1 to 90 days (30 by default, 90 for `--on-problem`; `renew`
extends it),
`--no-notify` turns its notices off, and `--dry-run` prints the draft and writes nothing. A routine's
council needs a reviewer, and routines never run the Coder. A field the platform refuses is printed as
`path: message`, one per line, with exit 5.

`--may-change` sets the routine's **Can make changes**: it runs at the bot's level, makes the changes
its prompt asks for, and a risky one waits for the owner's OK in Notices. The draft prints
`may change: yes`, and the setting goes in with the save (the platform's draft route does not take
it). Only a bot at Act as me may run such a routine: otherwise the save is refused with
`needs_creator` and the platform's sentence, exit 5. A routine without the flag never makes changes.

To turn it on or off for an existing routine, export it, change `mayChange` in the file and apply it
back: `tnctl routine export <name> --bot <bot>`, then `tnctl routine apply -f`. The hub writes
`mayChange: true` only when it is on, and a file without the field is a routine that does not.

## `routine apply`

Apply a routine file, the same command as `tnctl council apply` (and `tnctl council role apply`): the
platform checks every document and applies all of them or none.

```bash
tnctl routine apply -f morning.yaml
```

## `routine export`

Print one routine as the council YAML file it was made from: its spec and its status, as the platform
exports it. `--version` exports an older version; the current one is exported without it. A routine
that may make changes carries `mayChange: true` in its spec; one that does not carries no such field.
Edit the file and write it back with `tnctl routine apply -f`.

```bash
tnctl routine export fleet-digest --bot scout > fleet-digest.yaml
```

## `routine run`

Start a run of a routine now, and print its id and its turn. The hub only queues the run (it is
`pending` with no turn yet) and a later tick dispatches it, once the bot is online. With `--wait`
tnctl first waits for the run to start, printing `run <id> (turn <turn>)` when it does; `--timeout`
bounds that wait (11m by default). Then it follows the turn as `tnctl chat` does, prints the answer,
and exits 0 when the run succeeded and 1 when it failed, was skipped or was cancelled. A run that ends
before it gets a turn exits 1 with its state and reason.

```bash
tnctl routine run fleet-digest --bot scout --wait
```

`--problem <id>` tries a problem routine with a problem that is open now: the run carries that
problem as if it had just opened. The platform refuses one that is not open, or that the routine does
not watch (`That problem is not open, or this routine does not watch it.`, exit 5).

The platform refuses a run that is too soon after the last one, while another run of the routine is
open, while the routine is paused, or when the bot's run limits are used up: exit 5, with the hub's
words. A run refused because it is too soon or because another is open also names the next start or
the open run.

## `routine pause`, `resume`, `renew`, `takeover`

`pause` stops a routine's schedule (a run in progress goes on); `resume` starts it again; `renew`
extends its expiry by `--days` days (1 to 90; the platform's default without it) and makes an expired
routine active again; `takeover` makes you its owner, sending the version tnctl read, so a routine
someone changed meanwhile is refused (exit 8) instead of taken over unseen. Only the routine's owner,
the bot's creator or a teamspace admin may change it.

```bash
tnctl routine pause fleet-digest --bot scout
tnctl routine resume fleet-digest --bot scout
tnctl routine renew fleet-digest --bot scout --days 30
tnctl routine takeover fleet-digest --bot scout
```

## `routine delete` and `routine pause-all`

`delete` deletes one routine; its chat stays, as an ordinary chat, and deleting cancels its running
work. `pause-all` is the kill switch: it pauses every active routine of the bot and cancels the runs
that are queued or in progress. `delete` asks on a terminal and needs `--yes` without one;
`pause-all` always needs `--yes`, even on a terminal, because it cancels running work.

```bash
tnctl routine delete fleet-digest --bot scout
tnctl routine pause-all --bot scout --yes
```

To keep a routine, `tnctl routine export <name> --bot <bot> > <name>.yaml` makes a copy before it
goes, and `tnctl routine apply -f <name>.yaml` makes it again.

## `routine runs`

List a routine's runs, newest first: `WHEN`, `TRIGGER` (`cron`, `catchup`, `manual`, `retry` or
`problem`), `PROBLEMS` (how many problems started a problem run; 0 for the others), `STATE`, the
`REASON` it was skipped or how it ended, `TOKENS`, `DURATION` and `TURN`. A run that succeeded at its
soft cap or its deadline is marked partial.

```bash
tnctl routine runs fleet-digest --bot scout --limit 10
```

`--limit` takes 1 to 50 runs (20 by default). `--json` prints the page as the platform sent it, with
`next`, the cursor for the older page, and no line on stderr. The global `-o` is ignored here too.

## `routine notices`

Show the notices the bot's routines wrote for you, newest first: a run that failed, the routine tokens
for the day being used, a routine about to expire. `--unread` shows only the unread ones. An admin
also sees the teamspace's own notices.

```bash
tnctl routine notices --bot scout --unread
```

## Who may

| What | Who |
| --- | --- |
| `list`, `get`, `runs`, `notices` | Any device role (viewer, developer or admin), and the bot in your organisation units. `get` shows the prompt only to someone who may drive the bot. |
| `create`, `apply`, `export`, `run`, `renew`, `takeover`, `delete` | Whoever may drive the bot, and the routine's owner, the bot's creator or a teamspace admin. |
| `pause`, `pause-all` | The routine's owner, the bot's creator or a teamspace admin, without the drive check. |

Changing someone else's routine is refused with `not_owner` and the platform's sentence naming who
may. Someone who may see the bot but not drive it gets `council_edit_not_allowed` or
`chat_not_allowed`.

Inside a TeknoirBot every `tnctl routine …` is refused before any request, exit 6. A mistyped
subcommand, a missing or extra argument, an unknown flag or a flag value of the wrong type is a usage
error first (exit 2); other wrong flags, such as `list` without `--bot`, get the exit-6 refusal
([Bot mode](../bot-mode.md)).

## Exit codes

| Exit | Meaning |
| --- | --- |
| 0 | Done. |
| 1 | `run --wait`: the run ended other than succeeded (failed, skipped or cancelled); its state and reason are printed. |
| 2 | Wrong arguments: a missing `--bot`, a name that is not a routine's name, more than one of `--cron`, `--manual` and `--on-problem`, the problem flags (`--kinds`, `--min-severity`, `--robot`, `--open-for`, `--quiet`) without `--on-problem`, `--tz` or `--may-change` with `--on-problem`, `--prompt` with `--prompt-file`, a missing schedule or prompt, a `--tz` that is not a zone, an out-of-range `--days`, `--expires-in` or `--max-tokens`, `pause-all` without `--yes`, or `delete` without `--yes` and without a terminal. |
| 3 | No bot of that name, no such routine, or a bot outside your organisation units; `routines_off`: the hub's routines are turned off; `problem_triggers_off`: the hub's problem triggers are turned off. |
| 4 | `run --wait`: the run did not start within `--timeout` (11m by default), or the chat stream ended before the run did; the run goes on, and `tnctl routine runs` reads how it ended. |
| 5 | The platform refused the change: `too_soon`, `limit`, `routine_paused`, `run_open`, `run_starting`, `not_owner`, `routine_invalid`, `needs_creator` (`--may-change` on a bot below Act as me), `problem_read_only` (a problem routine that would make changes) or `problem_closed` (a `run --problem` that is not open or not watched), with the hub's own words. |
| 6 | Not allowed: not logged in or a dead login; `council_edit_not_allowed`, `chat_not_allowed` or `not_admin`; and, inside a TeknoirBot, every `tnctl routine …`. |
| 8 | `takeover`: someone changed the routine meanwhile; run it again. |

## See also

- [`council`](council.md) - the council that runs on a bot's computer.
- [`council roster`](council-roster.md) - the councils a routine may ask.
- [`mcp`](mcp.md#the-council-tools---council) - `council_routines`, how an agent reads a bot's routines.
- [`chat`](chat.md) - chat with a bot's council, and read a routine's runs in its chat.
