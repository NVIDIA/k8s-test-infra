// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package hack

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The stand-ins for git, docker and cosign append their argv to $RA_CALLS and
// answer from files under $RA_FIXTURES. A missing fixture is a lookup that
// fails, the way the real tool fails on an unknown object, ref or signature.
var releaseAssetsStubs = map[string]string{
	// git cat-file -e <object>: succeeds when the object is listed in git-objects.
	"git": `#!/bin/sh
printf 'git %s\n' "$*" >> "$RA_CALLS"
[ "$1 $2" = "cat-file -e" ] || exit 2
grep -qxF "$3" "$RA_FIXTURES/git-objects"
`,
	// docker buildx version (the preflight), and
	// docker buildx imagetools inspect --format '{{json .Manifest}}' <ref>.
	"docker": `#!/bin/sh
printf 'docker %s\n' "$*" >> "$RA_CALLS"
[ "$1 $2" = "buildx version" ] && exit 0
for arg; do ref=$arg; done
f="$RA_FIXTURES/docker/$(printf '%s' "$ref" | tr '/:@' '___')"
[ -f "$f" ] || { echo "ERROR: $ref: not found" >&2; exit 1; }
exec cat "$f"
`,
	// cosign verify-attestation ... <ref>: prints the envelopes recorded for
	// the ref, and fails like a signature from the wrong identity without one.
	// A ref with a cosign-flaky file fails once first, as a short registry read
	// that returned only the signature bundle did.
	"cosign": `#!/bin/sh
printf 'cosign %s\n' "$*" >> "$RA_CALLS"
for arg; do ref=$arg; done
flaky="$RA_FIXTURES/cosign-flaky/$(printf '%s' "$ref" | tr '/:@' '___')"
if [ -f "$flaky" ]; then
  rm -f "$flaky"
  echo "Error: none of the attestations matched the predicate type: spdxjson, found: https://sigstore.dev/cosign/sign/v1" >&2
  exit 1
fi
f="$RA_FIXTURES/cosign/$(printf '%s' "$ref" | tr '/:@' '___')"
if [ ! -f "$f" ]; then
  echo "Error: no matching attestations: none of the expected identities matched" >&2
  exit 1
fi
echo "Verification for $ref --" >&2
exec cat "$f"
`,
}

// spdxDoc is a minimal SPDX document, distinct per name and creation time.
func spdxDoc(name, created string) map[string]any {
	return map[string]any{
		"spdxVersion":  "SPDX-2.3",
		"name":         name,
		"creationInfo": map[string]any{"created": created},
		"packages":     []any{map[string]any{"name": "pkg-of-" + name}},
	}
}

// envelope renders one line of `cosign verify-attestation` stdout: a DSSE
// envelope whose payload is an in-toto statement with the given predicate.
func envelope(t *testing.T, predicateType string, predicate map[string]any) string {
	t.Helper()

	statement, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v0.1",
		"predicateType": predicateType,
		"subject":       []any{map[string]any{"name": "subject", "digest": map[string]string{"sha256": "0"}}},
		"predicate":     predicate,
	})
	require.NoError(t, err)
	line, err := json.Marshal(map[string]any{
		"payloadType": "application/vnd.in-toto+json",
		"payload":     base64.StdEncoding.EncodeToString(statement),
		"signatures":  []any{map[string]string{"keyid": "", "sig": "c2ln"}},
	})
	require.NoError(t, err)
	return string(line) + "\n"
}

type releaseAssetsFixture struct {
	objects      []string          // git objects that exist
	images       map[string]string // image ref -> imagetools JSON; absent does not resolve
	attestations map[string]string // subject ref -> verify-attestation stdout; absent fails
	flaky        []string          // subject refs whose first verification fails
}

// TestReleaseAssets pins hack/release-assets.sh: it writes one SBOM per image
// whose publish workflow is in the tag (one per platform for the control
// plane), taken from the attestation that workflow signed, plus checksums.txt
// over them; and it writes nothing at all when any of them cannot be had.
func TestReleaseAssets(t *testing.T) {
	t.Parallel()
	requireJQ(t)

	script := filepath.Join(repoRoot(t), "hack", "release-assets.sh")
	usage := "usage: " + script + " X.Y.Z OUTDIR (the release version without the leading v, e.g. 0.9.0, and a directory that does not exist yet)\n"

	const (
		nvml     = "ghcr.io/nvidia/nvml-mock"
		cp       = "ghcr.io/nvidia/mokka-control-plane"
		kwok     = "ghcr.io/nvidia/mokka-kwok"
		nvmlDig  = "sha256:nvmlindex"
		cpDig    = "sha256:cpindex"
		cpAmd64  = "sha256:cpamd64"
		cpArm64  = "sha256:cparm64"
		kwokDig  = "sha256:kwokindex"
		spdx     = "https://spdx.dev/Document"
		identity = "https://github.com/NVIDIA/k8s-test-infra/.github/workflows/"
		issuer   = " --certificate-oidc-issuer https://token.actions.githubusercontent.com "
		workflow = "refs/tags/v0.9.0:.github/workflows/"
	)

	sboms := map[string]map[string]any{
		"nvml-mock-0.9.0.sbom.spdx.json":                       spdxDoc(nvml, "2026-12-10T10:00:00Z"),
		"mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json": spdxDoc(cp+"-amd64", "2026-12-10T10:01:00Z"),
		"mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json": spdxDoc(cp+"-arm64", "2026-12-10T10:02:00Z"),
		"mokka-kwok-0.9.0.sbom.spdx.json":                      spdxDoc(kwok, "2026-12-10T10:03:00Z"),
	}

	base := func(t *testing.T) releaseAssetsFixture {
		return releaseAssetsFixture{
			objects: []string{
				"refs/tags/v0.9.0^{commit}",
				workflow + "nvml-mock-publish.yaml",
				workflow + "mokka-control-plane-publish.yaml",
				workflow + "mokka-kwok-publish.yaml",
			},
			images: map[string]string{
				nvml + ":0.9.0": imageIndex(t, nvmlDig, map[string]string{"amd64": "sha256:nvmlamd64", "arm64": "sha256:nvmlarm64"}),
				cp + ":0.9.0":   imageIndex(t, cpDig, map[string]string{"amd64": cpAmd64, "arm64": cpArm64}),
				kwok + ":0.9.0": imageIndex(t, kwokDig, map[string]string{"amd64": "sha256:kwokamd64", "arm64": "sha256:kwokarm64"}),
			},
			attestations: map[string]string{
				// cosign also prints envelopes it verified of another type when
				// asked loosely; only the SPDX statement may become the file.
				nvml + "@" + nvmlDig: envelope(t, spdx, sboms["nvml-mock-0.9.0.sbom.spdx.json"]),
				cp + "@" + cpAmd64:   envelope(t, spdx, sboms["mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json"]),
				cp + "@" + cpArm64:   envelope(t, spdx, sboms["mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json"]),
				kwok + "@" + kwokDig: envelope(t, spdx, sboms["mokka-kwok-0.9.0.sbom.spdx.json"]),
			},
		}
	}

	gitObject := func(object string) string { return "git cat-file -e " + object }
	inspect := func(ref string) string {
		return "docker buildx imagetools inspect --format {{json .Manifest}} " + ref
	}
	attest := func(w, ref string) string {
		return "cosign verify-attestation --type spdxjson --certificate-identity " + identity + w + "@refs/tags/v0.9.0" + issuer + ref
	}
	allCalls := []string{
		"docker buildx version",
		gitObject("refs/tags/v0.9.0^{commit}"),
		gitObject(workflow + "nvml-mock-publish.yaml"),
		inspect(nvml + ":0.9.0"),
		attest("nvml-mock-publish.yaml", nvml+"@"+nvmlDig),
		gitObject(workflow + "mokka-control-plane-publish.yaml"),
		inspect(cp + ":0.9.0"),
		attest("mokka-control-plane-publish.yaml", cp+"@"+cpAmd64),
		attest("mokka-control-plane-publish.yaml", cp+"@"+cpArm64),
		gitObject(workflow + "mokka-kwok-publish.yaml"),
		inspect(kwok + ":0.9.0"),
		attest("mokka-kwok-publish.yaml", kwok+"@"+kwokDig),
	}
	okLines := []string{
		"ok: nvml-mock-0.9.0.sbom.spdx.json from ghcr.io/nvidia/nvml-mock@sha256:nvmlindex, attested by nvml-mock-publish.yaml",
		"ok: mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json from ghcr.io/nvidia/mokka-control-plane@sha256:cpamd64, attested by mokka-control-plane-publish.yaml",
		"ok: mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json from ghcr.io/nvidia/mokka-control-plane@sha256:cparm64, attested by mokka-control-plane-publish.yaml",
		"ok: mokka-kwok-0.9.0.sbom.spdx.json from ghcr.io/nvidia/mokka-kwok@sha256:kwokindex, attested by mokka-kwok-publish.yaml",
	}
	// lines is the expected stdout: okLines with each line named in replace
	// swapped for its replacement (an empty one drops the line), then tail.
	lines := func(replace map[string]string, tail ...string) string {
		out := []string{}
		for _, line := range okLines {
			if r, ok := replace[line]; ok {
				if r == "" {
					continue
				}
				line = r
			}
			out = append(out, line)
		}
		return strings.Join(append(out, tail...), "\n") + "\n"
	}

	for _, tc := range []releaseAssetsCase{
		{
			name: "every image published",
			stdout: func(out string) string {
				return lines(nil, "summary: 4 SBOMs and checksums.txt written to "+out+" for v0.9.0")
			},
			calls: allCalls,
			files: sboms,
		},
		{
			// v0.8.0 was tagged before mokka-kwok-publish.yaml existed: its
			// release needs no kwok SBOM, and the kwok image is never looked up.
			name: "publish workflow not in the tag",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				f.objects = f.objects[:3]
			},
			stdout: func(out string) string {
				return lines(map[string]string{okLines[3]: ""},
					"skip: mokka-kwok: v0.9.0 has no .github/workflows/mokka-kwok-publish.yaml",
					"summary: 3 SBOMs and checksums.txt written to "+out+" for v0.9.0")
			},
			calls: allCalls[:10],
			files: map[string]map[string]any{
				"nvml-mock-0.9.0.sbom.spdx.json":                       sboms["nvml-mock-0.9.0.sbom.spdx.json"],
				"mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json": sboms["mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json"],
				"mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json": sboms["mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json"],
			},
		},
		{
			// The release was published before the kwok publish run finished.
			name: "image not published yet",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				delete(f.images, kwok+":0.9.0")
			},
			exitCode: 1,
			stdout: func(string) string {
				return lines(map[string]string{
					okLines[3]: "FAIL: ghcr.io/nvidia/mokka-kwok:0.9.0 does not resolve; has the mokka-kwok-publish.yaml run for v0.9.0 succeeded?",
				}, "summary: 1 failed for v0.9.0; nothing written")
			},
			stderr: "ERROR: ghcr.io/nvidia/mokka-kwok:0.9.0: not found",
			calls:  allCalls[:11],
		},
		{
			name: "attestation does not verify for one platform",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				delete(f.attestations, cp+"@"+cpAmd64)
			},
			exitCode: 1,
			stdout: func(string) string {
				return lines(map[string]string{
					okLines[1]: "FAIL: mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json: no SBOM attestation from mokka-control-plane-publish.yaml@refs/tags/v0.9.0 verifies for ghcr.io/nvidia/mokka-control-plane@sha256:cpamd64",
				}, "summary: 1 failed for v0.9.0; nothing written")
			},
			stderr: "Error: no matching attestations: none of the expected identities matched",
			calls: append(allCalls,
				attest("mokka-control-plane-publish.yaml", cp+"@"+cpAmd64),
				attest("mokka-control-plane-publish.yaml", cp+"@"+cpAmd64)),
		},
		{
			// A verification that fails once and then passes is a short
			// registry read, not a missing SBOM.
			name: "attestation verifies on the second try",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				f.flaky = []string{nvml + "@" + nvmlDig}
			},
			stdout: func(out string) string {
				return lines(nil, "summary: 4 SBOMs and checksums.txt written to "+out+" for v0.9.0")
			},
			stderr: "cosign verify-attestation ghcr.io/nvidia/nvml-mock@sha256:nvmlindex failed (attempt 1 of 3); retrying in 0s\n",
			calls:  append(allCalls, attest("nvml-mock-publish.yaml", nvml+"@"+nvmlDig)),
			files:  sboms,
		},
		{
			// Without an arm64 manifest there is no digest whose SBOM could be
			// verified, so cosign is not called for it.
			name: "control-plane index missing arm64",
			mutate: func(t *testing.T, f *releaseAssetsFixture) {
				f.images[cp+":0.9.0"] = imageIndex(t, cpDig, map[string]string{"amd64": cpAmd64})
			},
			exitCode: 1,
			stdout: func(string) string {
				return lines(map[string]string{
					okLines[2]: "FAIL: mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json: ghcr.io/nvidia/mokka-control-plane:0.9.0 has no linux/arm64 manifest",
				}, "summary: 1 failed for v0.9.0; nothing written")
			},
			calls: withoutCall(allCalls, attest("mokka-control-plane-publish.yaml", cp+"@"+cpArm64)),
		},
		{
			// Only the linux manifests carry the per-platform SBOMs. A non-linux
			// manifest of the same architecture, listed first, must not become
			// the digest whose attestation is read.
			name: "control-plane index lists a non-linux manifest first",
			mutate: func(t *testing.T, f *releaseAssetsFixture) {
				f.images[cp+":0.9.0"] = prependManifest(t, f.images[cp+":0.9.0"], "sha256:cpwindows", "windows", "amd64")
			},
			stdout: func(out string) string {
				return lines(nil, "summary: 4 SBOMs and checksums.txt written to "+out+" for v0.9.0")
			},
			calls: allCalls,
			files: sboms,
		},
		{
			// cosign verified a statement, but not an SPDX one.
			name: "verified attestation is not an SPDX document",
			mutate: func(t *testing.T, f *releaseAssetsFixture) {
				f.attestations[nvml+"@"+nvmlDig] = envelope(t, "https://sigstore.dev/cosign/sign/v1", map[string]any{})
			},
			exitCode: 1,
			stdout: func(string) string {
				return lines(map[string]string{
					okLines[0]: "FAIL: nvml-mock-0.9.0.sbom.spdx.json: the attestation verified for ghcr.io/nvidia/nvml-mock@sha256:nvmlindex holds no SPDX document",
				}, "summary: 1 failed for v0.9.0; nothing written")
			},
			calls: allCalls,
		},
		{
			// Output that is not an envelope (a cosign change, a truncated
			// stream) is reported as unreadable, not as a missing SBOM.
			name: "verified output is not JSON",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				f.attestations[cp+"@"+cpArm64] = "Verified OK\n"
			},
			exitCode: 1,
			stdout: func(string) string {
				return lines(map[string]string{
					okLines[2]: "FAIL: mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json: cannot read the attestation verified for ghcr.io/nvidia/mokka-control-plane@sha256:cparm64",
				}, "summary: 1 failed for v0.9.0; nothing written")
			},
			stderr: "jq over the attestation of ghcr.io/nvidia/mokka-control-plane@sha256:cparm64 failed:",
			calls:  allCalls,
		},
		{
			// A publish step that ran twice leaves two SBOMs on one digest. The
			// newer one is taken, wherever cosign lists it.
			name: "two SBOM attestations on one digest",
			mutate: func(t *testing.T, f *releaseAssetsFixture) {
				f.attestations[kwok+"@"+kwokDig] = envelope(t, spdx, spdxDoc(kwok+"-newer", "2026-12-10T11:00:00Z")) +
					envelope(t, "https://sigstore.dev/cosign/sign/v1", map[string]any{}) +
					f.attestations[kwok+"@"+kwokDig]
			},
			stdout: func(out string) string {
				return lines(nil, "summary: 4 SBOMs and checksums.txt written to "+out+" for v0.9.0")
			},
			calls: allCalls,
			files: map[string]map[string]any{
				"nvml-mock-0.9.0.sbom.spdx.json":                       sboms["nvml-mock-0.9.0.sbom.spdx.json"],
				"mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json": sboms["mokka-control-plane-0.9.0-linux-amd64.sbom.spdx.json"],
				"mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json": sboms["mokka-control-plane-0.9.0-linux-arm64.sbom.spdx.json"],
				"mokka-kwok-0.9.0.sbom.spdx.json":                      spdxDoc(kwok+"-newer", "2026-12-10T11:00:00Z"),
			},
		},
		{
			name: "no image publish workflow in the tag",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				f.objects = f.objects[:1]
			},
			exitCode: 1,
			stdout: func(string) string {
				return strings.Join([]string{
					"skip: nvml-mock: v0.9.0 has no .github/workflows/nvml-mock-publish.yaml",
					"skip: mokka-control-plane: v0.9.0 has no .github/workflows/mokka-control-plane-publish.yaml",
					"skip: mokka-kwok: v0.9.0 has no .github/workflows/mokka-kwok-publish.yaml",
					"FAIL: v0.9.0 has none of the image publish workflows",
					"summary: 1 failed for v0.9.0; nothing written",
				}, "\n") + "\n"
			},
			calls: []string{
				"docker buildx version",
				gitObject("refs/tags/v0.9.0^{commit}"),
				gitObject(workflow + "nvml-mock-publish.yaml"),
				gitObject(workflow + "mokka-control-plane-publish.yaml"),
				gitObject(workflow + "mokka-kwok-publish.yaml"),
			},
		},
		{
			name: "tag not in the checkout",
			mutate: func(_ *testing.T, f *releaseAssetsFixture) {
				f.objects = nil
			},
			exitCode: 2,
			stdout:   func(string) string { return "" },
			stderr:   script + ": tag v0.9.0 is not in this checkout; fetch it first: git fetch origin +refs/tags/v0.9.0:refs/tags/v0.9.0\n",
			calls:    []string{"docker buildx version", gitObject("refs/tags/v0.9.0^{commit}")},
		},
		{
			name:     "OUTDIR already exists",
			preexist: true,
			exitCode: 2,
			stdout:   func(string) string { return "" },
			calls:    []string{"docker buildx version"},
		},
		{name: "v-prefixed version", args: func(out string) []string { return []string{"v0.9.0", out} }, exitCode: 2, usage: true},
		{name: "prerelease version", args: func(out string) []string { return []string{"0.9.0-rc1", out} }, exitCode: 2, usage: true},
		{name: "leading zero", args: func(out string) []string { return []string{"0.09.0", out} }, exitCode: 2, usage: true},
		{name: "no OUTDIR", args: func(string) []string { return []string{"0.9.0"} }, exitCode: 2, usage: true},
		{name: "empty OUTDIR", args: func(string) []string { return []string{"0.9.0", ""} }, exitCode: 2, usage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fx := base(t)
			if tc.mutate != nil {
				tc.mutate(t, &fx)
			}
			tc.run(t, script, usage, fx)
		})
	}
}

// releaseAssetsCase is one run of hack/release-assets.sh and what it must
// print, call and write.
type releaseAssetsCase struct {
	name     string
	args     func(out string) []string
	mutate   func(t *testing.T, f *releaseAssetsFixture)
	preexist bool // OUTDIR exists before the run
	exitCode int
	stdout   func(out string) string
	stderr   string // exact when usage is set, else a substring
	usage    bool
	calls    []string
	files    map[string]map[string]any // SBOMs expected in OUTDIR; nil means OUTDIR must not exist
}

// run executes the case against fx, with OUTDIR in a fresh temporary
// directory, and checks every output.
func (c releaseAssetsCase) run(t *testing.T, script, usage string, fx releaseAssetsFixture) {
	t.Helper()

	out := filepath.Join(t.TempDir(), "assets")
	if c.preexist {
		require.NoError(t, os.Mkdir(out, 0o755))
	}
	args := []string{"0.9.0", out}
	if c.args != nil {
		args = c.args(out)
	}
	exitCode, stdout, stderr, calls := runReleaseAssets(t, script, args, fx)

	require.Equal(t, c.exitCode, exitCode, "exit code; stderr: %s", stderr)
	if c.usage {
		require.Equal(t, usage, stderr, "stderr")
		require.Empty(t, stdout, "stdout")
		require.Empty(t, calls, "tool calls")
		require.NoDirExists(t, out)
		return
	}
	c.requireStderr(t, script, out, stderr)
	require.Equal(t, c.stdout(out), stdout, "stdout")
	require.ElementsMatch(t, c.calls, calls, "tool calls")

	switch {
	case c.files != nil:
		requireReleaseAssets(t, out, c.files)
	case c.preexist:
		entries, err := os.ReadDir(out)
		require.NoError(t, err)
		require.Empty(t, entries, "an existing OUTDIR is left alone")
	default:
		require.NoDirExists(t, out, "a failed run must write nothing")
	}
}

// requireStderr checks the script's stderr for a case that got past usage.
func (c releaseAssetsCase) requireStderr(t *testing.T, script, out, stderr string) {
	t.Helper()

	switch {
	case c.preexist:
		require.Equal(t, script+": "+out+" already exists; give a directory that does not exist yet\n", stderr, "stderr")
	case c.stderr != "":
		require.Contains(t, stderr, c.stderr, "stderr")
	default:
		// Tool chatter stays out of the output unless a step fails.
		require.Empty(t, stderr, "stderr")
	}
}

// requireReleaseAssets checks that dir holds exactly the given SBOMs, each the
// attested SPDX document, and a checksums.txt in sha256sum format over them,
// sorted by name and computed here from the files' bytes.
func requireReleaseAssets(t *testing.T, dir string, sboms map[string]map[string]any) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	names := make([]string, 0, len(sboms))
	for name := range sboms {
		names = append(names, name)
	}
	sort.Strings(names)
	require.ElementsMatch(t, append([]string{"checksums.txt"}, names...), got, "files in OUTDIR")

	var sums strings.Builder
	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		want, err := json.Marshal(sboms[name])
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(body), name)
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(body), name)
	}
	checksums, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	require.NoError(t, err)
	require.Equal(t, sums.String(), string(checksums), "checksums.txt")
}

// runReleaseAssets runs the script with the stubbed tools first on PATH and an
// empty TMPDIR, and returns its exit code, stdout, stderr and the tool calls
// the stubs recorded.
func runReleaseAssets(t *testing.T, script string, args []string, fx releaseAssetsFixture) (int, string, string, []string) {
	t.Helper()

	tools, fixtures, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range releaseAssetsStubs {
		require.NoError(t, os.WriteFile(filepath.Join(tools, name), []byte(body), 0o755))
	}
	escape := strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace
	write := func(dir, name, body string) {
		require.NoError(t, os.MkdirAll(filepath.Join(fixtures, dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(fixtures, dir, name), []byte(body), 0o644))
	}
	write(".", "git-objects", strings.Join(fx.objects, "\n")+"\n")
	for ref, body := range fx.images {
		write("docker", escape(ref), body)
	}
	for ref, body := range fx.attestations {
		write("cosign", escape(ref), body)
	}
	for _, ref := range fx.flaky {
		write("cosign-flaky", escape(ref), "")
	}
	callLog := filepath.Join(tools, "calls")

	var stdout, stderr bytes.Buffer
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RA_CALLS="+callLog, "RA_FIXTURES="+fixtures, "TMPDIR="+scratch,
		"RELEASE_ASSETS_RETRY_DELAY=0")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	exitCode := 0
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "running %s", script)
		exitCode = exitErr.ExitCode()
	}

	// The script keeps its scratch files under TMPDIR and must remove them.
	left, err := os.ReadDir(scratch)
	require.NoError(t, err)
	require.Empty(t, left, "scratch files left behind")

	logged, err := os.ReadFile(callLog)
	if errors.Is(err, fs.ErrNotExist) {
		return exitCode, stdout.String(), stderr.String(), []string{}
	}
	require.NoError(t, err)
	return exitCode, stdout.String(), stderr.String(), strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
}

// TestReleaseAssetsMissingTool pins the preflight: a missing tool, or docker
// without the buildx plugin, stops the script with exit 2 before it looks at
// the tag or any image.
func TestReleaseAssetsMissingTool(t *testing.T) {
	t.Parallel()

	script := filepath.Join(repoRoot(t), "hack", "release-assets.sh")
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)

	const (
		works    = "#!/bin/sh\nexit 0\n"
		noBuildx = "#!/bin/sh\n[ \"$1\" = buildx ] && exit 1\nexit 0\n"
	)
	for _, tc := range []struct {
		name   string
		tools  map[string]string
		stderr string
	}{
		{
			name:   "cosign missing",
			tools:  map[string]string{"git": works, "docker": works, "jq": works, "sha256sum": works},
			stderr: script + ": missing required tools: cosign\n",
		},
		{
			name:   "no sha256 tool",
			tools:  map[string]string{"git": works, "docker": works, "cosign": works, "jq": works},
			stderr: script + ": missing required tools: sha256sum-or-shasum\n",
		},
		{
			name:   "docker without buildx and git missing",
			tools:  map[string]string{"docker": noBuildx, "cosign": works, "jq": works, "shasum": works},
			stderr: script + ": missing required tools: git docker-buildx\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// PATH holds only the stubs: nothing before the preflight needs
			// another command.
			tools := t.TempDir()
			for name, body := range tc.tools {
				require.NoError(t, os.WriteFile(filepath.Join(tools, name), []byte(body), 0o755))
			}
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(bash, script, "0.9.0", filepath.Join(t.TempDir(), "assets"))
			cmd.Env = append(os.Environ(), "PATH="+tools)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr

			var exitErr *exec.ExitError
			require.ErrorAs(t, cmd.Run(), &exitErr)
			require.Equal(t, 2, exitErr.ExitCode(), "exit code; stderr: %s", stderr.String())
			require.Empty(t, stdout.String(), "stdout")
			require.Equal(t, tc.stderr, stderr.String(), "stderr")
		})
	}
}
