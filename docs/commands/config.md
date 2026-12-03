# `tnctl config`

Read and override the configuration of a robot or device: chart values, chart version, container images
and the revision of an application. Built for fast testing on one robot, by people and by agents:
change a value, try an image, see whether it runs, put it back.

```bash
tnctl config get vision-station-01
tnctl config set vision-station-01 notebook --image :pr-123 --wait
tnctl config set vision-station-01 notebook replicas=2 log.level=debug --wait=applied
tnctl config diff vision-station-01
tnctl config reset vision-station-01 --all
```

## Layers and overrides

A robot's configuration is layered, lowest first: **platform < type < fleet < robot < local < override**.
HelmCharts with the same identity are merged (values deep-merged, higher layer wins per key, lists
replaced); other kinds are replaced by the higher layer. The **override** layer is the one you write with
`tnctl config`: it is stored on the robot's Device, always wins, and needs no git commit. `reset` puts the
robot back to what git says.

An override can change:

| What | How |
| --- | --- |
| Chart values (HelmChart) | `k.path=value`, `-f values.yaml`, `delete` |
| Chart version (HelmChart) | `--version` |
| Container images | `--image` (a workload's container, or the image keys of a chart) |
| Which revision of an application runs | `try` / `untry` |

Not overridable: the platform's own items (the WireGuard agent, reverse tunnel, keys). A resource that
comes from the robot type, a fleet or the robot's apps can be turned **off** on one robot (`config off`),
and on again (`config on`); a local item is removed with `config remove`.

`<target>` is a robot name or a device name; a device that backs a robot is the same as the robot.
`<resource>` is `Kind/namespace/name` (`HelmChart/default/notebook`), `Kind/name` or a unique name
(`notebook`). A name that matches several resources is refused (exit 2) with the candidates listed.

## Commands

| Command | Does |
| --- | --- |
| `config get <target> [<resource>]` | Effective configuration; one resource with provenance per value |
| `config set <target> <resource> [k.path=value...]` | Write an override |
| `config unset <target> <resource> [k.path...]` | Remove override keys; the git value returns |
| `config delete <target> <resource> k.path...` | Remove a value from the robot (writes `null`) |
| `config reset <target> [<resource> \| --all]` | Back to git |
| `config add <target> -f <file\|->` | Add a local resource (any supported Kubernetes kind) to a robot |
| `config edit <target> <resource>` | Edit a local item in `$EDITOR`, checked by the platform before it is saved |
| `config kinds` | The kinds `add` supports, the refused ones with reasons, and starter manifests |
| `config remove <target> <resource>` | Remove a local item (written straight to the robot, for example by Devstudio) |
| `config off <target> <resource>\|--app <path>` | Turn a resource (or a whole application) off on this robot; the robot deletes it, with the data it owns |
| `config on <target> <resource>\|--app <path>` | Turn an item that is off on this robot on again, a fresh install |
| `config try <target> <app-path> <revision>` | Run another branch, tag or commit of an application |
| `config untry <target> <app-path>` | Back to the application's own revision |
| `config diff <target> [<resource>]` | Git result against effective, as a unified diff |
| `config wait <target> [<resource>]` | Wait until published, applied or ready |
| `config links <target> <resource>` | GitHub links of the file and the chart |
| `config promote <target> <resource>` | The YAML to commit so the override becomes permanent |

All accept the [global flags](index.md#global-flags), including `-o json|yaml`.

### get

```bash
tnctl config get <target> [<resource>] [--layers] [--provenance] [--rendered] [--overrides] [--defaults] [--manifest]
```

Without a resource: one row per effective resource with the layer that wins, what it contains
(`chart@version` or images) and the state of its override (`off` for an item that is off on this robot).
`--layers` lists every layer's copy, `--overrides` only the overrides with who set them, why, and the state
the platform reports (`off`, or `invalid: <why>` when the controller refuses the off and the item stays).

With a resource: its merged values (HelmChart) or images, chart, git source and override.
`--provenance` shows one row per value with the layer it comes from, `--rendered` the item exactly as
published to the device, `--defaults` adds the chart's own defaults at the pinned version.
`--manifest` prints the stored YAML of a **local** item, ready to edit (`> item.yaml`, then `config add --replace`,
or use `config edit`). For an item that is not local (it comes from git or is managed by the platform) the
platform answers 409: tnctl prints its message and a hint how to make a local copy
(`config get ... --rendered > item.yaml`, then `config add`), and exits 8. Secret values show as `<hidden>`.

### set

```bash
tnctl config set <target> <resource> [k.path=value...] [--image [path|ctr=]X] [--version V]
                 [-f values.yaml] [--string] [--note TEXT] [--dry-run] [--wait[=LEVEL]] [--timeout 5m]
```

```bash
tnctl config set vision-station-01 HelmChart/default/notebook image.tag=pr-123 --wait
tnctl config set vision-station-01 notebook --image :pr-123 --note "try pr-123" --wait=applied
tnctl config set vision-station-01 notebook replicas=2 resources.limits.memory=2Gi --dry-run
tnctl config set vision-station-01 notebook 'tolerations=[{key: gpu, operator: Exists}]'
tnctl config set vision-station-01 notebook -f my-values.yaml
tnctl config set vision-station-01 Deployment/default/whoami --image traefik/whoami:v1.11.0
```

- `--image X`: `X` is `repo:tag`, `:tag` (only the tag), `repo` (keeps the tag) or `repo@sha256:...`.
  The platform finds the chart's image keys (and writes only what changed, the tag as a string) or sets
  the container's image. Prefix `path=` (a chart with several images, such as `defaults.image`) or
  `container=` (a workload with several containers) to pick one. Several `--image container=repo:tag` for
  one workload are allowed with full images; a HelmChart takes one `--image` per command.
- `-f values.yaml` replaces the value overrides of the resource with the file (`-` reads stdin). `k=v`
  pairs are applied on top of the file, which is edited in place: its comments, key order and the spelling
  of the scalars you did not touch (a plain `yes` stays `yes`) are sent as they are. The override's version
  and note are kept unless you set them. Cannot be combined with `--image`.
- `--note` says why; everyone who looks at the robot sees it.
- `--dry-run` shows the before/after diff of the effective resource and writes nothing.
- Values and `--version` apply to HelmCharts; a workload takes `--image`.

The override stays until you `unset` or `reset` it. Setting a value equal to git is accepted; the platform
reports the override as `redundant`.

### Value paths and values

A path is dot separated keys. A dot inside a key is escaped with a backslash, as in Helm:
`nodeSelector.teknoir\.org/node-role=vision`. A backslash is `\\`, an equals sign inside a key `\=`. The
first unescaped `=` ends the path. There are no list indexes (`items[0]=x` is refused): a list is set whole.

Values are read like YAML 1.1 scalars, which is how Helm reads values:

| Written | Becomes |
| --- | --- |
| `true`, `false` | boolean |
| `5`, `-5`, `1.5` | number |
| `on`, `yes`, `y` / `off`, `no`, `n` | boolean, **with a warning** |
| `010`, `0x10`, `1_000`, `1e3`, `1.10` | number (8, 16, 1000, 1000, 1.1), **with a warning** |
| `null`, `~` | null: deletes the key from the git layers and the chart default |
| `k=` | the empty string |
| `"1.10"`, `'on'` | the text between the quotes |
| `[a, b]`, `{x: 1}` | a list or a map (YAML flow, plain `yes`/`on` inside read as booleans too); a list replaces the whole list |
| anything else | text |
| `.nan`, `.inf` | refused |

The warning goes to stderr, for example
`debug=on: read as boolean true (YAML 1.1, like Helm); use --string to keep the text`. Two things keep text
as text without a warning: keys whose name ends in `tag`, `repository`, `registry`, `digest`, `version`,
`name`, `image`, `host`, `url` or `namespace` (a tag `20261019` or `1.10` stays a string), and a key whose
current value is a string. `--string` keeps every `k=v` of the command as text.

### unset, delete, reset

`unset` takes back your override of a key, so the git value returns: `tnctl config unset vision-station-01
notebook image.tag`. `--version` removes a version override, `--image container` the image override of a
workload's container. With no keys and no flags the whole override of the resource is removed.

`delete` writes `null`: the value disappears from the robot, including the chart's own default. To take
that back, `unset` the key.

`reset <target> <resource>` removes the override of one resource, `reset <target> --all` every override of
the robot, values and tried revisions included. It never guesses: you need one of the two.

### add

```bash
tnctl config add <target> -f <file|-> [--replace] [--dry-run] [--wait[=published|applied|ready]] [--timeout 5m]
```

```bash
tnctl config kinds --template Deployment > whoami.yaml     # a starter manifest
tnctl config add vision-station-01 -f whoami.yaml --dry-run
tnctl config add vision-station-01 -f whoami.yaml --wait=applied
```

Adds a Kubernetes resource to one robot as a **local item**: the platform checks it against the Kubernetes
schemas, stores it in the device's manifest and publishes it to the robot, whose agent applies it. A local item
wins over a git copy with the same `Kind/namespace/name` (the platform says which copy it hides, as a warning)
and stays until `config remove`. Which kinds are accepted: `tnctl config kinds`.

`-f` is a YAML or JSON file, `-` reads stdin. Several documents separated by `---` are added one by one, in
order, with one request each; the first failure stops the run, the documents before it stay written, and the
exit code is that failure's. Empty documents and comments are skipped. A `---` may carry the first line of the
next document (`--- kind: B`). Two documents that are the same `Kind/namespace/name` are refused with exit 2 before
anything is sent, a dry run included.

**Namespaces first.** When a file has a Namespace document and other documents, tnctl sends the Namespace
documents first (the rest keep their order) so that the Namespace is stored before the resources in it, and says
so: `sending Namespace llm-ns first, ...` on stdout, or as `note:` on stderr with `-o json|yaml`. This orders the
requests only; the order in which the robot applies the items is decided by the platform. A file whose Namespaces
are in front already is sent as it is, silently. Error positions and `document N` keep the numbers of your file,
not the order of sending; when a document fails, the message lists what was written before it
(`written before it: Namespace/llm-ns`), which in sending order can include documents that stand after it in the
file. A `--dry-run` writes nothing, so the platform does not know the new namespace yet and says so (a warning, or
an error at `metadata.namespace`): tnctl drops that complaint for a namespace that a Namespace document of the same
file creates (with a `note:`), and keeps every other finding.

| Result line | Meaning |
| --- | --- |
| `added <id> to <target>` | a new local item |
| `replaced <id> on <target>` | `--replace` overwrote the existing local item |
| `unchanged <id> on <target> (already as given)` | the stored item says exactly this; nothing was written |
| `would add / would replace / would leave ... unchanged` | the same with `--dry-run` |

Without `--replace` an existing local item with the same identity gives exit 8; tnctl adds `use --replace to
overwrite it` only after it has checked that a local item is there. Exit 8 also means the identity belongs to a git item that cannot be shadowed or to the
platform itself (the message says which). `--dry-run` runs every check and writes nothing; it cannot be
combined with `--wait`.

**Problems in the manifest** are printed to stderr as `FILE:LINE:COL: error: message`, one per finding, and the
command exits 5 (nothing of that document is written). The positions are the lines of *your file*: the platform
reports them inside each document and tnctl adds the line where that document starts. Warnings use
`warning:` and do not fail. A dry run that finds errors exits 5 too, so `--dry-run` works as a check in a script.

```
stack.yaml:12:13: error: Invalid type. Expected: integer, given: string (spec.replicas)
```

**`--wait`** (default `--timeout` 5m; a bare `--wait` is `ready`, write `--wait=applied`). With several documents
the wait starts after the last one is written and follows all of them.

| Level | Reached when |
| --- | --- |
| `published` | device-controller published a new config (the hash that `config get` shows as `Published:` changed; not needed when everything was `unchanged`), every item wins in the robot's `local` layer, and the published item is the version just written |
| `applied` | the robot has it, checked over WireGuard SSH: the object exists and carries the new version (`teknoir.org/config-changed-at`); Deployments, StatefulSets, DaemonSets and ReplicaSets also need `metadata.generation == status.observedGeneration`; for a HelmChart the on-device chart carries the new version (`teknoir.org/config-changed-at`), its `helm-install-<name>` Job succeeded (a new one when anything in the chart's `spec` changed) and a release secret exists |
| `ready` | applied, and Deployments, StatefulSets and DaemonSets finished rolling out with Ready pods that did not restart for 20 s; a Job completed (a failed Job is exit 7); a Pod is Ready; for a HelmChart its release's workloads are ready. Other kinds are as `applied`; a HelmChartConfig is applied when the object is on the robot, the reinstall of the chart it configures is not followed |

The robot has to be reachable before anything is written (`applied`, `ready`), as for the other writes.

`-o json|yaml` prints the platform's answer for each document (`id`, `action`, `validation`, the stored `item`
with secret values hidden, `replaces`, `warnings`): one object for one document, a list for several, and with
`--wait` a `wait` object in each. A refused manifest prints its answer (with the findings in
`validation.issues`) before the command exits 5.

### edit

```bash
tnctl config edit <target> <resource> [--wait[=published|applied|ready]] [--timeout 5m]
```

Fetches the stored manifest of a local item, writes it to a private temporary file (mode 0600 in a 0700
directory, removed afterwards) and opens it in `$VISUAL`, else `$EDITOR`, else `vi`. The command line is split
into words with quotes but never run through a shell, so `VISUAL='code --wait'` and paths with spaces in quotes
work. It needs a terminal on stdin (exit 2 otherwise; in a script use `get --manifest` and `add --replace`). A
graphical editor must wait until the file is closed, or tnctl sees an unchanged file at once (`code --wait`,
`subl -w`, `gedit --wait`). A hangup or SIGTERM removes the temporary file too. When the editor exits:

- an empty file, or a file without changes (also one that differs only in comments or spelling that the platform
  stores identically): nothing is written, exit 0 (`No changes: ...`);
- otherwise the platform checks the manifest with a dry run. With errors the editor opens **again** with the
  errors as a comment block at the top of the file (the line numbers are those of the file in the editor; the block
  is removed when you save). Close the editor without changing anything to give up: exit 5, nothing written;
- a valid manifest is written with `replace` and followed with `--wait`, as for `add`.

The kind, namespace and name cannot change in an edit (that would be a second item): the editor reopens with a
message. Only one document is allowed. An item that is not local gives exit 8 with the hint of `get --manifest`.
If the item carries an override on this robot, saving a new version drops it (tnctl says so before it opens the
editor), and a tool such as Devstudio that wrote the item may write it again. The platform has no revision to
compare, so tnctl reads the item once more before it writes: if it changed while the editor was open, nothing is
written (exit 8) and you start again from the new version.

### kinds

```bash
tnctl config kinds [--template KIND] [-o json]
```

A table of the kinds that `add` and `edit` accept (`APIVERSION`, `KIND`, `SCOPE`, `NOTE`: for example a Pod
should be a Deployment, and removing a Namespace deletes everything in it), then the refused kinds with the
reason, and the schema version used for the check. `--template KIND` prints a starter manifest of one kind
(case does not matter). `-o json` is the platform's answer, templates included.

Supported: ConfigMap, Secret, Service, Deployment, StatefulSet, DaemonSet, Job, CronJob, Pod, ReplicaSet,
Ingress, PersistentVolumeClaim, NetworkPolicy, HorizontalPodAutoscaler, PodDisruptionBudget, LimitRange,
ResourceQuota, ServiceAccount, HelmChart, HelmChartConfig and, cluster-scoped, Namespace. Refused: Role,
RoleBinding, ClusterRole and ClusterRoleBinding (the robot's agent drops their rules, subjects and roleRef, and it
runs as cluster-admin), webhook configurations, StorageClass, PriorityClass, RuntimeClass, PersistentVolume, Node,
CustomResourceDefinition and every kind without a bundled schema (a custom resource whose CRD is missing on the
robot stops the robot's whole configuration from applying). The table is authoritative; the platform may change it.

### remove

```bash
tnctl config remove vision-station-01 HelmChart/default/local-llm --dry-run
tnctl config remove vision-station-01 local-llm --wait=applied
tnctl config remove vision-station-01 Namespace/llm-ns --yes
```

Removes a **local** item: an entry that a tool such as Devstudio wrote straight to the robot's device, shown in
the `local` layer of `config get`. The robot deletes the object; for a HelmChart its release is uninstalled.
The tool that wrote the item may write it again, so stop it first if it keeps coming back.
`--dry-run` shows the item that would go (secret values hidden) and removes nothing. Without `--dry-run` the
result is `Removed <id> from <target>.`; `-o json` prints the platform's answer (`removed`, `owner`,
`hadOverride`, `warnings`).

**Removing a Namespace** deletes everything in it on the robot, not only what you added there. Without `--yes`,
tnctl asks the platform for a dry run, prints the platform's warnings (stderr; they list what would go when the
platform provides the list) and the dry-run answer, removes nothing and exits 2 with `Removing Namespace <ns> deletes
everything in it on the robot; repeat with --yes to confirm`. With `-o json|yaml` the dry-run answer goes to stderr,
so stdout stays empty. Repeat the command with `--yes` to remove it (the warning is printed again). `--dry-run`
never needs `--yes`, an item that is already gone needs none, and `--yes` has no effect on other kinds. The kind may
be written in any case; `Namespace/<name>` and the platform's own spelling `Namespace//<name>` both name the item.

Items that come from git are not removed with `remove`. Asking for one gives exit 8 and the platform says where
to remove it: git, the robot's apps, a fleet or the robot type. Overrides are not removed here either: use
`unset` or `reset`.

If git has a copy of the item with the same identity (a fleet, the robot type, ...), that copy takes over: the
answer says `The fleet gpu-nvidia version (git) applies again.` and nothing is uninstalled. An override of the
item on this robot is either removed with it (`Its override on this robot was removed too.`) or stays and
applies to the git version (`This robot's override stays and applies to the git version.`). A removal that
finds nothing to remove (someone else was first) prints `... was already gone` and waits for nothing; a 404
says the item may already have been removed.

`--wait=published` waits until device-controller has published a new config without the item: the config hash
that `config get` shows as `Published:` differs from the one before the removal, and the item is no longer in
the local layer. If that does not happen the command exits 4 with `device-controller has not published a new
config for <device> yet`. `--wait=applied` (a bare `--wait` is the same for `remove`) also looks at the robot
over WireGuard SSH, as for the other writes, and waits until `k3s kubectl get <kind> <name>` finds nothing;
for a HelmChart also until no helm release secret (`owner=helm,name=<name>`, in the chart's target namespace)
is left. The robot has to be reachable before anything is removed. If the item stays after `--timeout` the
command exits 4 and prints how to delete it by hand: `tnctl exec --root <target> -- k3s kubectl -n <ns> delete
<kind> <name>`.

When a git copy takes over, `--wait=applied` never probes the robot for the object to be gone (the object stays,
managed by git) and never prints the manual delete command; `published` already means that the git copy wins in
the robot's configuration, and `applied` is reported at the same point, once the published hash changed.

### off and on

```bash
tnctl config off <target> <resource> [--note TEXT] [--dry-run] [--confirm TEXT] [--wait[=published|applied]]
tnctl config off <target> --app <path> [--repo URL] [--note TEXT] [--dry-run] [--confirm TEXT] [--wait...]
tnctl config on  <target> <resource>|--app <path> [--repo URL] [--note TEXT] [--dry-run] [--wait[=published|applied|ready]]
```

```bash
tnctl config off vision-station-01 notebook --dry-run                        # what it does on the robot
tnctl config off vision-station-01 HelmChart/default/notebook --wait         # off, wait until the robot has deleted it
tnctl config off vision-station-01 notebook --confirm notebook
tnctl config off vision-station-01 --app apps/mock-vision --note "not used at this site"
tnctl config on vision-station-01 notebook --wait=applied                   # install it again
```

`off` turns a resource that the robot type, a fleet or the robot's own apps put on the robot off **on this
robot only**: the platform stores `off: true` in the robot's override, device-controller leaves the item out
of the robot's configuration and the robot deletes it. What goes is the item and the data it owns: a
HelmChart's release is uninstalled and with it what the release created (its own PersistentVolumeClaims
included), a PersistentVolumeClaim item is deleted, and a Namespace takes everything in it on the robot.
What Kubernetes keeps is kept: the volumes a StatefulSet made from its `volumeClaimTemplates` stay, and a
turned-on StatefulSet reuses them. Nothing changes for the other robots, and nothing in git changes. The item
has to be in the robot's configuration (otherwise exit 3); the item is sent as the canonical
`Kind/namespace/name`.

`--app <path>` turns off every item the application at that path adds, instead of one resource. The repository
is found from the robot's layers when the path is in exactly one of them; a path in several (exit 2, the
candidates are listed) or in none (exit 3) needs `--repo URL`. `<resource>` and `--app` cannot be combined
(exit 2).

**Confirmation.** Unless `--dry-run`, `off` first asks the platform what turning the item off does. When that
deletes data, the answer carries a confirmation text: tnctl prints the impact and
`Turning off <id> deletes data on the robot (<reasons>). Run it again with --confirm <text> to go ahead.` to
stderr, writes nothing, and exits 2. Repeat it with exactly that `--confirm` text and the write happens with
`?confirm=<text>`. If the platform asks for another confirmation by then (something changed in between), the
write is refused: exit 8, and the message says to run it again with the new `--confirm` text. `on` never
asks, and a noop (the item already is off, or an application with nothing to write) asks nothing either
even when the answer still carries a `confirm`.

**Impact.** The dry run and the write answer with what the item is and what happens to it: where it comes from
(`from <layer> <source>`, with the repository URL), for a HelmChart the release that is uninstalled
(`uninstalls release <name> in <namespace>`), whether data goes (`deletes data: yes|unknown` with the reasons),
the items that use it (`uses it: <id>`) and the items that stay (`stays: <id>`); the platform's warnings go to
stderr. `-o json|yaml` prints the whole answer (`impact`, `ids`, `skipped`, `previousByKey`).

**`on`** turns the item on again: the copy git (or the robot type, a fleet or the robot's apps) yields is
installed fresh, with this robot's override (values, chart version, images) applied. What the item owned when
it was turned off is **not** restored; a StatefulSet's `volumeClaimTemplates` volumes are, because Kubernetes
kept them.

| Result line | Meaning |
| --- | --- |
| `Turned off <id> on <target>: sent to the robot.` | the write is stored; without `--wait` that is all |
| `Would turn off <id> on <target>.` | `--dry-run`: nothing was written |
| `Turned on <id> on <target>: sent to the robot.` | the item is on its way back |
| `Nothing changed: <id> is already off on <target>.` | a noop (also `already is on`, and `every resource of <app>` for `--app`) |
| `skipped: <identity> (<reason>)` | (`--app`) an item of the application was not turned off, and why |

A write that changes nothing (the item already is off, or on) is a noop: exit 0 and the platform's warning on
stderr. `--wait` still follows a noop: it returns at once when the robot already is in that state, and reports
an off the controller refused (exit 5) instead of staying silent.

**`--wait`** (default `--timeout` 5m; exit 4 when it runs out). A bare `--wait` is `applied` for `off` and
`ready` for `on`; write `--wait=published` to stop at the platform. `off` has no `ready`: the item is gone.

| Level | Reached when |
| --- | --- |
| `published` | the controller has evaluated the revision the write left behind (or a later one) and reports the override of every written item as `off` (`on`: no longer `off`, and the effective row's status is `winner` — not `pending`, not `off`) |
| `applied` | (`off`) the object is gone on the robot, checked over WireGuard SSH, and for a HelmChart its release secrets are gone in the release's target namespace; a `helm-delete-<name>` Job that completed is reported (a failed one, with the HelmChart still Terminating, is exit 7 with the Job's log tail). (`on`) the robot's copy exists and carries the published `teknoir.org/config-changed-at` stamp where the published item carries one, a new `helm-install-<name>` Job succeeded and the release is installed; a workload has the published images and its controller has seen the latest generation |
| `ready` | (`on`) applied, and the pods are Ready and have not restarted for 20 s |

The state `invalid` or `not-applicable` ends the wait with exit 5 and the controller's message: the item
stays as it was. So does any other final off state (`active`, `redundant`, `no-target`): the message says the
controller did not turn the item off. `applied` and `ready` need WireGuard SSH to the robot, which is checked
before anything is written (a robot that cannot be reached means nothing is written; use `--wait=published`).

Refusals are exit 8 when the platform declines (a platform item, a local item, a CRD, `teknoir.org/required`,
a Namespace with items that stay on, a TOE too old, or a missing confirmation) and the message says why; a
local item is removed with `config remove`, not turned off. A resource that is not in the robot's
configuration (or an id that is not canonical) is exit 3.

### try and untry

```bash
tnctl config try vision-station-01 apps/mock-vision feature-x
tnctl config try vision-station-01 apps/mock-vision v1.2.0 --note "release candidate" --wait=applied
tnctl config try vision-station-01 . main --repo https://github.com/teknoir/teknoir-demo-gitops
tnctl config untry vision-station-01 apps/mock-vision
```

`<app-path>` is the application's path in its repository, whichever layer it comes from; the repository is
found from the robot's applications or given with `--repo`. `.` with `--repo` means every application of
that repository. The application is replaced in place, so values of the old revision do not leak into the
new one. The platform checks that the revision exists (branch, tag, or a commit of 7 to 40 hex characters);
if not, exit 5 and nothing changes.

### diff, links, promote

`diff` prints what git yields against what the robot has, as a unified diff, for one resource or for every
resource with an override (also in-place changes of local items). An override whose resource git no
longer yields is listed as `stale` with the command that removes it (`reset`), and does not fail the rest.
Its exit code is 0 whether or not there is a difference.

`links` prints the GitHub links of the file a resource comes from (view, permalink, history, edit when the
revision is a branch) and of its chart (source, `values.yaml` at the pinned version, release).

`promote <target> <resource> [--to robot|fleet:<name>|type]` prints the YAML to commit to git so the
override becomes permanent, with the suggested path and a GitHub link. The YAML is on stdout (redirect it
to a file), the rest on stderr. Nothing is written to git. When it is merged, `reset` the override.

## Waiting for a change

`--wait[=LEVEL]` on every write (and `config wait`) follows the change; without it the command returns as soon
as the platform has stored it. A bare `--wait` means `ready` (for `off` it is `applied`: the item is gone).
Write `--wait=applied`; `--wait applied` makes `applied` an argument (`unset`, `delete`, `reset` and `try`
refuse it with a hint instead of taking it as a key). `off` and `on` wait on their own terms; see
[off and on](#off-and-on).

| Level | Reached when |
| --- | --- |
| `published` | The platform evaluated the write (its `overridesRevision` equals the written revision, or a later one when somebody else wrote after you) and the override's state is `active` or `redundant`. `invalid`, `no-target` or `not-applicable` ends with exit 5 and the platform's reason. |
| `applied` | The robot has it (for `add` and `edit`: see [add](#add)). HelmChart: the on-device HelmChart has the published values and version and the helm Job is a new one that succeeded. Values the platform hides (keys that look like credentials show as `<hidden>`) are only checked to be present. Workload: the containers have the published images and the controller has seen the latest generation. |
| `ready` | Applied, and the rollout is complete, the pods are Ready on the new image and have not restarted for 20 s. With `--image` only the workloads that run the image are held to it; the other workloads of the release only have to be rolled out and Ready. |

`applied` and `ready` look at the robot over WireGuard SSH (the robot's server computer, as
[`exec`](exec.md)): `tnctl` first records what the robot has, then writes, then polls every 2 s over one
connection. If the robot cannot be reached, the command stops before it writes anything and suggests
`--wait=published`. `--timeout` (default 5m) bounds the wait; the change itself is written even if the
wait times out. A `tnctl` that is interrupted (Ctrl-C, SIGTERM) while waiting closes its connection and
removes the temporary device key before it exits with 1; the change itself stays written.

The checks read the robot's k3s as root, through sudo, like `tnctl exec --root`: on a robot whose sudo asks
for the login user's password `tnctl` answers with the one the platform holds, and a robot whose sudo asks
for none is never sent it (see [Running as root](exec.md#running-as-root)). If sudo does not let the login in
(no password on the platform, one the robot does not accept, a locked login, sudoers that do not allow it) the
wait ends at once with exit 1 and sudo's reason, before anything is written when that is seen in the first
look at the robot; after a refusal the polling does not ask sudo again.
`--wait=published` does not look at the robot and needs none of this.

One wait asks sudo without the password once, however long it polls. On a robot with sudo 1.9.9 (Ubuntu
22.04) that locks accounts (`pam_faillock`) that one question is a failed login, which only a password that
sudo accepts clears: three waits (or `logs`, or `exec --root`) that sudo refuses lock the login's password,
and so do three that start at the same moment with the right password. The lock does not touch the robot's
connection to the platform. See [Failed logins and `pam_faillock`](exec.md#failed-logins-and-pam_faillock).

For `try` and `untry` the resources to check are those of the new revision, read after it is published;
a resource that is no longer part of the configuration is skipped.

A failing helm Job (its Failed condition, or 3 failed attempts; helm-controller retries a Job that fails
once, so a single failure is only reported as pending, with the last 30 log lines when it ends as failed), a pod in `CrashLoopBackOff`, `ImagePullBackOff`,
`ErrImagePull`, `InvalidImageName` or `CreateContainerConfigError` ends with exit 7. "Published" means the
platform sent the configuration to the robot, not that it runs; `applied` and `ready` are the checks that it
does. A moving tag (`:latest`) does not change the spec, so nothing rolls out: use a new tag or digest.

`tnctl config wait <target> [<resource>] [--for published|applied|ready] [--timeout 5m]` does the same
without writing; without a resource it follows every resource with an override. Default `--for` is `ready`.

In a **TeknoirBot** at Act as me, `published` needs no device shell and works everywhere; `applied` and
`ready` run inside a council turn only (exit **2** outside one). They ask the platform for one device grant
for the whole wait (the check carries `tnctl config <target> --wait=<level>`), the wait's checks then run
through the bot's device shell, and the approval's result is posted when the wait ends. Exit **10** waits for
the bot's creator to approve it (run the same command again), **11** is a no, **6** a refusal with the
platform's sentence. For `applied` and `ready` a bot's `--timeout` is 1s to 10m (`--timeout is at most 10m
in bot mode`); `published` polls only the platform and takes any timeout, as it always did. The device
check runs when the wait starts, after the write has returned — a write the platform holds for its
creator's OK does not use up the grant's life. See [bot mode](../bot-mode.md#device-commands).

## Output

`-o json` / `-o yaml` print the platform's answer unchanged. A write prints the platform's write result
(`revision`, `before`/`after` for `--dry-run`, `overrides`, `warnings`; tnctl's own warnings are added to
`warnings`) and, when you waited, a `wait` object:
`{"level":"applied","reached":true,"seconds":42}`. Data is on stdout; progress, warnings and `Commit as:` lines
are on stderr. Errors with `-o json` are `{"error":{"code":"timeout","message":"..."}}` on stderr.

## Exit codes

| Exit | Meaning |
| --- | --- |
| 0 | ok |
| 1 | error |
| 2 | usage: bad arguments or flags, ambiguous resource name |
| 3 | not found: no such robot, device or resource |
| 4 | timeout: `--wait` ran out of time (the change itself is written) |
| 5 | rejected: the platform refused it (invalid values or manifest, unknown revision, no such target, not overridable), or device-controller refused an off and the item stays on the robot, or the device is disabled (`-o json` code `device_disabled`) |
| 6 | not logged in, login expired (`-o json` code `session_expired`), token rejected, or not allowed: run `tnctl login` |
| 7 | applied but unhealthy: the helm Job failed or pods crash or cannot pull the image |
| 8 | conflict: someone else changed the same robot's overrides at the same time; run the command again. For `add`: the local item exists already (use `--replace`) or the identity is not yours to replace. For `remove`, `edit` and `get --manifest`: the item is not local, the message says where to remove it. For `off`/`on`: the platform refuses the change (a platform item, a local item, a CRD, a Namespace with items that stay on, a TOE too old) or the confirmation changed in between |
| 9 | rate limited: the platform allows 60 writes a minute per user; wait the `Retry-After` time (`-o json`: `error.retryAfter`, seconds) and run it again |

## An agent's loop

```bash
tnctl login --no-browser                                   # once; the token is refreshed afterwards
tnctl config set vision-station-01 notebook --image :pr-123 --note "agent: try pr-123" --wait=ready -o json
tnctl logs vision-station-01 HelmChart/default/notebook --tail 100
tnctl config set vision-station-01 notebook log.level=debug --wait=applied
tnctl config promote vision-station-01 notebook > notebook.yaml   # when it works: commit it
tnctl config reset vision-station-01 --all
```

Writes need write access to the teamspace, like the web UI; every write is audited with your name.

## See also

- [`robots`](robots.md), [`exec`](exec.md), [`logs`](logs.md).
