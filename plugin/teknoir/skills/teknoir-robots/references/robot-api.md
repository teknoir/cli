# Robot API shapes

The exact bodies and answers for `tnctl api`, the robot detail and the type and fleet objects. Read
this when you build a request or parse an answer; the commands in the skill cover the common cases.

## Create a robot

`tnctl robot add` fills `name`, `type`, `labels`, `device` and `orgUnit`. The other two fields exist on
the route but have no flag: send them with `tnctl api POST <teamspace>/robots --data '…'`, or PATCH
them after the create.

| Field | Type | Rule |
|---|---|---|
| `name` | string, required | DNS label, 1–63. A robot of that name must not exist, and the name may not start `tb-`. |
| `type` | string, required | A robot type in the same teamspace. |
| `labels` | map, optional | Kubernetes label syntax; reserved keys (`teknoir.org/`, `kubernetes.io/`, `k8s.io/` and their subdomains, `hardware`, `teknoir`) are refused (400), including `fleet.teknoir.org/use-case`, `release.teknoir.org/channel` and `capability.teknoir.org/*`. |
| `device` | string, optional | An existing device to adopt. Default: a new device named like the robot. |
| `nodes` | list, optional | `[{role, nodeName}]`. Default: every non-optional role of the type, each named `<robot>-<role>`. |
| `serverAddress` | string, optional | Host name or IPv4, no scheme and no port. |
| `orgUnit` | string, optional | The unit's **id**: `^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`. |

```json
{
  "name": "amr-02",
  "type": "amr",
  "labels": {"site": "karlstad"},
  "device": "amr-01",
  "nodes": [{"role": "main", "nodeName": "amr-02-main"}],
  "serverAddress": "192.168.1.20",
  "orgUnit": "AbC123"
}
```

The answer is the robot detail, HTTP 201. Without `device`, the phase is `WaitingForDevice` with
`Device N does not exist yet. The platform creates it within a minute.`; with an adopted `device`, it
is that device's phase.

## The robot answer

`tnctl robot <robot> -o json` prints the platform's detail unchanged. `tnctl robots -o json` prints a
list of summaries: the same fields without `spec`, `configuration`, `bootstrap` and `release`.

| Field | Meaning |
|---|---|
| `name`, `namespace` | The robot and its teamspace. |
| `type`, `typeDisplayName` | Its type. |
| `labels` | Its own labels, copied onto the device. |
| `device` | The device that backs it (default: the robot's name). |
| `phase`, `phaseMessage` | `WaitingForDevice`, `Registered`, `Online`, `Degraded` or `Offline`, and a sentence for a person. |
| `nodes[]` | `{role, nodeName, joined, ready, k3s, hardware, optional}` per computer. |
| `layers[]` | `{layer, source, applications}`: which layer contributes which application. |
| `deviations` | How many resources differ from the robot's type: a higher layer (fleet, robot, local or a per-robot override) changes or replaces a type resource, a type resource is missing, or a resource is turned off. |
| `overrides`, `oldestOverrideAt` | The per-robot overrides on its device (resources turned off are not counted), and when the oldest was made. |
| `fleets[]` | The fleets that match it. |
| `org` | `{unit, path[{id,name}]}` when it is placed in a unit. |
| `disabled` | `{state: disabling\|disabled\|enabling, at, by, reason, sessionsClosed, message, error}` when it is in the disable cycle. |
| `deviceOwner` | Another robot, when this robot runs on that robot's device. |
| `spec` | `{type, device, nodes, serverAddress, applications}`: the robot's settings. A PATCH takes `nodes`, `serverAddress` and `applications` as top-level fields (not under `spec`); `type` and `device` cannot be changed, and a PATCH ignores them without an error. |
| `configuration` | The configuration view the `teknoir-config` skill reads. |
| `bootstrap` | `{device, prepare[], steps[], blockers[]}` — the secret-free onboarding plan. `prepare` names the teamspace with -n (tnctl v0.2.0-rc.2 or later). |
| `release` | `{channel: stable\|early, unknown?, ahead, stable?, early?, arrived, locked?: {reason, message}, onlyStable?}`: release channel state (`ahead` when any application has `channels.early` differing from `revision`; `stable`/`early` when ahead entries agree; `arrived` once the device reports the picked revisions and has no uncertain publish; `onlyStable: true` when disabled or sharing a computer, so returning to stable is still allowed). |

```json
{
  "name": "amr-02",
  "namespace": "<teamspace>",
  "type": "amr",
  "device": "amr-02",
  "phase": "Registered",
  "phaseMessage": "Device amr-02 has not connected yet. Bootstrap the first computer to bring it online.",
  "labels": {"site": "karlstad"},
  "nodes": [{"role": "main", "nodeName": "amr-02-main", "joined": false, "ready": false, "k3s": "server"}],
  "bootstrap": {
    "device": "amr-02",
    "prepare": ["tnctl bootstrap amr-02 -n <teamspace> --skip-upload --robot amr-02 --role main"],
    "steps": [{"role": "main", "nodeName": "amr-02-main", "k3s": "server", "commands": ["sudo bash bootstrap_server_amr-02.sh"], "note": "Run this first and wait until the node is Ready."}],
    "blockers": []
  }
}
```

`blockers` entries a person must fix first: a missing type, a device that does not exist yet (reload in
a minute), two roles using one node name, or a missing `serverAddress` when the type has agent roles.

## Change a robot

`PATCH <teamspace>/robots/<robot>` takes any of `labels`, `nodes`, `serverAddress` and `applications`,
and at least one of them.

| Field | Effect |
|---|---|
| `labels` | **Replaces** the robot's non-reserved label set: a non-reserved key you leave out is removed; reserved keys (including `fleet.teknoir.org/use-case` and `release.teknoir.org/channel`) are refused (400) if sent and kept when left out. |
| `nodes` | Replaces the role-to-computer bindings. |
| `serverAddress` | Sets or (`""`) clears the server's LAN address. |
| `applications` | **Replaces** the robot's own configuration layer. Each entry is `{repo_url, revision?, path, node_role?, channels?}`; `ref` and `originalRevision` from GET are accepted and ignored, while any other unknown field is refused (400). |

```json
{"serverAddress": "192.168.1.20"}
```

For `labels`, `nodes` or `applications`, send the full set: read `.labels`, `.spec.nodes` and
`.spec.applications` from `tnctl robot <robot> -o json`, merge your change in, then send it.

The answer is the updated robot detail. A 409 means someone changed the robot first: re-read and apply
your change again.

## Use cases

### List use cases

`GET <teamspace>/assignments/use-case` lists every use case and which visible robots run it, cannot
take it, or are locked.

| Field | Meaning |
|---|---|
| `locked[]` | `{reason, message, robots[]}`: robots whose use case cannot be changed (`Set in GitOps`, `Shares a computer`, `Disabled`). |
| `useCases[]` | `{value, name, description?, needs[], fleets[], robots[], refused[]}`. |
| `useCases[].needs[]` | Capability names required by the use case (`capability.teknoir.org/<name>: "true"` in its fleet selector). |
| `useCases[].robots[]` | Visible robots that currently have this use case. |
| `useCases[].refused[]` | `{reason, message, robots[]}`: visible robots that cannot take it, with short and full reason. |

```json
{
  "locked": [
    {"reason": "Set in GitOps", "message": "What this robot does is set in GitOps, so it cannot be changed here. Change it in git, or ask a platform admin to unlock it.", "robots": ["mobile-01"]}
  ],
  "useCases": [
    {
      "value": "kitti",
      "name": "KITTI rosbag replay",
      "needs": ["ros"],
      "fleets": ["use-kitti"],
      "robots": ["vision-station-01"],
      "refused": [{"reason": "Needs ROS", "message": "This robot cannot do KITTI rosbag replay: it needs ROS, which the robot type Vision Station Jetson does not have.", "robots": ["vision-station-02"]}]
    }
  ]
}
```

### Set or clear a robot's use case

`PUT <teamspace>/robots/<robot>/assignment/use-case` sets or clears `fleet.teknoir.org/use-case` on
one robot. Both fields are required; unknown fields are refused (400).

| Field | Type | Rule |
|---|---|---|
| `value` | string or `null`, required | Target use-case value, or `null` to clear. Empty string `""` is refused (400). |
| `expected` | string or `null`, required | The use-case value you last saw on the robot, or `null` if none was set. |

```json
{
  "value": "kitti",
  "expected": "humanoid"
}
```

Answers: `200` (exit 0) with the updated robot detail — or if the robot already has `value`, `200`
with nothing written; `400` (exit 5) missing/invalid fields, no such use case, or missing capability;
`403` (exit 6) view-only, bot at Read only, or set in GitOps without `fleet.teknoir.org/use-case` in
`teknoir.org/user-labels`; `404` (exit 3) unknown robot; `409` (exit 8) changed since you read it,
disabled, shares a computer, or type capabilities still updating; `428` (exit 10, bot mode) held for
a person's OK (`tnctl approval wait <id>`).

## Release channel

The robot's release channel state is in `.release` on `GET <teamspace>/robots/<robot>`.
(`GET <teamspace>/assignments/channel` answers 400: read the robot instead.)

### Preview a channel switch

`GET <teamspace>/robots/<robot>/channel-preview?to=early|stable` compares the robot's effective
configuration on its current channel against `to` (ignoring `teknoir.org/config-*` and
`teknoir.org/gitops-*` annotations). Any other `to` is `400`; an unknown or out-of-scope robot is `404`.

| Field | Meaning |
|---|---|
| `to` | Target channel (`early` or `stable`). |
| `added[]`, `removed[]`, `changed[]` | Effective item names that would be added, removed, or changed (`name (namespace)` when a name appears in two namespaces). |
| `tried[]` | Items under an application override (`tnctl config try`) that do not follow the channel switch. |
| `problem` | `{side: from\|to, message}` when an application on either side could not be read from git; all four lists are then empty. |

```json
{
  "to": "early",
  "added": [],
  "removed": [],
  "changed": ["nvidia-exporter"],
  "tried": []
}
```

### Switch a robot's release channel

`PUT <teamspace>/robots/<robot>/assignment/channel` sets or clears `release.teknoir.org/channel` on
one robot. Both fields are required; unknown fields are refused (400).

| Field | Type | Rule |
|---|---|---|
| `value` | `"early"` or `null`, required | `"early"` to switch to early, or `null` for stable (removes the label). Any other value (including `"stable"` or `""`) is refused (400). |
| `expected` | string or `null`, required | The value you last saw on the robot (`"early"`, `null` for stable, or an unknown label value to clear it; `""` and `"stable"` count as `null`). |

```json
{
  "value": "early",
  "expected": null
}
```

Answers: `200` (exit 0) with the updated robot detail — or if the robot already has `value`, `200`
with nothing written; `400` (exit 5) missing/unknown/invalid fields; `403` (exit 6) view-only, bot at
Read only, or set in GitOps without `release.teknoir.org/channel` in `teknoir.org/user-labels` (the
only refusal that also blocks `value: null`); `404` (exit 3) unknown robot; `409` (exit 8) changed
since you read it, or for `"early"`: `There is no early version to try right now.` (`ahead` is false),
disabled, or shares a computer; `428` (exit 10, bot mode) held for a person's OK
(`tnctl approval wait <id>`).

## A robot type

`POST <teamspace>/types` to create, `PUT <teamspace>/types/<type>` to replace (the body's `name` must
equal the path).

| Field | Rule |
|---|---|
| `name` | DNS label. Cannot be changed by a PUT. |
| `displayName` | Up to 100 characters. |
| `description` | Up to 500 characters. |
| `nodes[]` | At least 1, at most 20. Each `{role, k3s, hardware?, labels?, taints?, description?, optional?}`. |
| `nodes[].role` | DNS label, unique in the type. |
| `nodes[].k3s` | `server` or `agent`. Exactly one role is the server. |
| `nodes[].hardware` | A board label such as `raspberry-pi` or `generic-x86_64`; decides the device's board for robots created from this type. |
| `nodes[].labels` | At most 32; `kubernetes.io/`, `k8s.io/` and the platform's own keys are refused. |
| `nodes[].taints[]` | `{key, value?, effect}` with effect `NoSchedule`, `PreferNoSchedule` or `NoExecute`. A blocking taint on the server role is refused. |
| `nodes[].optional` | A role that a robot of this type need not have a computer for. |
| `applications[]` | At most 50. Each `{repo_url, revision?, path, node_role?, channels?}` (`channels`: `{early: "<ref>"}`, non-blank, at most 255 chars, no spaces); `node_role` must be a role of this type. `ref` and `originalRevision` from GET are accepted and ignored on PUT; any other unknown field is refused (400). |
| `capabilities[]` | At most 20 words of lower-case letters, digits and dashes. The platform writes each onto the robot's device as `capability.teknoir.org/<name>: "true"`. |

```json
{
  "name": "amr",
  "displayName": "AMR",
  "description": "An autonomous mobile robot",
  "nodes": [
    {"role": "main", "k3s": "server", "hardware": "generic-x86_64"},
    {"role": "vision", "k3s": "agent", "optional": true}
  ],
  "applications": [
    {"repo_url": "https://github.com/teknoir/teknoir-demo-gitops", "revision": "main", "path": "common/notebook.yaml"}
  ],
  "capabilities": ["camera"]
}
```

The answer adds the counts: `robots`, `robotsWithOverrides` (robots with per-robot overrides on
their device), `robotsDeviating` (robots whose configuration differs from the type), and the robots
that use the type.

## A fleet

`POST <teamspace>/fleets` to create, `PUT <teamspace>/fleets/<fleet>` to replace.

| Field | Rule |
|---|---|
| `name` | DNS label. Cannot be changed by a PUT. |
| `displayName`, `description` | Up to 100 and 500 characters. |
| `selector` | At least one `matchLabels` or `matchExpressions` entry. An empty selector, or one naming `release.teknoir.org/channel`, is refused (400). |
| `selector.matchExpressions[]` | `{key, operator, values}`; operators `In`, `NotIn`, `Exists`, `DoesNotExist`. |
| `priority` | A whole number; higher wins over lower, ties are decided by name. Defaults to 200 for a use-case fleet and 0 for other fleets. |
| `applications[]` | As for a type, at most 50 (each `{repo_url, revision?, path, node_role?, channels?}`). |

```json
{
  "name": "karlstad",
  "displayName": "Karlstad store",
  "selector": {"matchLabels": {"site": "karlstad"}},
  "priority": 10,
  "applications": [
    {"repo_url": "https://github.com/teknoir/teknoir-demo-gitops", "revision": "main", "path": "common/devstudio.yaml"}
  ]
}
```

The answer adds `matchedRobots[]` and `matchedDevices[]`: the devices the selector matches that back no
robot.

## Errors

With `-o json`, an error is one object on stderr: `{"error":{"code":"<name>","message":"…"}}`. The code
names and their exit codes are in the entry skill: `not_found` 3, `rejected` 5, `auth` 6, `conflict` 8,
`rate_limited` 9.
