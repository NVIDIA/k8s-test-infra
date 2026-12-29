# KWOK data plane

The KWOK data plane runs on a real Kubernetes node. It reads the Mokka racks
assigned to its replica and watches Pods that have a node name. It keeps racks
in memory by UID and keeps Pods only for nodes bound to those racks. When a
node gains a slot, the data plane lists Pods already on that node. When the
node leaves its last assigned rack, it drops those Pods from memory.

By default, the replica connects to the Kubernetes API with its Pod service
account. To use a kubeconfig file, pass `--kubeconfig=/path/to/config`.

The process listens on `:8080` by default. Use `--listen-addr` to change the address. `/healthz` reports process
health. Before the first Pod list, the replica waits for a rack-state reply for
each initially owned rack with a published generation, or for that rack to
leave the shard. A rejected request also releases this startup wait. A per-rack `NotReady` or `NotFound` reply defers the rack.
When it becomes available, the replica lists Pods on its newly bound Nodes.
`/readyz` becomes healthy after the rack and Pod watches sync.

Use `--kube-api-qps` and `--kube-api-burst` to set the request rate and burst
limit for each Kubernetes client. The defaults are 50 requests per second and
a burst of 100 requests.

Use `--log-level` or `MOKKA_LOG_LEVEL` to set the log level (default `info`).
Use `--log-format` or `MOKKA_LOG_FORMAT` to select `json` (default) or `plain`.
Use `--feature-gates` or `MOKKA_FEATURE_GATES` to configure Mokka feature gates.
Run `mokka-kwok data-plane --help` to list the available gates.

## Rack state

The rack watch supplies the rack UID and its published generation. When a generation
advances, the replica requests the compiled state from the control-plane Service.

Enable the control plane and KWOK in the same Helm release. Helm uses the
control-plane Service address by default. To use a custom address, set
`kwok.dataPlane.controlPlane.url`.

Set the batch size, the maximum wait for a partial batch, and the maximum
number of concurrent requests per replica. Helm rejects a `maxBatchSize`
greater than `controlPlane.rackAPI.maxRacksPerBatch`.

```yaml
controlPlane:
  enabled: true
kwok:
  enabled: true
  dataPlane:
    controlPlane:
      url: ""
      maxBatchSize: 100
      maxBatchWait: 1s
      maxBatchInFlight: 2
```

When the server rejects a request as too large (HTTP 413) or invalid (HTTP 422),
the replica logs the reason and keeps the last accepted state. Each rack waits
for a newer published generation or a new ownership period. A replica restart
also clears this wait, for example after you correct the batch size.

The replica retries unavailable racks and HTTP 500 errors with backoff and keeps the last accepted
state. A new generation preserves the retry deadline. If a rack changes during
a successful request, the replica applies the reply that satisfies the requested
generation, then fetches the newer generation. A rack that leaves the shard loses its cached state. A late reply for
its previous ownership is discarded. For each Node UID, the assignment generation
takes precedence. Within one assignment generation, the published rack generation orders updates.

The replica tracks Node identities from the slots in its assigned racks. When
a slot loses its binding or names a replacement UID, the replica drops the old
Node and its cached Pods. It checks each batch reply against the current rack
bindings, so a late reply cannot restore a retired UID. If the reply is newer
than the latest rack event, the replica retries until the watch catches up.
