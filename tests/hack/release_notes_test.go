// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package hack

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The stand-ins for gh, docker and helm append their argv to $RN_CALLS and
// answer from files under $RN_FIXTURES. A missing fixture file is a lookup
// that fails, the way the real tool fails on an unknown ref.
var releaseNotesStubs = map[string]string{
	// gh api <path>: the response recorded for that exact path, query included.
	"gh": `#!/bin/sh
printf 'gh %s\n' "$*" >> "$RN_CALLS"
[ "$1" = api ] || exit 1
f="$RN_FIXTURES/gh-api/$(printf '%s' "$2" | tr '/?=' '___')"
[ -f "$f" ] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
exec cat "$f"
`,
	// docker buildx imagetools inspect <ref> --format '{{json .Manifest}}'.
	"docker": `#!/bin/sh
printf 'docker %s\n' "$*" >> "$RN_CALLS"
f="$RN_FIXTURES/docker/$(printf '%s' "$4" | tr '/:' '__')"
[ -f "$f" ] || { echo "ERROR: $4: not found" >&2; exit 1; }
exec cat "$f"
`,
	// helm pull oci://.../<chart> --version <v> -d <dir>: reports the digest
	// recorded for <chart>, as real helm reports the pulled chart's digest.
	"helm": `#!/bin/sh
printf 'helm %s %s %s %s\n' "$1" "$2" "$3" "$4" >> "$RN_CALLS"
f="$RN_FIXTURES/helm/${2##*/}"
[ -f "$f" ] || { echo "Error: $2:$4: not found" >&2; exit 1; }
echo "Pulled: ${2#oci://}:$4"
echo "Digest: $(cat "$f")"
`,
}

// TestReleaseNotesKWOKImage pins how .claude/skills/release/scripts/release-notes.sh
// treats the KWOK image: it is listed only for a release whose tag has the
// KWOK publish workflow, so the notes of an older release still render, and a
// workflow list that cannot be read stops the notes instead of guessing.
func TestReleaseNotesKWOKImage(t *testing.T) {
	t.Parallel()
	requireJQ(t)

	script := filepath.Join(repoRoot(t), ".claude", "skills", "release", "scripts", "release-notes.sh")
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	manifest := func(c string) string { return `{"digest":"` + digest(c) + `"}` }
	listAt := func(v string) string {
		return "repos/NVIDIA/k8s-test-infra/contents/.github/workflows?ref=refs/tags/v" + v
	}
	inspect := func(ref string) string {
		return "docker buildx imagetools inspect " + ref + " --format {{json .Manifest}}"
	}
	charts := map[string]string{"nvml-mock": digest("d"), "mokka-crds": digest("e")}
	images := func(v string, kwok bool) map[string]string {
		m := map[string]string{
			"ghcr.io/nvidia/nvml-mock:" + v:           manifest("a"),
			"ghcr.io/nvidia/mokka-control-plane:" + v: manifest("b"),
		}
		if kwok {
			m["ghcr.io/nvidia/mokka-kwok:"+v] = manifest("c")
		}
		return m
	}

	cases := []struct {
		name         string
		version      string
		ghAPI        map[string]string
		images       map[string]string
		exitCode     int
		lines        []string // whole lines stdout must hold
		absent       string   // text stdout must not hold
		stderr       string   // a whole line stderr must hold
		dockerCalled []string
	}{
		{
			name:    "a tag without the KWOK workflow lists two images",
			version: "0.8.0",
			ghAPI:   map[string]string{listAt("0.8.0"): workflowList(t, "mokka-control-plane-publish.yaml", "nvml-mock-publish.yaml")},
			images:  images("0.8.0", false),
			lines: []string{
				"- `ghcr.io/nvidia/nvml-mock:0.8.0` (`" + digest("a") + "`) and `ghcr.io/nvidia/mokka-control-plane:0.8.0` (`" + digest("b") + "`): linux/amd64 and linux/arm64, signed with cosign (keyless), with SPDX SBOM attestations",
				"This tag moves `nvml-mock:latest` and both images' `0.8` tags to 0.8.0. `mokka-control-plane:latest` follows `main` builds.",
				"- nvml-mock: an entry of 0.8.0.",
				"**Full diff**: https://github.com/NVIDIA/k8s-test-infra/compare/v0.7.0...v0.8.0",
			},
			absent: "mokka-kwok",
			dockerCalled: []string{
				inspect("ghcr.io/nvidia/nvml-mock:0.8.0"),
				inspect("ghcr.io/nvidia/mokka-control-plane:0.8.0"),
			},
		},
		{
			name:    "a tag with the KWOK workflow lists three images",
			version: "0.9.0",
			ghAPI:   map[string]string{listAt("0.9.0"): workflowList(t, "mokka-control-plane-publish.yaml", "mokka-kwok-publish.yaml", "nvml-mock-publish.yaml")},
			images:  images("0.9.0", true),
			lines: []string{
				"- `ghcr.io/nvidia/nvml-mock:0.9.0` (`" + digest("a") + "`), `ghcr.io/nvidia/mokka-control-plane:0.9.0` (`" + digest("b") + "`) and `ghcr.io/nvidia/mokka-kwok:0.9.0` (`" + digest("c") + "`): linux/amd64 and linux/arm64, signed with cosign (keyless), with SPDX SBOM attestations",
				"This tag moves `nvml-mock:latest` and the `0.9` tags of `nvml-mock` and `mokka-control-plane` to 0.9.0. `mokka-control-plane:latest` and `mokka-kwok:latest` follow `main` builds, and `mokka-kwok` has no `0.9` tag.",
				"- node-agent: an entry of 0.9.0.",
			},
			dockerCalled: []string{
				inspect("ghcr.io/nvidia/nvml-mock:0.9.0"),
				inspect("ghcr.io/nvidia/mokka-control-plane:0.9.0"),
				inspect("ghcr.io/nvidia/mokka-kwok:0.9.0"),
			},
		},
		{
			name:     "a tag with the KWOK workflow but no KWOK image writes no notes",
			version:  "0.9.0",
			ghAPI:    map[string]string{listAt("0.9.0"): workflowList(t, "mokka-control-plane-publish.yaml", "mokka-kwok-publish.yaml", "nvml-mock-publish.yaml")},
			images:   images("0.9.0", false),
			exitCode: 1,
			stderr:   "no digest for ghcr.io/nvidia/mokka-kwok:0.9.0",
			dockerCalled: []string{
				inspect("ghcr.io/nvidia/nvml-mock:0.9.0"),
				inspect("ghcr.io/nvidia/mokka-control-plane:0.9.0"),
				inspect("ghcr.io/nvidia/mokka-kwok:0.9.0"),
			},
		},
		{
			name:         "a workflow list that cannot be fetched writes no notes",
			version:      "0.9.0",
			ghAPI:        map[string]string{},
			images:       images("0.9.0", true),
			exitCode:     1,
			stderr:       "cannot list .github/workflows at v0.9.0, so whether it published mokka-kwok is unknown",
			dockerCalled: []string{},
		},
		{
			name:         "a workflow list that is not a file list writes no notes",
			version:      "0.9.0",
			ghAPI:        map[string]string{listAt("0.9.0"): `{"message":"Not Found","status":"404"}`},
			images:       images("0.9.0", true),
			exitCode:     1,
			stderr:       "unreadable .github/workflows list at v0.9.0, so whether it published mokka-kwok is unknown",
			dockerCalled: []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			exitCode, stdout, stderr, calls := runReleaseNotes(t, script, tc.version, tc.ghAPI, tc.images, charts)

			require.Equal(t, tc.exitCode, exitCode, "exit code; stderr: %s", stderr)
			if tc.exitCode != 0 {
				require.Empty(t, stdout, "a failed run must print no notes")
				require.Contains(t, strings.Split(stderr, "\n"), tc.stderr, "stderr")
			}
			outLines := strings.Split(stdout, "\n")
			for _, l := range tc.lines {
				require.Contains(t, outLines, l, "stdout line")
			}
			if tc.absent != "" {
				require.NotContains(t, stdout, tc.absent, "stdout")
			}
			docker := []string{}
			for _, c := range calls {
				if strings.HasPrefix(c, "docker ") {
					docker = append(docker, c)
				}
			}
			require.ElementsMatch(t, tc.dockerCalled, docker, "docker calls")
		})
	}
}

// runReleaseNotes runs the script on a two-release changelog with the stubbed
// tools first on PATH and an empty TMPDIR, and returns its exit code, stdout,
// stderr and the tool calls the stubs recorded.
func runReleaseNotes(t *testing.T, script, version string, ghAPI, images, charts map[string]string) (int, string, string, []string) {
	t.Helper()

	tools, fixtures, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range releaseNotesStubs {
		require.NoError(t, os.WriteFile(filepath.Join(tools, name), []byte(body), 0o755))
	}
	write := func(dir, name, body string) {
		require.NoError(t, os.MkdirAll(filepath.Join(fixtures, dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(fixtures, dir, name), []byte(body), 0o644))
	}
	for path, body := range ghAPI {
		write("gh-api", strings.NewReplacer("/", "_", "?", "_", "=", "_").Replace(path), body)
	}
	for ref, body := range images {
		write("docker", strings.NewReplacer("/", "_", ":", "_").Replace(ref), body)
	}
	for c, d := range charts {
		write("helm", c, d)
	}
	changelog := filepath.Join(fixtures, "CHANGELOG.md")
	require.NoError(t, os.WriteFile(changelog, []byte(`# Changelog

## [0.9.0] - 2026-12-08

### Fixed

- node-agent: an entry of 0.9.0.

## [0.8.0] - 2026-11-25

### Added

- nvml-mock: an entry of 0.8.0.

[0.9.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.7.0...v0.8.0
`), 0o644))
	callLog := filepath.Join(tools, "calls")

	var stdout, stderr bytes.Buffer
	cmd := exec.Command("bash", script, version, changelog)
	cmd.Env = append(os.Environ(),
		"PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RN_CALLS="+callLog, "RN_FIXTURES="+fixtures, "TMPDIR="+scratch)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	exitCode := 0
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "running %s", script)
		exitCode = exitErr.ExitCode()
	}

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
