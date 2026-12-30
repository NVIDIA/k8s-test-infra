{{/* Copyright 2026 NVIDIA CORPORATION */}}
{{/* SPDX-License-Identifier: Apache-2.0 */}}

{{/*
Expand the name of the chart.
*/}}
{{- define "nvml-mock.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "nvml-mock.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "nvml-mock.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "nvml-mock.labels" -}}
helm.sh/chart: {{ include "nvml-mock.chart" . }}
{{ include "nvml-mock.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "nvml-mock.selectorLabels" -}}
app.kubernetes.io/name: {{ include "nvml-mock.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Container image reference. A digest, when set, pins the image and wins over
the tag. The tag defaults to the chart appVersion, so a chart release pulls
the image cut from the same tag. Takes the image values explicitly, so a
component can pass its own merged image:
  include "nvml-mock.image" (dict "image" .Values.image "context" $)
*/}}
{{- define "nvml-mock.image" -}}
{{- $repository := include "nvml-mock.imageRepository" . }}
{{- if .image.digest }}
{{- printf "%s@%s" $repository .image.digest }}
{{- else }}
{{- printf "%s:%s" $repository (.image.tag | default .context.Chart.AppVersion) }}
{{- end }}
{{- end }}

{{/*
Container image pull policy. An empty pullPolicy gets the default Kubernetes
would apply to the rendered reference: Always for a floating "latest" tag,
IfNotPresent for a release tag or a digest. Takes the same argument as
nvml-mock.image.
*/}}
{{- define "nvml-mock.imagePullPolicy" -}}
{{- if .image.pullPolicy }}
{{- .image.pullPolicy }}
{{- else if and (not .image.digest) (eq "latest" (.image.tag | default .context.Chart.AppVersion)) }}
{{- "Always" }}
{{- else }}
{{- "IfNotPresent" }}
{{- end }}
{{- end }}

{{/*
Image repository, moved to global.imageRegistry when set so every image the
chart runs can be pulled from one mirror. The registry host is the first path
component only if it contains "." or ":" or is "localhost", the same rule
container runtimes use; otherwise it is a Docker Hub namespace and is kept.
*/}}
{{- define "nvml-mock.imageRepository" -}}
{{- $registry := (.context.Values.global | default dict).imageRegistry | default "" | trimSuffix "/" }}
{{- if $registry }}
{{- $parts := splitList "/" .image.repository }}
{{- $host := first $parts }}
{{- if and (gt (len $parts) 1) (or (contains "." $host) (contains ":" $host) (eq "localhost" $host)) }}
{{- $parts = rest $parts }}
{{- end }}
{{- printf "%s/%s" $registry (join "/" $parts) }}
{{- else }}
{{- .image.repository }}
{{- end }}
{{- end }}

{{/*
Pod imagePullSecrets: global.imagePullSecrets followed by imagePullSecrets,
de-duplicated. Entries may be a secret name or a {name: ...} object. Renders
nothing when no secret is configured.
*/}}
{{- define "nvml-mock.imagePullSecrets" -}}
{{- $names := list }}
{{- range concat ((.Values.global | default dict).imagePullSecrets | default list) (.Values.imagePullSecrets | default list) }}
{{- if kindIs "map" . }}
{{- $names = append $names .name }}
{{- else }}
{{- $names = append $names . }}
{{- end }}
{{- end }}
{{- with $names | compact | uniq -}}
imagePullSecrets:
{{- range . }}
  - name: {{ . | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
NRI probe from nri.readinessProbe or nri.livenessProbe. The plugin's port was
named `health` while it ran in its own DaemonSet; that name belongs to the
node agent in the shared pod, so values carried over from 0.4.0 are pointed at
`nri-health`. toString lets numeric ports pass through instead of failing the
string comparison.
*/}}
{{- define "nvml-mock.nriProbe" -}}
{{- $probe := deepCopy . }}
{{- range $handler := list "httpGet" "tcpSocket" }}
{{- if eq (toString (dig $handler "port" "" $probe)) "health" }}
{{- $_ := set (get $probe $handler) "port" "nri-health" }}
{{- end }}
{{- end }}
{{- toYaml $probe }}
{{- end }}

{{/*
Mokka Control Plane resource name (MEP-0001). Distinct from the main
fullname so its Deployment/Service cannot be adopted by the DaemonSet's
selector.
*/}}
{{- define "nvml-mock.controlPlaneName" -}}
{{- $suffix := "-control-plane" -}}
{{- $baseLength := sub 63 (len $suffix) | int -}}
{{- printf "%s%s" ((include "nvml-mock.fullname" .) | trunc $baseLength | trimSuffix "-") $suffix }}
{{- end }}

{{/*
The control plane mutates cluster-scoped state, so its required cluster-scoped
RBAC resources use a fixed identity. The ClusterRoleBinding also serves as the
Helm-owned singleton guard.
*/}}
{{- define "nvml-mock.controlPlaneSingletonName" -}}
control-plane.mokka.nvidia.com
{{- end }}

{{/*
Mokka Control Plane app name — the app.kubernetes.io/name value the
Deployment/Service and their selectors share.
*/}}
{{- define "nvml-mock.controlPlaneAppName" -}}
{{- printf "%s-control-plane" (include "nvml-mock.name" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Mokka Control Plane common labels.
*/}}
{{- define "nvml-mock.controlPlaneLabels" -}}
helm.sh/chart: {{ include "nvml-mock.chart" . }}
{{ include "nvml-mock.controlPlaneSelectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Mokka Control Plane selector labels. Kept distinct from the main selectorLabels
so Kubernetes controllers cannot adopt each other's pods.
*/}}
{{- define "nvml-mock.controlPlaneSelectorLabels" -}}
app.kubernetes.io/name: {{ include "nvml-mock.controlPlaneAppName" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
GPU configuration helper.
Returns the GPU profile configuration YAML content.
Priority: customConfig > profile file lookup > fail with error.

When .Values.gpu.dynamicMetrics.enabled is true, a `dynamic_metrics:`
block is injected under `device_defaults:` in the resulting YAML so that
the mock returns time-varying temperature/power/utilization readings.

Resolved in three layers, highest priority last: chart baseline <
per-profile defaults (each profile's `dynamic_metrics_defaults` key) < user
overrides (.Values.gpu.dynamicMetrics). Per-profile defaults keep the power
base inside each profile's [min_limit_mw, max_limit_mw] envelope so it varies
instead of clamping to a bound.

When .Values.gpu.failureInjection.enabled is true, a `failure:` block is
injected under `device_defaults:` so consumers can test how device-plugin,
GPU operator and monitoring stacks behave when GPUs go lost / fall off
the bus / accumulate uncorrectable ECC errors.

When .Values.gpu.mig.enabled is true, the requested partitioning is checked
against the board's MIG table and written to `device_defaults.mig`.

When .Values.gpu.vgpu.mode is non-empty, `device_defaults.virtualization` is
switched to a vGPU host (`host_vgpu`, with its types and running instances) or
a vGPU guest (`vgpu`, with its guest block).

.Values.driverVersion, .Values.driverBranch and .Values.hic are injected
under `system:`. The driver version has to land in the config rather than
only in DRIVER_VERSION, because the .so ignores that env var whenever a
config file is present — without this overlay an override would move the
node labels but leave nvmlSystemGetDriverVersion, and every version-gated
function with it, on the profile's own version.

Non-empty .Values.gpu.confidentialCompute fields overlay the profile's
`confidential_compute` block.

If no overlay is enabled the base YAML is returned verbatim, which preserves
comments and key order from the profile file.
*/}}
{{- define "nvml-mock.gpuConfig" -}}
{{- $base := include "nvml-mock.gpuConfigBase" . -}}
{{- $dynEnabled := and .Values.gpu.dynamicMetrics .Values.gpu.dynamicMetrics.enabled -}}
{{- $failEnabled := and .Values.gpu.failureInjection .Values.gpu.failureInjection.enabled -}}
{{- $migEnabled := and .Values.gpu.mig .Values.gpu.mig.enabled -}}
{{- $vgpuEnabled := and .Values.gpu.vgpu .Values.gpu.vgpu.mode -}}
{{- $sysEnabled := or .Values.driverVersion .Values.driverBranch .Values.hic -}}
{{- $ccValues := .Values.gpu.confidentialCompute | default (dict) -}}
{{- $ccEnabled := or $ccValues.mode $ccValues.multiGpuMode $ccValues.cpuCaps -}}
{{- if or $dynEnabled $failEnabled $migEnabled $vgpuEnabled $sysEnabled $ccEnabled -}}
{{- $cfg := fromYaml $base -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.gpuConfig: failed to parse base YAML for overlay injection: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- $defaults := get $cfg "device_defaults" | default (dict) -}}
{{- if $dynEnabled -}}
{{- $baseline := dict
      "seed" 0
      "temperature" (dict "base_c" 55 "variance_c" 3 "ramp_c" 15 "ramp_period_sec" 120)
      "power" (dict "base_mw" 250000 "variance_mw" 25000)
      "utilization" (dict "pattern" "burst" "gpu_min" 0 "gpu_max" 100 "memory_min" 0 "memory_max" 100 "burst_period_sec" 30)
-}}
{{- /* Per-profile layer from the config's own dynamic_metrics_defaults key. */ -}}
{{- $profileDyn := get $cfg "dynamic_metrics_defaults" | default (dict) -}}
{{- $userDyn := omit .Values.gpu.dynamicMetrics "enabled" -}}
{{- $effective := mergeOverwrite (deepCopy $baseline) (deepCopy $profileDyn) $userDyn -}}
{{- $_ := set $defaults "dynamic_metrics" $effective -}}
{{- end -}}
{{- if $failEnabled -}}
{{- $_ := set $defaults "failure" (omit .Values.gpu.failureInjection "enabled") -}}
{{- end -}}
{{- if $migEnabled -}}
{{- /*
The partitioning comes from gpuInstances alone. A profile describes the board,
not how an install chose to carve it, so none of them declare a layout, and the
value is folded in before the check because it is the only thing that check can
be satisfied by.

Two refusals, because they are different mistakes. A board whose profile
declares no max_gpu_instances cannot partition at all, and no layout supplied
here changes that. A capable board with no layout would boot MIG-enabled and
unpartitioned, which publishes no GPU resource whatsoever under
migStrategy=single.

The second is counted rather than measured: a layout can be present and still
ask for nothing, as a single entry with count 0 does, and that board comes up in
the same unusable state as one with no layout at all. An entry with no count is
one instance, which is how the engine reads it.
*/ -}}
{{- $mig := get $defaults "mig" | default (dict) -}}
{{- if .Values.gpu.mig.gpuInstances -}}
{{- $_ := set $mig "gpu_instances" .Values.gpu.mig.gpuInstances -}}
{{- end -}}
{{- if not (get $mig "max_gpu_instances") -}}
{{- fail (printf "gpu.mig.enabled is set but profile %q is not a MIG-capable board: it declares no mig.max_gpu_instances" .Values.gpu.profile) -}}
{{- end -}}
{{- /*
A capable board whose table did not come with it boots not MIG-capable and
says nothing about why, which is the one failure mode splitting the table out
of the profile introduces. Here it is the only place that can still tell the
difference, so a partition request against a board the chart has no table for
fails the render instead.
*/ -}}
{{- if and (not .Values.gpu.customConfig) (not (include "nvml-mock.migProfiles" .)) -}}
{{- fail (printf "gpu.mig.enabled is set but the chart ships no MIG profile table for profile %q at profiles/mig/%s.yaml, so the board would come up not MIG-capable" .Values.gpu.profile .Values.gpu.profile) -}}
{{- end -}}
{{- /*
The board's own table, indexed both ways a layout can select a row. A layout
the board cannot satisfy is not a partial layout: the engine creates what
fits, logs the rest and the install still reports success, so the node comes
up short of slices and nothing says why. Everything below is checked against
this table, which is why all of it is skipped for gpu.customConfig, where the
table is the user's and the chart cannot know its rows.

The board's width is the widest row it publishes — the whole-board profile —
and a row's `instances` is how many of that shape the board holds, which is
the memory limit as much as the slice one: an A100 fits seven 1g.5gb but only
four 1g.10gb.
*/ -}}
{{- $rows := get (fromYaml (include "nvml-mock.migProfiles" .)) "supported_profiles" | default list -}}
{{- $byName := dict -}}
{{- $byID := dict -}}
{{- $names := list -}}
{{- $ids := list -}}
{{- $width := 0 -}}
{{- range $row := $rows -}}
{{- $_ := set $byName (get $row "name") $row -}}
{{- $_ := set $byID (get $row "profile_id" | toString) $row -}}
{{- $names = append $names (get $row "name") -}}
{{- $ids = append $ids (get $row "profile_id" | toString) -}}
{{- $width = max $width (get $row "slices" | int) -}}
{{- end -}}
{{- $partitions := 0 -}}
{{- $slices := 0 -}}
{{- range $instance := (get $mig "gpu_instances" | default list) -}}
{{- $count := 1 -}}
{{- if hasKey $instance "count" -}}
{{- $count = get $instance "count" | int -}}
{{- end -}}
{{- $selector := "" -}}
{{- if hasKey $instance "profile" -}}
{{- $selector = printf "profile %q" (get $instance "profile") -}}
{{- else if hasKey $instance "profile_id" -}}
{{- $selector = printf "profile_id %v" (get $instance "profile_id") -}}
{{- end -}}
{{- /*
values.schema.json rejects this too, and rejects it earlier. It is repeated
here because the schema is skippable — `helm install --skip-schema-validation`
is a supported flag, and a user reaching for it to get past an unrelated
complaint would otherwise lose this rule alone, since every other refusal in
this block lives in the template.
*/ -}}
{{- if lt $count 1 -}}
{{- fail (printf "gpu.mig.gpuInstances declares %s with count: %d, which still creates one instance. Drop the entry instead." $selector $count) -}}
{{- end -}}
{{- $partitions = add $partitions $count -}}
{{- if $rows -}}
{{- $offers := "" -}}
{{- $row := dict -}}
{{- if hasKey $instance "profile" -}}
{{- $offers = join ", " $names -}}
{{- $row = get $byName (get $instance "profile") | default dict -}}
{{- else if hasKey $instance "profile_id" -}}
{{- $offers = join ", " $ids -}}
{{- $row = get $byID (get $instance "profile_id" | toString) | default dict -}}
{{- end -}}
{{- if and $selector (not $row) -}}
{{- fail (printf "gpu.mig.gpuInstances declares %s, which board %q does not publish. Its table offers: %s" $selector $.Values.gpu.profile $offers) -}}
{{- end -}}
{{- if $row -}}
{{- if gt $count (get $row "instances" | int) -}}
{{- fail (printf "gpu.mig.gpuInstances asks for %d of %q, but board %q holds %d." $count (get $row "name") $.Values.gpu.profile (get $row "instances" | int)) -}}
{{- end -}}
{{- $slices = add $slices (mul $count (get $row "slices" | int)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (int $partitions) 0 -}}
{{- fail "gpu.mig.enabled is set but gpu.mig.gpuInstances declares no partitions, so the node would come up MIG-enabled with nothing partitioned. Name the layout, e.g. --set gpu.mig.gpuInstances[0].profile=1g.10gb --set gpu.mig.gpuInstances[0].count=7" -}}
{{- end -}}
{{- if gt (int $slices) (int $width) -}}
{{- fail (printf "gpu.mig.gpuInstances asks for %d compute slices, but board %q has %d." (int $slices) $.Values.gpu.profile (int $width)) -}}
{{- end -}}
{{- $_ := set $mig "mode_current" "enabled" -}}
{{- $_ := set $mig "mode_pending" "enabled" -}}
{{- $_ := set $defaults "mig" $mig -}}
{{- end -}}
{{- if $vgpuEnabled -}}
{{- /*
gpu.vgpu.mode names the side of the hypervisor the node plays; the engine's
virtualization.mode names it as NVML does. The engine validates the block, so
nothing here second-guesses a type list.
*/ -}}
{{- $virt := get $defaults "virtualization" | default (dict) -}}
{{- $vgpu := dict -}}
{{- if eq .Values.gpu.vgpu.mode "host" -}}
{{- /*
Presence only: without a type the node agent refuses the config, and an
install that waits for it would time out with no reason given.
*/ -}}
{{- if not .Values.gpu.vgpu.types -}}
{{- fail "gpu.vgpu.mode is host but gpu.vgpu.types declares no vGPU types, so the node agent would refuse the config. Declare the types the host offers; docs/vgpu.md lists the fields." -}}
{{- end -}}
{{- if $migEnabled -}}
{{- fail "gpu.vgpu.mode is host but gpu.mig.enabled is set, so the node agent would refuse the config: MIG-backed vGPU is not simulated. Leave MIG off on a vGPU host." -}}
{{- end -}}
{{- $_ := set $virt "mode" "host_vgpu" -}}
{{- $_ := set $virt "host_vgpu_mode" .Values.gpu.vgpu.hostVgpuMode -}}
{{- $_ := set $vgpu "types" (.Values.gpu.vgpu.types | default list) -}}
{{- $_ := set $vgpu "instances" (.Values.gpu.vgpu.instances | default list) -}}
{{- with .Values.gpu.vgpu.scheduler -}}
{{- $_ := set $vgpu "scheduler" . -}}
{{- end -}}
{{- if .Values.gpu.vgpu.heterogeneousMode -}}
{{- $_ := set $vgpu "heterogeneous_mode" true -}}
{{- end -}}
{{- with .Values.gpu.vgpu.capabilities -}}
{{- $_ := set $vgpu "capabilities" . -}}
{{- end -}}
{{- else -}}
{{- $_ := set $virt "mode" "vgpu" -}}
{{- /*
The engine refuses host types or instances under mode vgpu, so a profile's own
vgpu block never survives into a guest render, even when no guest fields are
set.

The engine treats a present guest block as a claim about the host driver and
requires its fields, so an empty one would fail the node agent at startup
where an absent one loads as a guest that knows nothing about its host.
*/ -}}
{{- $_ := unset $virt "vgpu" -}}
{{- with .Values.gpu.vgpu.guest -}}
{{- $_ := set $vgpu "guest" . -}}
{{- end -}}
{{- end -}}
{{- if $vgpu -}}
{{- $_ := set $virt "vgpu" $vgpu -}}
{{- end -}}
{{- $_ := set $defaults "virtualization" $virt -}}
{{- end -}}
{{- if $sysEnabled -}}
{{- $system := get $cfg "system" | default (dict) -}}
{{- if .Values.driverVersion -}}
{{- $_ := set $system "driver_version" .Values.driverVersion -}}
{{- end -}}
{{- if .Values.driverBranch -}}
{{- $_ := set $system "driver_branch" .Values.driverBranch -}}
{{- end -}}
{{- if .Values.hic -}}
{{- $entries := list -}}
{{- range $i, $entry := .Values.hic -}}
{{- /* hasKey, not default: default treats an explicit id 0 as unset. */ -}}
{{- $id := $i -}}
{{- if hasKey $entry "id" -}}
{{- $id = $entry.id -}}
{{- end -}}
{{- $entries = append $entries (dict "id" $id "firmware_version" $entry.firmwareVersion) -}}
{{- end -}}
{{- $_ := set $system "hic" $entries -}}
{{- end -}}
{{- $_ := set $cfg "system" $system -}}
{{- end -}}
{{- if $ccEnabled -}}
{{- /*
Confidential Computing is one switch per node, so it is the profile's top-level
confidential_compute block rather than anything under device_defaults. The
engine refuses a block the GPUs cannot honour; it checks every GPU's merged
architecture, which a gpu.customConfig with per-device overrides makes
impossible to judge from device_defaults here.
*/ -}}
{{- $cc := get $cfg "confidential_compute" | default (dict) -}}
{{- with $ccValues.mode -}}{{- $_ := set $cc "mode" . -}}{{- end -}}
{{- with $ccValues.multiGpuMode -}}{{- $_ := set $cc "multi_gpu_mode" . -}}{{- end -}}
{{- with $ccValues.cpuCaps -}}{{- $_ := set $cc "cpu_caps" . -}}{{- end -}}
{{- $_ := set $cfg "confidential_compute" $cc -}}
{{- end -}}
{{- if $defaults -}}
{{- $_ := set $cfg "device_defaults" $defaults -}}
{{- end -}}
{{- /* Drop the Helm-only key now it's folded into dynamic_metrics. */ -}}
{{- $_ := unset $cfg "dynamic_metrics_defaults" -}}
{{- toYaml $cfg -}}
{{- else -}}
{{- $base -}}
{{- end -}}
{{- end }}

{{/*
The selected board's MIG partition table, or "" when the chart does not own
one. Empty is the answer for a board that ships no table (l40s, t4 — not
MIG-capable silicon) and for gpu.customConfig, where the config is the user's
and so is any table in it: mounting a table beside an inline one makes the
engine refuse the load, because a board's table has exactly one home.

Everything the table needs — the ConfigMap, the volume, the mount and
MOCK_MIG_PROFILES_CONFIG — is gated on this one value, so the four cannot
disagree about whether a table is present.
*/}}
{{- define "nvml-mock.migProfiles" -}}
{{- if not .Values.gpu.customConfig -}}
{{- .Files.Get (printf "profiles/mig/%s.yaml" .Values.gpu.profile) -}}
{{- end -}}
{{- end }}

{{/*
Internal: return the raw base GPU config (customConfig or profile file),
without any dynamic-metrics overlay. Kept as its own helper so the main
gpuConfig template can either return this verbatim (preserving comments
and key order) or round-trip it through fromYaml/toYaml for overlays.
*/}}
{{- define "nvml-mock.gpuConfigBase" -}}
{{- if .Values.gpu.customConfig }}
{{- .Values.gpu.customConfig }}
{{- else -}}
{{- $profilePath := printf "profiles/%s.yaml" .Values.gpu.profile -}}
{{- $content := .Files.Get $profilePath -}}
{{- if not $content -}}
{{- $available := list -}}
{{- range $path, $_ := .Files.Glob "profiles/*.yaml" -}}
{{- $available = append $available ($path | base | trimSuffix ".yaml") -}}
{{- end -}}
{{- fail (printf "Unknown GPU profile %q: %s not found in chart. Available profiles: %s. Or set gpu.customConfig with inline YAML." .Values.gpu.profile $profilePath (join ", " ($available | sortAlpha))) -}}
{{- end -}}
{{- $content -}}
{{- end -}}
{{- end }}

{{/*
Return "true" when the rendered GPU config enables InfiniBand.
The chart uses the same config content that is mounted into the pod, so built-in
profiles and gpu.customConfig follow one source of truth. Only the infiniband
block counts: NIC slots (MEP-0016) are resolved but not rendered until the ib
simulator renders them (#1355). The NIC declaration is still checked first, so
a mistake the chart can see fails the render before any gate is computed.
*/}}
{{- define "nvml-mock.infinibandEnabled" -}}
{{- $_ := include "nvml-mock.nodeConfig" . -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.infinibandEnabled: failed to parse GPU config: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- $ib := get $cfg "infiniband" | default (dict) -}}
{{- if and (kindIs "map" $ib) (eq (toString (get $ib "enabled")) "true") -}}
true
{{- else -}}
false
{{- end -}}
{{- end }}

{{/*
The node's NIC slots (MEP-0016), as YAML under "slots": nics.slots from values
when set, otherwise the GPU profile's.
*/}}
{{- define "nvml-mock.nicSlots" -}}
{{- $nics := .Values.nics | default dict -}}
{{- if $nics.slots -}}
{{- toYaml (dict "slots" $nics.slots) -}}
{{- else -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.nicSlots: failed to parse GPU config: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- toYaml (dict "slots" (dig "nics" "slots" list $cfg)) -}}
{{- end -}}
{{- end }}

{{/*
Each NIC slot's profile and the configuration nics.configurations selects for
it, as YAML under "slots"; an empty configuration means the profile's default.
The node agent selects the same way. A choice naming a slot the node doesn't
have, or a slot another choice already names, fails the render.
*/}}
{{- define "nvml-mock.nicSelection" -}}
{{- $nics := .Values.nics | default dict -}}
{{- $slots := get (fromYaml (include "nvml-mock.nicSlots" .)) "slots" | default list -}}
{{- $names := list -}}
{{- range $s := $slots -}}
{{- $names = append $names $s.slot -}}
{{- end -}}
{{- $chosen := dict -}}
{{- range $i, $c := $nics.configurations -}}
{{- range $name := $c.slots | default list -}}
{{- if and $names (not (has $name $names)) -}}
{{- fail (printf "nics.configurations[%d] names NIC slot %q, which the node doesn't have. NIC slots: %s" $i $name (join ", " $names)) -}}
{{- end -}}
{{- if hasKey $chosen $name -}}
{{- fail (printf "nics.configurations[%d] names NIC slot %s, which nics.configurations[%d] already names" $i $name (get (get $chosen $name) "choice")) -}}
{{- end -}}
{{- $_ := set $chosen $name (dict "choice" $i "configuration" $c.configuration) -}}
{{- end -}}
{{- end -}}
{{- $selected := list -}}
{{- range $s := $slots -}}
{{- $sel := dict "slot" $s.slot "profile" $s.profile "configuration" "" -}}
{{- with get $chosen $s.slot -}}
{{- $_ := set $sel "configuration" .configuration -}}
{{- $_ := set $sel "choice" .choice -}}
{{- end -}}
{{- $selected = append $selected $sel -}}
{{- end -}}
{{- toYaml (dict "slots" $selected) -}}
{{- end }}

{{/*
Every NIC profile a slot may name, as YAML keyed by name: the chart's nics/
files and nics.customProfiles. A custom profile can't reuse a shipped name, as
an SNICProfile object couldn't in control-plane mode.
*/}}
{{- define "nvml-mock.nicProfiles" -}}
{{- $nics := .Values.nics | default dict -}}
{{- $profiles := dict -}}
{{- range $path, $_ := .Files.Glob "profiles/nics/*.yaml" -}}
{{- $p := $.Files.Get $path | fromYaml -}}
{{- $_ := set $profiles $p.metadata.name $p -}}
{{- end -}}
{{- range $p := $nics.customProfiles -}}
{{- if hasKey $profiles $p.metadata.name -}}
{{- fail (printf "nics.customProfiles: %q is a NIC profile the chart ships; give the custom profile a name of its own" $p.metadata.name) -}}
{{- end -}}
{{- $configurations := list -}}
{{- range $c := dig "spec" "configurations" list $p -}}
{{- $configurations = append $configurations $c.name -}}
{{- end -}}
{{- $default := dig "spec" "defaultConfiguration" "" $p -}}
{{- if not (has $default $configurations) -}}
{{- fail (printf "nics.customProfiles: %s's defaultConfiguration %q is not one of its configurations: %s" $p.metadata.name $default (join ", " $configurations)) -}}
{{- end -}}
{{- $_ := set $profiles $p.metadata.name $p -}}
{{- end -}}
{{- toYaml $profiles -}}
{{- end }}

{{/*
The NIC part of the node agent's config document, as YAML: nic_profiles, the
NIC profiles the slots name, nic_configurations, the configuration choices,
and nic_host_bindings, the host NICs that fill slots (nics.hostNICs). Empty
for a node without NIC slots. A slot naming a profile the
chart doesn't have, or a choice of a configuration its profile doesn't have,
fails the render with the ones it does.
*/}}
{{- define "nvml-mock.nicConfig" -}}
{{- $nics := .Values.nics | default dict -}}
{{- $slots := get (fromYaml (include "nvml-mock.nicSelection" .)) "slots" | default list -}}
{{- if $slots -}}
{{- $available := fromYaml (include "nvml-mock.nicProfiles" .) -}}
{{- $names := list -}}
{{- range $s := $slots -}}
{{- if not (hasKey $available $s.profile) -}}
{{- fail (printf "NIC slot %s names unknown NIC profile %q. Available NIC profiles: %s. Or add it to nics.customProfiles." $s.slot $s.profile (join ", " (keys $available | sortAlpha))) -}}
{{- end -}}
{{- if $s.configuration -}}
{{- $configurations := list -}}
{{- range $c := dig "spec" "configurations" list (get $available $s.profile) -}}
{{- $configurations = append $configurations $c.name -}}
{{- end -}}
{{- if not (has $s.configuration $configurations) -}}
{{- fail (printf "nics.configurations[%d]: NIC slot %s's profile %s has no configuration %q. Configurations: %s" (int $s.choice) $s.slot $s.profile $s.configuration (join ", " $configurations)) -}}
{{- end -}}
{{- end -}}
{{- $names = append $names $s.profile -}}
{{- end -}}
{{- $profiles := list -}}
{{- range $name := $names | uniq | sortAlpha -}}
{{- $profiles = append $profiles (get $available $name) -}}
{{- end -}}
{{- $doc := dict "nic_profiles" $profiles "nic_configurations" ($nics.configurations | default list) -}}
{{- if $nics.hostNICs -}}
{{- $slotNames := list -}}
{{- range $s := $slots -}}
{{- $slotNames = append $slotNames $s.slot -}}
{{- end -}}
{{- $bound := dict -}}
{{- range $i, $b := $nics.hostNICs -}}
{{- if not (has $b.slot $slotNames) -}}
{{- fail (printf "nics.hostNICs[%d]: the node has no NIC slot %q. Slots: %s" $i $b.slot (join ", " ($slotNames | uniq | sortAlpha))) -}}
{{- end -}}
{{- if hasKey $bound $b.slot -}}
{{- fail (printf "nics.hostNICs[%d] binds NIC slot %s, which nics.hostNICs[%d] already binds" $i $b.slot (get $bound $b.slot)) -}}
{{- end -}}
{{- $_ := set $bound $b.slot $i -}}
{{- end -}}
{{- $_ := set $doc "nic_host_bindings" $nics.hostNICs -}}
{{- end -}}
{{- toYaml $doc -}}
{{- else if $nics.configurations -}}
{{- fail "nics.configurations is set, but the node has no NIC slots: the GPU profile declares none and nics.slots is empty" -}}
{{- else if $nics.hostNICs -}}
{{- fail "nics.hostNICs is set, but the node has no NIC slots: the GPU profile declares none and nics.slots is empty" -}}
{{- end -}}
{{- end }}

{{/*
The node agent's config document: the GPU config, then the NIC part. The GPU
config stays as written unless values change its NIC part: nics.slots
replaces the profile's NIC tree, its slots, root ports and GPU parents, which
name each other's addresses, so they are replaced together; nics.rdma is
merged over the profile's software.rdma, field by field.
*/}}
{{- define "nvml-mock.nodeConfig" -}}
{{- $nics := .Values.nics | default dict -}}
{{- if and (or $nics.rootPorts $nics.gpuParents) (not $nics.slots) -}}
{{- fail "nics.rootPorts and nics.gpuParents place the root ports and GPUs for nics.slots; set nics.slots too, or leave them empty to keep the GPU profile's" -}}
{{- end -}}
{{- /* Converting the document to a map keeps the last of a repeated key, so a repeated top-level NIC key would be dropped silently. GPU overlays convert it, so the raw profile is checked. */ -}}
{{- $base := include "nvml-mock.gpuConfigBase" . -}}
{{- range $key := list "nics" "software" -}}
{{- if gt (len (regexFindAll (printf "(?m)^%s:" $key) $base -1)) 1 -}}
{{- fail (printf "the GPU profile document repeats the top-level key %q; merge the two" $key) -}}
{{- end -}}
{{- end -}}
{{- /* The chart writes these two keys from values; one in the document too would appear twice, as in a rendered config passed back as gpu.customConfig. */ -}}
{{- range $key := list "nic_profiles" "nic_configurations" -}}
{{- if regexMatch (printf "(?m)^%s:" $key) $base -}}
{{- fail (printf "the GPU profile document sets the top-level key %q, which the chart writes from values; set NIC profiles in nics.customProfiles and configuration choices in nics.configurations instead" $key) -}}
{{- end -}}
{{- end -}}
{{- $nic := include "nvml-mock.nicConfig" . -}}
{{- if not $nic -}}
{{- include "nvml-mock.gpuConfig" . -}}
{{- else if or $nics.slots $nics.rdma -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if $nics.slots -}}
{{- $tree := dict "slots" $nics.slots -}}
{{- with $nics.rootPorts }}{{ $_ := set $tree "rootPorts" . }}{{ end -}}
{{- with $nics.gpuParents }}{{ $_ := set $tree "gpuParents" . }}{{ end -}}
{{- $_ := set $cfg "nics" $tree -}}
{{- end -}}
{{- if $nics.rdma -}}
{{- $software := get $cfg "software" | default dict -}}
{{- $rdma := deepCopy (get $software "rdma" | default dict) -}}
{{- range $k, $v := $nics.rdma }}{{ $_ := set $rdma $k $v }}{{ end -}}
{{- $_ := set $software "rdma" $rdma -}}
{{- $_ := set $cfg "software" $software -}}
{{- end -}}
{{- toYaml (mergeOverwrite $cfg (fromYaml $nic)) -}}
{{- else -}}
{{- include "nvml-mock.gpuConfig" . | trimSuffix "\n" }}
{{ $nic }}
{{- end -}}
{{- end }}

{{/*
Return "true" when the GPU profile's NVLink domain spans nodes
(nvlink.multi_node, such as gb200 and gb300). Only such nodes run IMEX, so only
they get the IMEX binaries. Reads the same config the node agent stages from.
*/}}
{{- define "nvml-mock.multiNodeNVLink" -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.multiNodeNVLink: failed to parse GPU config: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- $nvlink := get $cfg "nvlink" | default (dict) -}}
{{- if and (kindIs "map" $nvlink) (eq (toString (get $nvlink "multi_node")) "true") -}}
true
{{- else -}}
false
{{- end -}}
{{- end }}

{{/*
Return "true" when the fake nvidia-fabricmanager daemon should run.
Single source of truth is the GPU profile. Every NVSwitch-based platform runs
a fabric manager on real hardware (A100/H100/B200 8-GPU baseboards via the
legacy nv-fabricmanager daemon; GB200/GB300 NVL racks via NMX-C/NMX-T), so the
daemon must run whenever the profile declares NVSwitches (nvlink.switches).
Hopper+/NVL profiles additionally set device_defaults.fabric.state: auto to
couple each GPU's GpuFabricInfo registration to the readiness marker; A100
(Ampere) has NVSwitches but no GpuFabricInfo API, so it runs the daemon
without an auto state. Standalone B200 and L40S/T4 declare no NVSwitches and
do not start the daemon (negative controls).

fabricmanager.enabled is a tri-state override: leave it empty/unset to derive
from the profile (the normal path, so CI/users never restate per-profile
facts); set it to true/false to force the daemon on or off regardless of
profile (e.g. a custom config, or disabling it on an auto profile).
*/}}
{{- define "nvml-mock.fabricmanagerEnabled" -}}
{{- $fm := .Values.fabricmanager | default dict -}}
{{- $override := get $fm "enabled" -}}
{{- if and (not (kindIs "invalid" $override)) (ne (toString $override) "") -}}
{{- $s := toString $override -}}
{{- if not (has $s (list "true" "false")) -}}
{{- fail (printf "fabricmanager.enabled must be true or false (got %q)" $s) -}}
{{- end -}}
{{- ternary "true" "false" (eq $s "true") -}}
{{- else -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.fabricmanagerEnabled: failed to parse GPU config: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- $dd := get $cfg "device_defaults" | default (dict) -}}
{{- $fabric := dict -}}
{{- if kindIs "map" $dd -}}{{- $fabric = get $dd "fabric" | default (dict) -}}{{- end -}}
{{- $state := "" -}}
{{- if kindIs "map" $fabric -}}{{- $state = get $fabric "state" | default "" | toString -}}{{- end -}}
{{- $autoState := eq (lower $state) "auto" -}}
{{- $nvlink := dict -}}
{{- if kindIs "map" $cfg -}}{{- $nvlink = get $cfg "nvlink" | default (dict) -}}{{- end -}}
{{- $switches := list -}}
{{- if kindIs "map" $nvlink -}}{{- $switches = get $nvlink "switches" | default (list) -}}{{- end -}}
{{- $hasSwitches := gt (len $switches) 0 -}}
{{- ternary "true" "false" (or $autoState $hasSwitches) -}}
{{- end -}}
{{- end }}

{{/*
Resolve the effective GPU count.
Single source of truth is the GPU profile: the length of its `devices:` list
(t4 -> 4, the NVSwitch baseboards/NVL slices -> 8). The engine mirrors this
(config.go defaults NumDevices to len(devices)). gpu.count is an override:
leave it empty/unset to use the profile's device count (the normal path, so
CI/users never restate a per-profile fact); set it to a positive integer to
force a smaller slice regardless of profile. The node agent caps the effective
count to the profile device count at runtime and warns when it has to.
*/}}
{{- define "nvml-mock.gpuCount" -}}
{{- $count := .Values.gpu.count -}}
{{- if and (not (kindIs "invalid" $count)) (ne (toString $count) "") -}}
{{- $count -}}
{{- else -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- if hasKey $cfg "Error" -}}
{{- fail (printf "nvml-mock.gpuCount: failed to parse GPU config: %s" (get $cfg "Error")) -}}
{{- end -}}
{{- $devices := get $cfg "devices" | default (list) -}}
{{- if gt (len $devices) 0 -}}
{{- len $devices -}}
{{- else -}}
8
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Resolve the effective MOCK_IB tier: one of "off", "sysfs", or "full".
Honors an explicit .Values.infiniband.mockTier override (validated here so a
typo fails the render, not silently disables IB); when empty/unset it derives
from the profile — "full" when InfiniBand is enabled, "sysfs" otherwise.
Non-IB profiles use "sysfs" (not "off") so the libibmocksys redirect stays
active and masks any real InfiniBand the host exposes (e.g. a CI runner with
mlx5 hardware), matching the 0 HCAs the ibstat e2e check expects there.
*/}}
{{- define "nvml-mock.mockIBTier" -}}
{{- $ib := .Values.infiniband | default dict -}}
{{- $override := get $ib "mockTier" | default "" | toString -}}
{{- if $override -}}
{{- if not (has $override (list "off" "sysfs" "full")) -}}
{{- fail (printf "infiniband.mockTier must be one of off, sysfs, full (got %q)" $override) -}}
{{- end -}}
{{- $override -}}
{{- else -}}
{{- ternary "full" "sysfs" (eq (include "nvml-mock.infinibandEnabled" .) "true") -}}
{{- end -}}
{{- end }}

{{/*
Driver version helper.
Returns the user-provided driverVersion, otherwise reads system.driver_version
from the resolved GPU config (customConfig or the selected profile file) so the
profile stays the single source of truth — the DRIVER_VERSION env (which names
the on-disk libnvidia-ml.so.<ver> the gpudriver simulator stages) never drifts from the
driver_version the engine reports via NVML. Fails if neither is set.
*/}}
{{- define "nvml-mock.driverVersion" -}}
{{- if .Values.driverVersion -}}
{{- .Values.driverVersion -}}
{{- else -}}
{{- $cfg := fromYaml (include "nvml-mock.gpuConfig" .) -}}
{{- $dv := dig "system" "driver_version" "" $cfg -}}
{{- if $dv -}}
{{- $dv -}}
{{- else -}}
{{- fail (printf "GPU config for profile %q has no system.driver_version; set .Values.driverVersion explicitly." .Values.gpu.profile) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Pass every string key and value of the map .value through tpl against
.context, rewriting .value in place; callers hand in a deepCopy so .Values is
left alone. Each string is evaluated on its own, so an evaluated value holding
quotes or newlines cannot corrupt the document, as it would if the whole
object were serialized first and templated afterwards. Other values are not
re-encoded, which keeps their types and --set int64 values exact.
*/}}
{{- define "nvml-mock.tplInPlace" -}}
{{- $map := .value -}}
{{- $context := .context -}}
{{- range $key, $item := $map -}}
{{- if kindIs "string" $item -}}
{{- $item = tpl $item $context -}}
{{- else if kindIs "map" $item -}}
{{- $_ := include "nvml-mock.tplInPlace" (dict "value" $item "context" $context) -}}
{{- else if kindIs "slice" $item -}}
{{- $items := list -}}
{{- range $element := $item -}}
{{- $holder := dict "element" $element -}}
{{- $_ := include "nvml-mock.tplInPlace" (dict "value" $holder "context" $context) -}}
{{- $items = append $items $holder.element -}}
{{- end -}}
{{- $item = $items -}}
{{- end -}}
{{- $renderedKey := tpl $key $context -}}
{{- if ne $renderedKey $key -}}
{{- $_ := unset $map $key -}}
{{- end -}}
{{- $_ := set $map $renderedKey $item -}}
{{- end -}}
{{- end }}

{{/*
Feature gate overrides as the comma-separated Name=true|false value of
--feature-gates, sorted by name. Empty when no gate is set, so callers can
omit the flag and let every gate keep its default.
*/}}
{{- define "nvml-mock.featureGates" -}}
{{- $pairs := list -}}
{{- range $name, $enabled := .Values.featureGates -}}
{{- $pairs = append $pairs (printf "%s=%t" $name $enabled) -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end }}

{{/*
"true" while the NodeNetworkSurfaces gate is on, empty while it is off. A gate
set by name wins over AllBeta; with neither, the gate keeps its Beta default,
on. Keep in step with internal/features.
*/}}
{{- define "nvml-mock.nodeNetworkSurfaces" -}}
{{- $gates := .Values.featureGates | default dict -}}
{{- $on := true -}}
{{- if hasKey $gates "NodeNetworkSurfaces" -}}
{{- $on = eq (toString (get $gates "NodeNetworkSurfaces")) "true" -}}
{{- else if hasKey $gates "AllBeta" -}}
{{- $on = eq (toString (get $gates "AllBeta")) "true" -}}
{{- end -}}
{{- if $on -}}true{{- end -}}
{{- end }}

{{/*
"true" where the NRI plugin serves the merged /sys: the NodeNetworkSurfaces
gate is on and the node's profile, or nics.slots, declares NIC slots. On a
GPU-only node the gate changes nothing, so the plugin gets neither the node's
network devices nor --node-sysfs-path there. Keep in step with the node
agent's rule for the network surfaces.
*/}}
{{- define "nvml-mock.mergedSys" -}}
{{- if include "nvml-mock.nodeNetworkSurfaces" . -}}
{{- if get (fromYaml (include "nvml-mock.nicSlots" .)) "slots" -}}true{{- end -}}
{{- end -}}
{{- end }}

{{- define "nvml-mock.kwokControlPlaneURL" -}}
{{- $client := (.Values.kwok.dataPlane | default dict).controlPlane | default dict -}}
{{- $client.url | default (printf "http://%s:%v" (include "nvml-mock.controlPlaneName" .) .Values.controlPlane.service.port) -}}
{{- end -}}

{{/* TODO(#1331): Use the StatefulSet ordinal to name the sole replica until the chart supports multiple replicas. */}}
{{- define "nvml-mock.kwokDataPlaneName" -}}mokka-kwok-data-plane{{- end -}}

{{/* Kubernetes ORs required terms. Append the exclusion to each nonempty term.
An explicitly empty term or term list matches no nodes and must stay empty. */}}
{{- define "nvml-mock.realNodeAffinity" -}}
{{- $affinity := deepCopy (.affinity | default dict) -}}
{{- if .excludeKWOK -}}
  {{- $node := get $affinity "nodeAffinity" | default dict -}}
  {{- $required := get $node "requiredDuringSchedulingIgnoredDuringExecution" | default dict -}}
  {{- $exclude := dict "key" "mokka.nvidia.com/node-type" "operator" "NotIn" "values" (list "KWOK") -}}
  {{- if hasKey $node "requiredDuringSchedulingIgnoredDuringExecution" -}}
    {{- range $term := $required.nodeSelectorTerms -}}
      {{- if or $term.matchFields $term.matchExpressions -}}
        {{- $_ := set $term "matchExpressions" (append ($term.matchExpressions | default list) $exclude) -}}
      {{- end -}}
    {{- end -}}
  {{- else -}}
    {{- $_ := set $required "nodeSelectorTerms" (list (dict "matchExpressions" (list $exclude))) -}}
  {{- end -}}
  {{- $_ := set $node "requiredDuringSchedulingIgnoredDuringExecution" $required -}}
  {{- $_ := set $affinity "nodeAffinity" $node -}}
{{- end -}}
{{- if $affinity -}}{{ toYaml $affinity }}{{- end -}}
{{- end -}}
