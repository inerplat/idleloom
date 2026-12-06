# Native Pods

!!! warning "Experimental"
    The pod node is opt-in and runs next to the existing Native workloads,
    which are unchanged. Its behaviour may still change.

A Native host can register as a schedulable Kubernetes Node and run ordinary
Pods as **macOS host processes**. There is no container: a Pod's `command`
runs directly on the Mac, with direct access to Metal. Everything else is the
Pod you already know — Deployments, ConfigMaps, Services, probes, restart
policies, `kubectl logs` and `kubectl exec`.

Changing a runtime, a flag, a model, or a setting is then a manifest change,
not an Idleloom release.

Joining a host is the consent to run what the cluster schedules onto it. A
Linux Worker's kubelet works the same way. Processes are not sandboxed: they
run as the user who joined the Mac, with that user's files and network.

## Enable it

```sh
idlectl join "${IDLELOOM_HOST}" --pod-node
```

`--pod-node` requires the WireKube link, which is the default. The join

- requests a kubelet client certificate for `system:node:idleloom-<host>`, so
  the API server holds the Mac to what a kubelet may do: it reads only the
  ConfigMaps and Secrets that Pods bound to it reference
- installs one more launchd service, which registers the Node and runs its
  Pods
- installs the `idleloom-native` RuntimeClass, which places Pods on Native
  nodes, and an admission policy that rejects Pods a Native node could not
  run

The join needs permission to approve certificate signing requests for the
`kubernetes.io/kube-apiserver-client-kubelet` signer. The certificate's
lifetime is the cluster signer's; deleting and joining the host again issues
a new one.

```sh
kubectl get node "idleloom-${IDLELOOM_HOST}"
```

## The Node

| Field | Value |
| --- | --- |
| Name | `idleloom-<host>` |
| Labels | `idleloom.io/runtime=native`, `kubernetes.io/os=darwin`, `kubernetes.io/arch=arm64` |
| Taint | `idleloom.io/native=true:NoSchedule` |
| `memory` | unified memory, with 8Gi held back for macOS as allocatable |
| `cpu` | performance cores |
| `pods` | 16 |
| `apple.com/gpu` | 1 — informational; Pods share the GPU |
| Address | the host's WireKube mesh address |

The taint keeps Pods that expect a container off the Mac. A Pod opts in with
two fields:

```yaml
runtimeClassName: idleloom-native
hostNetwork: true
```

`runtimeClassName` is what places the Pod: the API server adds the node
selector and the toleration from the RuntimeClass, so a manifest does not
repeat them. `hostNetwork: true` states what is true on a Mac, where there is
no network namespace to put the Pod in. See [Networking](#networking).

When macOS reports memory pressure the Node's `MemoryPressure` condition turns
true and the scheduler stops placing Pods on it until the pressure clears.

## How a Pod runs

| Pod spec | On a Native node |
| --- | --- |
| `runtimeClassName` | must be `idleloom-native` |
| `hostNetwork` | must be `true` |
| `image` | must be `host`: the process uses what is installed on the Mac |
| `command`, `args` | the process to run, with `$(VAR)` expanded. `command` is required because there is no image entrypoint |
| `env`, `envFrom` | as usual, including `configMapKeyRef`, `secretKeyRef`, `fieldRef`, and `resourceFieldRef` |
| `workingDir` | defaults to the Pod work directory; a relative path is relative to it |
| `initContainers` | run in order; each must succeed before the containers start |
| several `containers` | several processes sharing one Pod work directory |
| `ports` | each `containerPort` is a port on the Mac; one Pod per port on a node |
| `resources.requests` | used by the scheduler |
| `resources.limits.memory` | passed to the process as `IDLELOOM_MEMORY_LIMIT_BYTES`; not enforced |
| probes | `httpGet`, `tcpSocket`, and `exec` for startup, liveness, and readiness |
| `restartPolicy` | `Always`, `OnFailure`, `Never`, with the kubelet's restart back-off |
| `terminationGracePeriodSeconds` | SIGTERM to the process group, then SIGKILL |

Each container is the leader of its own process group. When it exits, or is
stopped, everything left in the group is killed with it.

The node adds these variables to every container:

| Variable | Value |
| --- | --- |
| `POD_IP` | the host's WireKube mesh address |
| `POD_WORKDIR` | the Pod work directory, removed with the Pod |
| `IDLELOOM_CACHE` | a node-wide directory that outlives Pods — the place for model downloads |
| `IDLELOOM_MEMORY_LIMIT_BYTES` | the memory limit, or the request when there is no limit |
| `HOME` | `$POD_WORKDIR/home` |
| `PATH` | `/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin` |

A Pod overrides `HOME` or `PATH` by setting them in `env`.

## Volumes

| Volume | On a Native node |
| --- | --- |
| `hostPath` | that path on the Mac |
| `emptyDir` | `$POD_WORKDIR/volumes/<name>` |
| `configMap`, `secret`, `downwardAPI`, `projected` | regular, writable files under `$POD_WORKDIR/volumes/<name>`, rewritten when the source changes |

There is no mount namespace, and macOS does not allow new directories at the
filesystem root. A `mountPath` is therefore a symbolic link **under the Pod
work directory**: `mountPath: /config` is `$POD_WORKDIR/config`. Because the
process starts in the work directory, refer to mounts by relative path
(`config/settings.json`) or as `$(POD_WORKDIR)/config`. An absolute
`mountPath` is also linked at its real location when the host allows it; when
it does not, an event on the Pod says where the volume is.

## Networking

Every Pod on the node has the same IP: the host's mesh address. A process
binds `$(POD_IP)` or `0.0.0.0`.

Because the Pod declares `hostNetwork: true`, the API server treats every
`containerPort` as a host port and the scheduler keeps two Pods that want the
same port off the same Mac. Use a different port, or a different host, for a
second copy. A Deployment that keeps its port across a rollout needs
`strategy: { type: Recreate }`, since the old Pod holds the port until it is
gone.

A namespace that enforces the `baseline` Pod Security Standard forbids
`hostNetwork`, so Native Pods cannot run there.

An ordinary Service with a selector works. Its endpoints are the mesh address
and the container port, so clients must run on nodes that are on the WireKube
mesh.

## Models and large files

Download into `IDLELOOM_CACHE` from an init container, pinned to a commit, so
the next Pod reuses the files:

```yaml
initContainers:
  - name: fetch
    image: host
    command: [hf, download, ORG/MODEL, --revision, COMMIT,
              --local-dir, $(IDLELOOM_CACHE)/models/MODEL]
```

A model that is already on the Mac can be used in place with a `hostPath`
volume.

## Example

`examples/native/pod-node-http.yaml` is a Deployment, ConfigMap, and Service
that need nothing but the Python that ships with the Xcode command line
tools. `examples/native/pod-node-mlx-serve.yaml` serves an MLX model with
`mlx_lm.server`; it expects `hf` and `mlx_lm.server` to be installed on the
Mac.

```sh
kubectl apply -f examples/native/pod-node-http.yaml
kubectl get pods -o wide
kubectl logs deploy/hello-native
kubectl exec deploy/hello-native -- sh -c 'echo $POD_WORKDIR'
```

## Operating it

- **Agent restarts** do not restart Pods. Container output goes straight to
  `$POD_WORKDIR/logs/<container>.log`, the processes keep running, and the
  agent picks them up again when it starts.
- **`kubectl logs`** supports `--tail`, `--limit-bytes`, `--follow`, and
  `--previous`. Lines carry no timestamps, so `--since` and `--timestamps`
  have no effect. Log files are not rotated; they are removed with the Pod.
- **`kubectl exec`** starts a new process with the container's environment
  and working directory. No terminal is allocated, so `-t` behaves like a
  pipe.
- **`kubectl port-forward`** works. `kubectl attach` does not.
- The node's own log is `logs/node.log` in the Idleloom state directory.

A Pod the node cannot run is rejected when it is applied, with a message
naming the problem: a missing `hostNetwork: true`, an `image` other than
`host`, a missing `command`, `persistentVolumeClaim` and other volume types
not listed above, gRPC probes, and sidecar init containers. The same check
applies to the Pod template of a Deployment, StatefulSet, DaemonSet,
ReplicaSet, or Job.

A Pod that reaches the node anyway stays `Pending` with the reason
`UnsupportedOnNativeNode` and the same message. That is also what happens to
a Pod without `runtimeClassName: idleloom-native`: it was not written for this
node. DaemonSets that tolerate every taint show up this way; give them a
`kubernetes.io/os: linux` node selector.

Not provided: ServiceAccount tokens (the projected token file is not written),
memory limit enforcement, lifecycle hooks, and security contexts.

## Remove it

Drain the node, then delete the host as usual:

```sh
kubectl drain "idleloom-${IDLELOOM_HOST}" --ignore-daemonsets --delete-emptydir-data
idlectl delete host/"${IDLELOOM_HOST}"
```

`delete host` refuses while Pods are still running on the node. It stops
anything left over, removes the Node object, and deletes the Pod work
directories and the cache with the runtime root.
