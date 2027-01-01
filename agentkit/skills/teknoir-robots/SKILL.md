---
name: teknoir-robots
description: Read, create and change Teknoir robots, their types and fleets, and hand a person the exact steps to put a real computer online. Use it when a task mentions a robot, a robot type, a fleet, a device that backs a robot, node roles, a robot that is waiting or offline, adding a robot, adopting a device, or bootstrapping a computer. Not for changing what runs on a robot (teknoir-config) or for a robot that is broken (teknoir-debug).
license: Apache-2.0
metadata:
  teknoir-kit-version: "0.6.0"
---

# Robots, types and fleets

A robot is the unit a person manages; a fleet and a type are configuration. This skill covers reading
them, creating and changing them, and the hand-off to a person for the steps only a person can do.

Paths in this skill are relative to this skill's directory.

## The model

| Thing | What it is |
|---|---|
| **Robot** | One managed machine: a k3s cluster of one server and its agent nodes. It has a type, node roles, labels, a placement and its own configuration layer. |
| **Device** | The cloud identity behind the robot: keys, MQTT login, tunnel. A robot always has exactly one; a device without a robot exists too (a plain "Add Device"). |
| **Robot type** | The base for every robot of its kind: the node roles (exactly one is the k3s server), capabilities, and the applications every such robot starts with. |
| **Fleet** | A `DeviceApplicationSet`: a label selector, a priority and applications. It is a configuration layer, not a group of hardware. Fleets without `fleet.teknoir.org/use-case` apply by themselves to every robot they match. |
| **Use case** | What a robot does, such as `kitti` (KITTI rosbag replay): a fleet selecting on `fleet.teknoir.org/use-case`, usually with capabilities the type must have (`capability.teknoir.org/<name>: "true"`). A robot has at most one. |
| **Release channel** | Whether a robot runs `stable` or tries the next commit on `early`, stored in `release.teknoir.org/channel` (`early`, or absent for `stable`). Application entries may carry `channels: {early: <ref>}` beside `revision`. |
| **Node role** | A named set of k3s node labels and taints on the type; each computer of the robot runs one role. |

Configuration layers, lowest first: platform, type, fleet, robot, local, override. Changing those is
the `teknoir-config` skill.

A robot's own labels (including its use case and release channel) are copied onto its device, and the platform writes the
robot type's capabilities onto the device as `capability.teknoir.org/<name>: "true"`, so fleets match
on both. Nobody sets capability labels on a robot.

## Naming rules

A robot, device, type and fleet name is a **DNS label**: 1–63 characters of lower-case letters,
digits and `-`, starting and ending with a letter or digit.

| Refused | What happens |
|---|---|
| Anything else | Exit 2 from `tnctl` before anything is sent: `robot name "X" is not a DNS label: …`. Through the API: 400 `The robot name "X" is not valid. …`. |
| A name starting `tb-` | 400: those names are kept for the computers of TeknoirBots. Pick another name, or another device. |
| A virtual device name over 58 characters | Refused by admission: a virtual device's name has less room than a label. |
| `add`, `disable`, `enable`, `remove` as a robot name | The subcommand wins. Read it with `tnctl robot -- <name>`. |

Robot label keys under `teknoir.org/`, `kubernetes.io/` and `k8s.io/` (including subdomains such as
`capability.teknoir.org/`, `fleet.teknoir.org/` and `release.teknoir.org/`), and the bare keys `hardware`
and `teknoir`, are reserved. Passing one (including `release.teknoir.org/channel`) to `tnctl robot add
--label` or `PATCH <teamspace>/robots/<robot>` is refused (400, exit 5): `labels: the label key "K" is
reserved for the platform. Use another key.` Passing `fleet.teknoir.org/use-case` answers 400 (exit 5):
`The label "fleet.teknoir.org/use-case" is set with PUT robots/<name>/assignment/use-case.` Reserved keys
omitted from a `PATCH` are kept untouched.

## Listing and reading

```bash
tnctl robots                                  # NAME TYPE PHASE NODES OVERRIDES FLEETS
tnctl robots site=karlstad -o json            # a label filter; AND over several labels
tnctl robot <robot>                           # one robot: type, phase, computers, layers
tnctl robot <robot> -o json                   # the platform's answer, including the bootstrap plan
```

`tnctl robots` shows `Disabled`, `Disabling`, `Enabling`, `Not fully disabled` or `Enabling failed` in
the phase column when the robot is in the disable cycle. An empty teamspace exits 0: with `-o json`
it prints `[]`; the table prints `no robots in teamspace <teamspace>` on stderr.

There is no tnctl subcommand for types, fleets or use cases: use `tnctl api GET`.

```bash
tnctl api GET <teamspace>/types                 # name, display name, roles, capabilities, applications, robot count
tnctl api GET <teamspace>/fleets                # selector, priority, applications, matchedRobots
tnctl api GET <teamspace>/assignments/use-case  # use cases: needs, robots, refused (with reasons), locked
```

Read [references/robot-api.md](references/robot-api.md) when you need the exact body of a create, a
type or a fleet, or the fields of a robot detail.

## Creating a robot

```bash
tnctl robot add <robot> --type <type> [--device <device>] [--unit <unitId>] [--label key=value]...
```

| Flag | Meaning |
|---|---|
| `--type` | Required. The type the robot is created from. List them with `tnctl api GET <teamspace>/types`. |
| `--device` | Adopt an existing device instead of creating one. It must exist, be visible to you, back no other robot, and not be a bot's computer. |
| `--unit` | The org unit's **id** (not its name): `.bot.unitId` from `tnctl whoami -o json` for a bot's own unit, otherwise `units[].id` from `tnctl api GET <teamspace>/org`. Without it, an adopted device that is already placed keeps its placement; otherwise a placed bot or a person limited to one unit gets that unit, a person who is not limited gets an unplaced robot, and a person limited to several units is refused (exit 5). |
| `--label` | A non-reserved label of the robot, `key=value`. Repeat for several. Reserved keys (including `release.teknoir.org/channel`) and `fleet.teknoir.org/use-case` are refused (exit 5). |
| `-o json` | Print the robot the platform answered instead of one line. |

A robot placed in an org unit is confined to it, and a person limited to units can create robots only
there.

**What the platform does next**, within about a minute:

1. Without `--device`, creates a Device named like the robot, with a board from the type's server role
   when that role names a known one, and otherwise `generic`; with `--device`, adopts that existing
   device.
2. Adds the robot's labels and applications to the device; an unlabelled device is adopted and keeps
   its applications by handing them to the robot.
3. Creates the robot's k3s join-token Secret and fills the device's key pair.
4. Reports the phase. For a new device the create answer is `WaitingForDevice` with `Device N does not
   exist yet. The platform creates it within a minute.`; an adopted device answers with its own phase
   (often `Registered` or `Online`).

A robot created through the API is never a virtual device. To put a robot on a VM, create the virtual
device first in the portal and adopt it with `--device`.

**A robot cannot take a TeknoirBot's computer as its device.** `tnctl robot add` is refused (exit 8,
or exit 5 for a `tb-` name); a robot whose device became a bot's computer later shows
`WaitingForDevice` with a conflict message.

`tnctl robot add` has no flags for node names or the server address. To set them, PATCH after the
create (see below).

## Changing a robot

```bash
tnctl api PATCH <teamspace>/robots/<robot> --data '{"serverAddress":"192.168.1.20"}'
```

For labels, nodes or applications, never send a partial body: use the read-merge-send example below.

The body takes `labels`, `nodes`, `serverAddress` and `applications`, and at least one of them
(`Nothing to change. Send at least one of labels, nodes, serverAddress or applications.`).

- `serverAddress` is the server computer's LAN address, which agent computers join. Send `""` to clear
  it.
- `nodes` is the list of `{role, nodeName}` bindings; every node name must be unique.
- `applications` is the robot's own configuration layer.

**`labels`, `nodes` and `applications` replace the whole set.** For `labels`, that means every
non-reserved label: omitting a non-reserved key deletes it, while reserved keys (including
`fleet.teknoir.org/use-case` and `release.teknoir.org/channel`) cannot be sent in a `PATCH` (exit 5) and
stay untouched when omitted.
Read first (`.labels`, `.spec.nodes`, `.spec.applications` of `tnctl robot <robot> -o json`), strip
reserved keys from `.labels`, merge, then send the full map or list:

```bash
# Add the label site=karlstad and keep every existing label (reserved keys stay untouched when omitted).
tnctl robot amr-02 -o json \
  | jq -c '{labels: (((.labels // {}) | with_entries(select(.key | test("^(hardware|teknoir)$|(^|\\.)(teknoir\\.org|kubernetes\\.io|k8s\\.io)/") | not))) + {"site": "karlstad"})}' \
  > patch.json
tnctl api PATCH <teamspace>/robots/amr-02 --data @patch.json
tnctl robot amr-02                            # check that every label is still there
```

A conflict (exit 8) means someone changed the robot first: re-read and apply your change again.

**The type cannot be changed.** A person removes the robot and creates it again with the new type. Tell
them the two commands; do not try to rewrite the type.

Applications may only name a repository the teamspace is allowed to use. When it is not: 403 `The
repository R is not available to this teamspace. Ask a platform administrator to allow it.`

## Use cases

A robot has at most one use case, stored in `fleet.teknoir.org/use-case`. On a GitOps-managed robot,
`teknoir.org/user-labels` must list `fleet.teknoir.org/use-case`, and its value is never kept in git.

**Ask a person first.** Switching a use case stops one demo (or set of apps) and starts another on a
real machine. Confirm with the person before you write; in bot mode the platform holds the `PUT` for
a person's OK too (exit 10).

**Read first, send `expected`, never retry a 409 blindly.** Read `GET <teamspace>/assignments/use-case`
(or the robot) to see the current value and whether the robot is `locked` or `refused`. Send both
`value` and `expected` (`null` for none). On exit 8 (409), always re-read first: someone else may
have switched the robot, or it may be disabled, share a computer, or still be updating after a type
change.

```bash
# 1. List use cases, what each needs, and which robots run, cannot take or lock them
tnctl api GET <teamspace>/assignments/use-case

# 2. Read vision-station-01's current use case (null if none)
tnctl robot vision-station-01 -o json | jq -r '.labels["fleet.teknoir.org/use-case"] // null'

# 3. Switch vision-station-01 from humanoid to kitti
tnctl api PUT <teamspace>/robots/vision-station-01/assignment/use-case \
  --data '{"value":"kitti","expected":"humanoid"}'

# 4. Clear the use case
tnctl api PUT <teamspace>/robots/vision-station-01/assignment/use-case \
  --data '{"value":null,"expected":"kitti"}'
```

| Status | Exit | Meaning |
|---|---|---|
| 200 | 0 | Switched, or already at `value` (nothing written). |
| 404 | 3 | Unknown robot, or outside your org units. |
| 400 | 5 | Missing/bad fields, no such use case, or robot cannot take it (names the missing capability). Do not retry. |
| 401/403 | 6 | Not logged in, view-only, bot at Read only, or set in GitOps without `fleet.teknoir.org/use-case` delegated. |
| 409 | 8 | Changed since you read it, disabled, shares a computer, or type capabilities still updating. Re-read first; never retry blindly. |
| 428 | 10 | Bot mode: held for a person's OK (`tnctl approval wait <id>`; exit 11 if declined or expired). |

## Release channel

A robot runs **stable** (no `release.teknoir.org/channel` label) or tries the next commit on **early**
(`release.teknoir.org/channel=early`). Any application entry may carry `channels: {early: <ref>}` beside
`revision`; on `early` the robot runs `channels.early` where set and keeps `revision` elsewhere. On a
GitOps-managed robot, `teknoir.org/user-labels` must list `release.teknoir.org/channel`, and its value is
never kept in git. People change it on the robot's page (Overview, Fleets, **Release channel**) or with
`PUT <teamspace>/robots/<robot>/assignment/channel` — never `PATCH … labels` or `tnctl robot add --label`.

**Rules for a round:** move **one robot at a time**; **ask a person first**, because apps on a real
machine restart (in bot mode the `PUT` also waits for a person's OK, exit 10); **never retry a 409
blindly** — re-read `.release` first. Promoting a version here means updating git so the `early` commit
becomes `stable` for every robot; `tnctl config promote` is something else — it prints the YAML of a
single robot's resource override to commit to git.

Read `.release` and the preview first, send `value` (`"early"` or `null` for stable) with `expected`,
then poll `.release.arrived` until `true` (an offline robot gets the version when it reconnects):

```bash
# 1. Read release state (channel, ahead, commits, arrived, locked) and preview the switch
tnctl robot vision-station-01 -o json | jq '.release'
tnctl api GET '<teamspace>/robots/vision-station-01/channel-preview?to=early'

# 2. Put vision-station-01 on early (expected is null when currently on stable)
tnctl api PUT <teamspace>/robots/vision-station-01/assignment/channel \
  --data '{"value":"early","expected":null}'

# 3. Wait until the robot reports the picked revisions (arrived: true)
tnctl robot vision-station-01 -o json | jq '.release | {channel, arrived}'

# 4. Put vision-station-01 back on stable
tnctl api PUT <teamspace>/robots/vision-station-01/assignment/channel \
  --data '{"value":null,"expected":"early"}'
```

| Status | Exit | Meaning |
|---|---|---|
| 200 | 0 | Switched, or already on `value` (nothing written). |
| 404 | 3 | Unknown robot, or outside your org units. |
| 400 | 5 | Missing, unknown or bad fields (`value` must be `"early"` or `null`). Do not retry. |
| 401/403 | 6 | Not logged in, view-only, bot at Read only, or set in GitOps without `release.teknoir.org/channel` delegated (the only refusal that also blocks `null`). |
| 409 | 8 | Changed since you read it; or for `"early"`: nothing ahead (`ahead: false`), disabled, or shares a computer. Re-read first; never retry blindly. |
| 428 | 10 | Bot mode: held for a person's OK (`tnctl approval wait <id>`; exit 11 if declined or expired). |

## Types and fleets

Create with `tnctl api POST` and change with `tnctl api PUT`. Both apply to the whole teamspace, so a
person limited to org units, and a TeknoirBot that is placed in one, are refused.

A **PUT replaces the whole object** (a field you leave out is cleared; an ordinary fleet's priority goes back to 0, while a use-case fleet keeps its stored priority or defaults to 200). Send each `applications` entry back whole (only dropping the read-only `ref` and `originalRevision` fields the server adds and ignores on PUT) so fields like `channels` are never lost: a type with `tnctl api GET <teamspace>/types/<type> | jq '{name,displayName,description,nodes,capabilities,applications:[(.applications // [])[] | del(.ref, .originalRevision)]}' > type.json`; a fleet has no single read, so `tnctl api GET <teamspace>/fleets | jq '.[] | select(.name=="<fleet>") | {name,displayName,description,selector,priority,applications:[(.applications // [])[] | del(.ref, .originalRevision)]}' > fleet.json`. Edit the file and send it with `tnctl api PUT <teamspace>/types/<type> --data @type.json` (or `…/fleets/<fleet> --data @fleet.json`). The `name` in the body, if present, must equal the name in the path; a type and a fleet cannot be renamed.

**Capabilities** belong to the robot type (`capabilities` on the type). The platform writes them onto
each robot's device as `capability.teknoir.org/<name>: "true"`; nobody sets them on a robot. A use-case
fleet selects on `fleet.teknoir.org/use-case` together with the `capability.teknoir.org/<name>: "true"`
labels it needs, so a use case's `needs` come from the robot types' capabilities, and any robot whose
type lacks one is refused with the reason.

What the platform checks:

| Object | Rules |
|---|---|
| Type | At least one node role and at most 20; role names unique; exactly one `k3s: server`; a blocking taint on the server role is refused; `applications` at most 50, each `node_role` a role of this type; `capabilities` at most 20 words of lower-case letters, digits and dashes. |
| Fleet | A selector with at least one `matchLabels` or `matchExpressions` (operators `In`, `NotIn`, `Exists`, `DoesNotExist`) — an empty selector or one on `release.teknoir.org/channel` is refused; `priority` a whole number, higher wins (defaults to 200 for a use-case fleet, 0 otherwise); `applications` at most 50. |

Deleting a type that robots use is refused: `N robot(s) use robot type "T" (a, b). Move or delete them
first.`

## Disable, enable, remove

These are a teamspace admin's commands, and a TeknoirBot may never run them.

```bash
tnctl robot disable <robot> --reason "…" --wait      # withdraw MQTT key, close sessions, Tunneling off
tnctl robot enable <robot> --wait                     # register the key again
tnctl robot remove <robot> --yes                      # remove the robot
tnctl device disable|enable <device>                  # the same for a device without a robot
tnctl device remove <device> --yes                    # only a device that backs no robot
```

- A disabled robot keeps running its apps but cannot reach the platform.
- `--reason` is optional: one line of at most 200 characters (exit 2 otherwise); `remove` without
  `--yes` prints what would go and exits 2, removing nothing.
- `tnctl device remove` works only for a device that backs no robot; remove the robot instead.
- `tnctl robot remove` deletes the robot **and its device**, with the device's overrides, local items,
  keys, MQTT access and tunnels. It cannot be undone. Only a device that belongs to another robot
  survives, and then the command says so before it runs.

When a person asks for one of these, print the exact command and let them run it.

## Physical onboarding and bootstrap

Putting a real computer online is human work. Your job is to produce the exact, secret-free steps and
hand them over.

What a person does, on a trusted workstation with their own login:

```bash
tnctl bootstrap <device> -n <teamspace> --skip-upload \
  [--robot <robot> --role <role> --agent-role <role> …]
```

That writes `bootstrap_server_<device>.sh`, `bootstrap_agent_<device>.sh` and
`bootstrap_docker_server_<device>.sh`, mode 0600, in the current directory. They embed the device
login, the k3s join token and, if asked, a registry credential: **they are secrets**. The person copies
each to its computer and runs it with `sudo`, the server script first, and waits until the node is
Ready before each agent script.

It fails until the device has its key pair; wait a few minutes after the create and try again.

**Do not run `tnctl bootstrap`**, and do not print the scripts. A bot is refused it outright; a person's
agent must not handle device credentials.

What you can do is read the plan the platform has already written for the robot — it contains no
secret:

```bash
tnctl robot <robot> -o json | jq -r '.bootstrap.prepare[], (.bootstrap.steps[] | .nodeName, .commands[], .note), (.bootstrap.blockers[])'
```

Give the person `prepare` (the commands to run on their workstation), `steps` (what to run on each
computer, in order) and `blockers` (what must be fixed first). Then poll:

```bash
tnctl robot <robot> -o json | jq -r '.phase, .phaseMessage'
```

`WaitingForDevice` → `Registered` (the device exists, nothing has connected) → `Online`. A `blockers`
entry about the server address means the robot needs `serverAddress` set (see Changing a robot).

## Virtual devices

A virtual device is a KubeVirt VM with its own k3s, created in the portal with **Devices → Add Device
→ Virtual** and a preset (Small, Medium) or custom resources. It is not creatable through the fleet
API, and a robot created with `tnctl robot add` is never virtual.

To put a robot on a VM: create the virtual device first, then `tnctl robot add <robot> --type <type>
--device <vm>`. Without `--unit`, a placed device keeps its placement.

A teamspace has an allowance (a number of devices, vCPU, memory and disk) and each device a maximum
size. When the VM is not admitted, the portal shows the reason on the device's page; a robot on it
typically stays `WaitingForDevice` or `Registered`, because the admission state is not part of the
robot answer. Hand that to a person: only a platform administrator changes the allowance.

## Lifecycle

### Phases

| Phase | Meaning | What you do |
|---|---|---|
| `WaitingForDevice` | The device does not exist yet, its keys are not filled, or it conflicts with another robot or a bot's computer. | Wait a minute after a create. If it stays, read `phaseMessage`. A robot's device cannot be changed: give a teamspace admin `tnctl robot remove <robot> --yes` and `tnctl robot add <robot> --type <type> --device <other>`. If the device is a TeknoirBot's computer, the remove is refused (exit 5); report that to the person instead. |
| `Registered` | The device has keys but has never reported. | A person runs the bootstrap. Hand over the plan. |
| `Online` | The device reported within the last 5 minutes, with no firing alert. | Nothing. |
| `Degraded` | Online, with firing alerts. | `teknoir-debug`. |
| `Offline` | Reported before, silent for 5 minutes or more. | Power and network on site: a person's job, not the platform's. |

The controller reconciles every 60 seconds, so a phase can lag a minute behind reality, and a robot
whose metrics cannot be read keeps its previous phase.

A disabled robot keeps one of these in `.phase`; check `.disabled` (`state`: `disabling`, `disabled`
or `enabling`, and `error`). Its `phaseMessage` says who disabled it, when and why,
`overview.robots.disabled` counts it outside the phases, and `tnctl robots` shows `Disabled`,
`Disabling`, `Enabling`, `Not fully disabled` or `Enabling failed` in PHASE.

### Conditions

| Condition | When |
|---|---|
| `TypeFound` | False when the robot's type does not exist: `Type X does not exist in this teamspace. Create it, or change the robot's type.` The robot still gets its device. |
| `DeviceReady` | True when the device has keys; False while they are being made, or on a conflict. |
| `DeviceConflict` | `OtherRobot` when the device belongs to another robot; `TeknoirBot` when it is a bot's computer. |

Conditions are not in the robot answer the API returns: read the phase and `phaseMessage` instead, and
`bootstrap.blockers` for a missing type.

### Refusals you will meet

| Answer | Exit | What it means |
|---|---|---|
| `A robot named "N" already exists. Pick another name.` | 8 | The name is taken. Do not retry; pick another. |
| `Device "D" already backs robot "R". Pick another device or robot name.` | 8 | Pick another device. |
| `A device named "N" already exists. Pick another robot name, or choose that device to adopt it.` | 8 | Use another name, or adopt it with `--device N`. |
| `Device "D" belongs to robot "R". Pick another device.` | 8 | Pick another device. |
| `Device "D" does not exist. Leave the device empty to create a new one.` | 5 | The device is not there or not visible to you. |
| `The robot type "T" does not exist in this teamspace. Create it first or pick another robot type.` | 5 | Create the type, or use another. |
| `X is the computer of TeknoirBot B and cannot back a robot.` | 8 | Pick another device. Do not retry. |
| `Robot names starting with tb- are kept for the computers of TeknoirBots…` / `Device tb-x has a name kept for the computers of TeknoirBots…` | 5 | Pick another name or device. |
| `This TeknoirBot may only read (Read only)…` | 6 | A bot at Read only cannot write. Ask the creator. |
| `This TeknoirBot acts as <email>, who may only view in teamspace <teamspace>…` | 6 | The bot is set to Act as me, but its creator may only view (`.bot.configuredAccess` `creator`, `.bot.access` `read`). Tell the person a teamspace admin can give the creator write access; the bot cannot change it. |
| `Choose the org unit for this robot: A, B.` | 5 | Pass `--unit <id>`. |
| `Your account is limited to org units but has none assigned…` | 5 | Ask a teamspace admin to assign a unit. |
| `You can only place robots in your own units (…) or below them.` | 6 | The unit is outside your scope. |

### `NotAdmitted`

`NotAdmitted` is not a robot phase. It is the state of a **virtual device** whose request the platform
refused, and of a TeknoirBot whose computer could not be admitted. A robot on such a device shows its
usual phase, so the reason is not in the robot answer at all.

When a robot on a VM never comes online, do not guess: tell the person to open the device (or the bot)
in the portal, where the admission reason is shown — no allowance, above the per-device maximum, the
allowance exceeded, virtual devices not enabled in this environment, or the VM runtime missing. Only a
platform administrator can change an allowance.

## Worked examples

**Create a robot of an existing type and hand over the bootstrap.**

```bash
tnctl whoami -o json                      # mode, teamspace, and for a bot its access
tnctl api GET <teamspace>/types           # the type's name and roles
tnctl robot add amr-02 --type amr --label site=karlstad
tnctl robot amr-02 -o json | jq -r '.phase, .phaseMessage'
```

`robot amr-02 created (device amr-02)`. Wait for `Registered`, then give the person the `bootstrap`
plan and poll until `Online`.

**Adopt an existing device.**

```bash
tnctl api GET <teamspace>/devices | jq -r '.[] | select((.robot // "") == "" and (.bot // "") == "") | .name'   # devices that back no robot and are no bot's computer
tnctl robot add vs-02 --type vision --device spare-01
```

The robot takes over the device's applications. A device that is already placed keeps its placement
unless you pass `--unit`, which moves it; an unplaced device is placed as described under `--unit`.

**Place a robot in an org unit.**

```bash
tnctl api GET <teamspace>/org             # units[]: pick the id, not the name
tnctl robot add amr-03 --type amr --unit <unitId>
```

A wrong id: `The org unit "x" does not exist in teamspace <teamspace>. Pick a unit from the org tree.`

## Bot mode

In bot mode the reads above work unchanged: `tnctl robots`, `tnctl robot <name>`, and
`tnctl api GET <teamspace>/types|fleets|org`. Branch on `.bot.access` from `tnctl whoami -o json`.

| Action | `read` | `creator` |
|---|---|---|
| List and read robots (including `.release`), types, fleets, use cases (`GET …/assignments/use-case`), channel previews (`GET …/robots/<robot>/channel-preview`), org | Yes | Yes |
| `tnctl robot add`, `PATCH <teamspace>/robots/<robot>` | No (exit 6) | Yes, inside the bot's unit |
| `PUT <teamspace>/robots/<robot>/assignment/use-case` | No (exit 6) | Held for a person's OK (exit 10, `tnctl approval wait <id>`) |
| `PUT <teamspace>/robots/<robot>/assignment/channel` | No (exit 6) | Held for a person's OK (exit 10, `tnctl approval wait <id>`) |
| Create or change a type or a fleet | No | Only if the bot is placed in no unit and its creator is not limited to units; a placed bot is always refused |
| `robot disable`, `enable`, `remove`, device lifecycle | Never | Never |

A bot never removes, disables or enables a robot or a device, and never resets anything. When the task
needs it, give the person the command (see Disable, enable, remove).

`inspect` needs Act as me; at Read only it is refused.
<!-- for: device -->
A write that waits on the robot may use `--wait=published`, `applied` or `ready`; `applied` and `ready`
read the robot over a device shell.
<!-- /for -->
<!-- for: none, read, nodevice -->
A write that waits on the robot must use `--wait=published`.
<!-- /for -->
<!-- for: person -->
A bot's write that waits on the robot must use `--wait=published`, or `applied` and `ready` at Act as me
with device access.
<!-- /for -->

The bot's own computer, its builder and its image importer are in
[../teknoir-platform/references/bot-vm.md](../teknoir-platform/references/bot-vm.md).
