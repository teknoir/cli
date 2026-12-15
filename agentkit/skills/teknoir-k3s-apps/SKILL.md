---
name: teknoir-k3s-apps
description: Build and run your own apps on a TeknoirBot computer. It covers the inner k3s, the apps namespace and its admission rules, streaming OCI image builds with buildctl and teknoirbot-build (through the scoped image-importer into k3s containerd), Deployments and Services, keyless live MQTT streaming, checking an app with curl or Chromium, and cleanup. Use when asked to build an image, write a Dockerfile, deploy, run, restart, scale or debug an app inside a TeknoirBot, or to view a service on the bot computer. For a robot configuration use teknoir-config; for device telemetry use teknoir-mqtt-streams.
license: Apache-2.0
metadata:
  teknoir-kit-version: "0.6.0"
---

# Apps on a TeknoirBot's computer

Paths in this skill are relative to this skill's directory.

## What exists

A TeknoirBot's computer is a virtual Device (`tb-<bot>`) with its own single-node k3s. On a
shared-desktop TeknoirBot, you run inside the shared desktop container (`teknoir-desktop` in
namespace `teknoir-desktop`) with `kubectl`, `buildctl`, `tnctl`, `/work`, and Chromium all
available in the same workstation (both for Coder and for Captain's `run_desktop` tool, as well as
the person's terminals). Do not use `run_host` to build or deploy apps: the bare VM host has no
`buildctl` or `tnctl`.

- **The `apps` namespace** is yours: PodSecurity **baseline** enforced (with a restricted
  warning). Baseline refuses a privileged container, host namespaces, `hostPath`, `hostPort`,
  capabilities added beyond the default set, and unsafe sysctls.
- **Admission policy** on Services in `apps`: only `ClusterIP`; no `NodePort`, `LoadBalancer`,
  `ExternalName` and no `externalIPs`. Nothing outside the VM can reach an app.
- **What your role may do** there: get, list, watch, create, update, patch and delete Pods,
  Services, ConfigMaps, Secrets, PersistentVolumeClaims, Deployments, StatefulSets, DaemonSets,
  ReplicaSets, Jobs and CronJobs; read `pods/log`; `pods/exec` and `pods/portforward`;
  `deployments/scale` and `statefulsets/scale`, so `kubectl scale` works.
- **What it may not do**, anywhere: RBAC, namespaces, service accounts, HelmCharts, CRDs,
  ingresses, network policies, HPAs, PDBs. Nothing writeable in `kube-system` or `teknoir-build`.
  Cluster-wide reads (`kubectl get`/`describe`/`logs`/`top` on workloads, pods, services, nodes,
  events, ingresses) work on shared-desktop bots; Secrets and ConfigMaps outside `apps` are denied.
- **Default namespace:** `kubectl` runs in-cluster as `teknoirbot-agent` (via
  `/etc/teknoir/kubeconfig`), whose default namespace is `teknoir-desktop` — **every command for
  your apps must pass `-n apps`** (`kubectl get pods -n apps`). Never `kubectl config set-context`.
- **The builder** is `buildkitd` in `teknoir-build`, reached from the desktop pod as
  `tcp://buildkitd.teknoir-build:1234` (`$BUILDKIT_HOST`). Pods in `apps` cannot connect to it
  (`connection refused`): run builds from the desktop container (Coder, `run_desktop`, or a
  desktop terminal).
- **Streaming OCI image import (shared-desktop bots):** `buildkitd` runs an isolated OCI worker
  (keeping builds off the VM host network and containerd socket) and `scripts/teknoirbot-build`
  streams the built OCI archive straight into the scoped `image-importer` service in
  `teknoir-build` (`$IMAGE_IMPORTER_URL`), which validates and unpacks **only**
  `teknoir.local/<app>:<tag>` into k3s's containerd (`namespace = k8s.io`) — no local registry PVC,
  no double image storage, and `.local` never falls back to Docker Hub. Deploy with
  `image: teknoir.local/<app>:<tag>` and `imagePullPolicy: Never`. Rebuilding any older
  `localhost:5000/<app>:<tag>` app with `scripts/teknoirbot-build` migrates it to
  `teknoir.local/<app>:<tag>`.
- **Legacy two-pod bots:** when `$IMAGE_IMPORTER_URL` is unset, `scripts/teknoirbot-build` pushes
  to `registry.teknoir-build.svc.cluster.local:5000/<app>:<tag>` and prints
  `localhost:5000/<app>:<tag>` (deploy with `imagePullPolicy: IfNotPresent`). Always use the exact
  `image: ...` line `scripts/teknoirbot-build` prints last.

## Build

```bash
scripts/teknoirbot-build ./app hello
scripts/teknoirbot-build ./app hello --tag 20261109-1200 --file app/Dockerfile.pi
```

It prints, as its last line, the exact image reference to put in the Deployment:
`image: teknoir.local/<app>:<tag>` on shared-desktop bots (or `image: localhost:5000/<app>:<tag>`
on legacy two-pod bots).

- **A new tag for every build.** Deployments use `imagePullPolicy: Never` or `IfNotPresent`; with a
  reused tag (or `:latest`) the pod keeps running the old image and nothing tells you.
- **`HOME` must be writable** for `buildctl`; the script sets a temporary `DOCKER_CONFIG` when it
  is not.
- **Check the disk** with `df -h /work` before a big install or build: the work volume is a
  local-path volume on the VM's own disk — the same 20 GiB as containerd images and BuildKit cache
  — and its 5Gi size is not enforced. A full disk stops the Coder and puts the node under disk
  pressure. `/tmp` is bounded and goes with the pod: keep what you need under `/work`.
- **Keep the context small** and add a `.dockerignore`: the whole context is streamed to the
  builder.
- The base image is pulled by the builder from upstream, not through the platform's Harbor mirror.
  Anonymous Docker Hub pulls can hit a rate limit when many bots share one egress address.
- amd64 only; no `--platform` is needed.
- Start from `templates/Dockerfile.python`: a pinned slim Python base, a non-root user 10001, and
  `CMD` to replace. Copy it as `Dockerfile` next to your code.

Under the hood on shared-desktop bots, `scripts/teknoirbot-build` streams:
`buildctl --addr "$BUILDKIT_HOST" build --frontend dockerfile.v0 --progress plain --local context=<dir> --local dockerfile=<dir> --opt filename=Dockerfile --output type=oci,dest=- | curl --fail-with-body -sS -X PUT -T - "$IMAGE_IMPORTER_URL/v1/import?name=teknoir.local/<app>:<tag>"`
(and on legacy two-pod bots it pushes to `registry.teknoir-build.svc.cluster.local:5000/<app>:<tag>`).

## Deploy

Copy `templates/deployment.yaml` and `templates/service.yaml`, replace `<app>` and `<image>`, and

```bash
kubectl apply -f deployment.yaml -f service.yaml -n apps
kubectl rollout status deploy/<app> -n apps
kubectl logs deploy/<app> -n apps --tail 100
kubectl get pods,events -n apps
```

- **A new image** (a new tag): put the new `image:` from `scripts/teknoirbot-build` in
  `deployment.yaml` and run `kubectl apply -f deployment.yaml -n apps`, or
  `kubectl set image deploy/<app> <app>=<image> -n apps`. A changed image rolls the pods by itself.
  `kubectl rollout restart deploy/<app> -n apps` restarts the same image, for example after a
  ConfigMap or Secret change.
- `kubectl scale deploy/<app> --replicas 2 -n apps` works; `statefulsets/scale` too.
- **Resources**: the template asks for 25m CPU and 64Mi and limits 500m and 256Mi. Keep limits
  small: the VM is 4 GiB, 8 GiB or 16 GiB and shares memory with the desktop, Chromium, the
  council sidecar, and the builder. A limit sum above the VM's memory gets something OOM-killed.
- **`readOnlyRootFilesystem: true`** is in the template; mount an `emptyDir` at `/tmp` for
  anything that writes there (Python does).
- **A PVC** works (`persistentvolumeclaims` is allowed, class `local-path`); its size is not
  enforced, so it only documents intent.
- **A ConfigMap or Secret** for settings is allowed; mount it read-only.
- **Environment and flags go in the Deployment**, not in a shell you type: the image usually has
  no shell, and typing into a running pod leaves nothing to reproduce.
- **A service that should last is a Deployment**, not a process you leave running: anything you
  start by hand ends with the Coder's task.

## View it

```bash
curl -s http://<app>.apps.svc.cluster.local:<port>/
```

There is no ingress controller and no NodePort, and nothing outside the VM reaches an app, so that
in-cluster URL is how you reach one: each Service is `<app>.apps.svc.cluster.local` on its port.

- Always verify the HTTP status, HTML, or API response with `curl` first.
- On a shared-desktop bot, Chromium runs inside the same cluster and can open
  `http://<app>.apps.svc.cluster.local:<port>/` directly. Include the exact URL and port in your
  summary so the person (or a stage-2 Desktop operator via `desktop_open` and a screenshot) can
  open and visually inspect it right away.

## Clean up

The VM's disk is 20 GiB by default (40 GiB or 80 GiB on larger bots). BuildKit's cache, containerd
images, and your files under `/work` (one directory per chat at `/work/chat-<id>`) all share that
disk, and the work volume's 5Gi size is not enforced. `df -h /work` shows the VM disk's free space.
A full disk stops the Coder and puts the node under disk pressure, so clean up builds and apps you
no longer need.

| What | Command |
| --- | --- |
| A Deployment and Service | `kubectl delete deploy/<app> svc/<app> -n apps` |
| A volume | `kubectl delete pvc/<name> -n apps` |
| The builder's cache | `buildctl du`, then `buildctl prune --keep-storage 2000` |
| Imported `teknoir.local/*` tags (shared-desktop bots) | `scripts/teknoirbot-build --list`, then `scripts/teknoirbot-build --delete <app>:<tag>` |
| Old image tags (legacy two-pod registry only) | Put `R=http://registry.teknoir-build.svc.cluster.local:5000;` in front of each command; list `curl -s $R/v2/_catalog` and `curl -s $R/v2/<app>/tags/list`; delete by digest with `curl -s -X DELETE $R/v2/<app>/manifests/<digest>` |

- **The builder keeps its cache under 8 GB by itself** (it does not grow without bound), so a
  prune is for when a build fails for space, not a routine.
- On shared-desktop bots (`image-importer` mode), up to 64 distinct `teknoir.local/*` tags are kept
  at once; delete old tags with `scripts/teknoirbot-build --delete <app>:<tag>` (which frees their
  containerd snapshots synchronously) and delete old Deployments you no longer need.
- Watch `df -h /work` and `kubectl get events -n apps` before a big build: a full work volume stops
  the Coder, and a full VM disk puts the node under disk pressure, new pods stay `Pending`, and
  recovering needs a person.

## Other paths — a person does this step today

- **Push to Harbor or another registry.** The agent has no push credential, and bot-built images
  exist only inside the bot's local k3s (`teknoir.local/...`, or `localhost:5000/...` on legacy
  bots), which nothing outside the VM reaches. Tell the person where the
  source and Dockerfile are (in your work directory under `/work`) and give them the exact build and
  push commands to run on their own machine (see People on a laptop).
- **Commit to git.** The agent may clone, commit locally and show the change (`git diff`,
  `git log -p`), but never pushes. Never ask for, paste or store a git or registry token on the
  bot's computer: its home persists, and its creator (and teamspace admins, unless it acts as its
  creator) open it. Give the person the repository, the branch, the diff and the exact `git`
  commands to push from their own machine.
- **Add a Deployment to a device's own configuration** with `tnctl config` (`teknoir-config`). A
  bot may add a local item of a workload kind to a device it can see (only Pod, Service,
  ConfigMap, Secret, PVC, Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Ingress,
  NetworkPolicy, PDB and HPA `autoscaling/v2`, nothing breaking baseline, no `LoadBalancer`,
  `NodePort` or `externalIPs`). The image must be in a registry the device can pull from — local
  bot images (`teknoir.local/...`, or `localhost:5000/...` on legacy bots) live on the bot's
  computer only. Never the bot's own
  computer `tb-<bot>`: every config write there answers '… is the computer of TeknoirBot <bot>; its
  configuration is managed by the platform.' (exit 8). Do not retry it or use `--replace`; run the
  app in `apps` instead.
- **Deploy a bot-built app to a real robot** is not possible today.

## People on a laptop

On a laptop there is no bot builder and no bot image importer: `docker build`, `nerdctl build` or
`buildx` with the person's own runtime, push to a registry the device can pull from (Docker Hub,
ghcr.io, or their own registry; teamspaces cannot push to the platform's Harbor, which only caches
public registries), then add the Deployment with
`tnctl config add <robot> -f deploy.yaml --wait=applied` or
`tnctl config set <robot> <resource> --image repo:tag --wait`.
`scripts/teknoirbot-build` exits 2 there, because `BUILDKIT_HOST` is unset — that is the pointer
to this section, not an error to fix. `tnctl port-forward <device> 8080:<service-id>` reaches
one of the device's Tunneling services (`tnctl port-forward <device>` lists them); a newly added
app is reachable this way only once it is declared as one of them.

<!-- for: device -->
At Act as me with device access you run these yourself: `--wait=applied` and `tnctl config wait --for
applied|ready` read the robot over a device shell, and `tnctl port-forward <device> <service-id> --
<command>` runs the command with the tunnel open on `127.0.0.1` (closed after, or with `--for <dur>`
of at most `10m`).
<!-- /for -->

## Hazards and the errors you will see

| Symptom | Cause | Fix |
| --- | --- | --- |
| `ErrImageNeverPull` or `ImagePullBackOff` on `teknoir.local/<app>:<tag>` | image tag missing, deleted, or kubelet GC'd an unused image | rebuild with `scripts/teknoirbot-build` and use `imagePullPolicy: Never` with the exact `image:` line it prints |
| `ImagePullBackOff`, `lookup registry.teknoir-build.svc.cluster.local: no such host` | the legacy registry Service name in the image | use the `image:` line `scripts/teknoirbot-build` printed (`teknoir.local/<app>:<tag>` on shared-desktop bots, `localhost:5000/<app>:<tag>` on legacy bots) |
| The pod runs the old code, no error | a reused tag with `Never` or `IfNotPresent` | build a new tag and set it in the Deployment (`kubectl set image deploy/<app> <app>=<new-image> -n apps`) |
| `dial tcp 10.53.x.x:1234: connect: connection refused` | building from a pod in `apps`, which may not reach the builder | build from the shared desktop container (Coder, `run_desktop`, or a desktop terminal) |
| `#2 ERROR: mkdir /.docker: permission denied` | `HOME` unset or unwritable | let `scripts/teknoirbot-build` set `DOCKER_CONFIG`, or use a writable `HOME` |
| `violates PodSecurity "baseline:latest": privileged (...)` | a privileged or host-level pod | follow the template's security context; the ReplicaSet carries the refusal, so read `kubectl get rs,events -n apps` |
| `ValidatingAdmissionPolicy 'teknoirbot-apps' ... denied request: only ClusterIP Services are allowed` | a NodePort, LoadBalancer or ExternalName Service | `type: ClusterIP` |
| `Forbidden ... cannot list resource "pods" in the namespace "teknoir-build"` | a call outside `apps` | stay in `apps`; `teknoir-build` (`buildkitd` and `image-importer`) is not yours |
| `Forbidden` on a plain `kubectl get pods` | no `-n apps` | always pass `-n apps` |
| `Pending`, `1 node(s) had untolerated taint {node.kubernetes.io/disk-pressure: }` | the disk is full | delete images, tags and PVCs; a person may need to re-create the bot |
| `OOMKilled` in `kubectl describe pod <pod> -n apps` | limits too high for the VM | lower the limits and the request |
| `toomanyrequests: You have reached your unauthenticated pull rate limit` | Docker Hub during `FROM` | wait and build again later, or take the same image from a mirror of Docker's official images (`FROM public.ecr.aws/docker/library/python:3.12.7-slim` or `FROM mirror.gcr.io/library/python:3.12.7-slim`); never ask for or store a Docker Hub token on the bot's computer |
| `error: failed to list workers ... dial unix /run/buildkit/buildkitd.sock` | `BUILDKIT_HOST` unset | set it, or run on a bot, not a laptop |
| `command not found` for `helm`, `docker`, `nerdctl` | not installed | build with `scripts/teknoirbot-build`, deploy with `kubectl` |

## Safety

- Never print, copy, or mount the bot's key into an app in `apps`. On shared-desktop bots the bot
  key never leaves the council sidecar, and apps read live MQTT with no key through
  `teknoirbot-mqtt-relay:8092`. (Legacy two-pod bots only: never read a relay's key Secret back
  with `kubectl`.)
- Read before you write: `kubectl get deploy/<app> -n apps -o yaml` (never a Secret) shows what
  runs, `kubectl diff -f <file> -n apps` shows what will change (exit 1 means it found
  differences), and `kubectl apply -f <file> -n apps --dry-run=server` shows whether admission
  accepts it.
- Keep every name in `apps` prefixed with your app so cleanup is obvious.
- Nothing asks before a write in `apps`: read first (`kubectl diff`, `--dry-run=server`) and keep
  every change in the `apps` namespace.

## Bot mode

In bot mode (`tnctl whoami -o json` reports `"mode":"bot"`) this skill is the main way to run
anything on the bot's own computer.
<!-- for: device -->
At Act as me with device access the bot also has a device shell: `tnctl exec`, `tnctl logs` and
`tnctl port-forward` reach another device, with risky commands waiting for the person's OK (skill
`teknoir-platform`). Everything else in this skill applies to the bot's own computer only.
<!-- /for -->
<!-- for: none, read, nodevice, devicelead -->
You have no shell on a device and no `ssh`, `exec` or `port-forward` over Tunneling. Everything
else in this skill applies to the bot's own computer only.
<!-- /for -->
<!-- for: person -->
Without device access the bot has no shell on a device and no `ssh`, `exec` or `port-forward` over
Tunneling; at Act as me with device access it runs `exec`, `logs` and `port-forward` itself. Everything
else in this skill applies to the bot's own computer only.
<!-- /for -->

- `kubectl` and `buildctl` are the bot's tools on its own VM; they do not reach another device.
- The agent's role, the builder and the image importer (or legacy registry) come with the agent:
  the platform adds them to
  every bot computer whose council runs, and they can arrive a little after the council pod starts.
  If `kubectl get pods -n apps` answers `Forbidden`, or `kubectl get ns apps` answers `NotFound`,
  just after a start, wait a minute and try again; if it stays that way, report it to a person.
  Never suggest re-creating the bot for this.
- Only when tnctl says 'the bot key is missing or empty' or 'the bot API did not accept the bot's
  key' (exit 6) must a person re-create the bot; its home is lost when they do.
- `Forbidden` from `kubectl` comes from the Role in `apps` (see the hazards table), never from the
  bot's key. For `tnctl`, read `.bot.access` in `tnctl whoami -o json`: `none` means the bot's
  access is off, so ask its creator to turn it back on.
- **Live MQTT from an app in `apps`:** on a shared-desktop bot, mount ConfigMap
  `apps/teknoirbot-env` (`optional: true`, already in `templates/deployment.yaml`) and read SSE
  directly from `$TEKNOIRBOT_MQTT_RELAY/mqtt/stream?topic=...` (default
  `http://teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local:8092/v1/mqtt/stream?topic=...`)
  using `../teknoir-mqtt-streams/templates/teknoir_stream.py` (stdlib only) or
  `../teknoir-mqtt-streams/scripts/mqtt-relay.py --sse --relay ...`. **No bot key copy or Secret
  is needed**, and `teknoirbot-app-key` is not used on shared-desktop bots (the key stays isolated
  in the council sidecar). On legacy two-pod bots only, `../teknoir-mqtt-streams/scripts/teknoirbot-app-key`
  copies the key into an `apps` Secret — never read that Secret with `-o yaml`/`json`/`jsonpath`,
  never exec into a pod mounting it, and delete it when the relay is gone.
- The bot's own VM detail, and what a bot may not do at all, is in
  [bot-vm.md](../teknoir-platform/references/bot-vm.md).
