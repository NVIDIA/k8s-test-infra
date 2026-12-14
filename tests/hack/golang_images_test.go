// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package hack

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every builder image names its Go toolchain as a literal tag pinned by
// digest, so Dependabot can track and refresh it. Nothing ties those lines to
// each other except this check: a bump that misses one Dockerfile would ship
// binaries built with two toolchains and no failing build to show it.

// fromInstruction matches a Dockerfile FROM instruction (keywords are
// case-insensitive), skipping flags such as --platform, and captures the image
// reference.
var fromInstruction = regexp.MustCompile(`(?i)^\s*FROM\s+(?:--\S+\s+)*(\S+)`)

// sha256Digest requires all 64 hex digits. A shortened digest is not a pin:
// Docker rejects it as an invalid reference, and only when a build parses the
// FROM line, so the mistake would surface in an image build rather than here.
var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// golangFromProblems returns the number of FROM lines in a Dockerfile that use
// the official golang image, and one message per way such a line falls short:
// a tag whose Go version is not want, or a reference without a digest.
func golangFromProblems(dockerfile, want string) (int, []string) {
	found := 0
	var problems []string
	for i, line := range strings.Split(dockerfile, "\n") {
		m := fromInstruction.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ref := m[1]
		named, digest, _ := strings.Cut(ref, "@")
		image, tag := splitTag(named)
		if !isGolangImage(image) {
			continue
		}
		found++

		version, _, _ := strings.Cut(tag, "-")
		if version != want {
			problems = append(problems, fmt.Sprintf("line %d: %s names Go %q, want %q", i+1, ref, version, want))
		}
		if !sha256Digest.MatchString(digest) {
			problems = append(problems, fmt.Sprintf("line %d: %s is not pinned by a sha256 digest", i+1, ref))
		}
	}
	return found, problems
}

// splitTag separates "repo:tag" into its parts. A colon before the last slash
// belongs to a registry port, not a tag.
func splitTag(named string) (string, string) {
	i := strings.LastIndex(named, ":")
	if i < 0 || i < strings.LastIndex(named, "/") {
		return named, ""
	}
	return named[:i], named[i+1:]
}

// isGolangImage reports whether image is the official golang image, written
// short or fully qualified.
func isGolangImage(image string) bool {
	image = strings.TrimPrefix(image, "docker.io/")
	image = strings.TrimPrefix(image, "library/")
	return image == "golang"
}

func TestGolangFromProblems(t *testing.T) {
	t.Parallel()

	const (
		want   = "1.27.4"
		digest = "sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666"
	)
	for _, tc := range []struct {
		name       string
		dockerfile string
		wantFound  int
		wantProbs  []string
	}{
		{
			name:       "plain tag pinned",
			dockerfile: "FROM golang:1.27.4@" + digest + "\n",
			wantFound:  1,
		},
		{
			name:       "variant with stage name pinned",
			dockerfile: "ARG X=1\nFROM golang:1.27.4-bookworm@" + digest + " AS builder\nRUN true\n",
			wantFound:  1,
		},
		{
			name:       "fully qualified image pinned",
			dockerfile: "FROM docker.io/library/golang:1.27.4-bookworm@" + digest + "\n",
			wantFound:  1,
		},
		{
			name:       "older patch release",
			dockerfile: "FROM golang:1.27.3-bookworm@" + digest + " AS builder\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.3-bookworm@` + digest + ` names Go "1.27.3", want "1.27.4"`},
		},
		{
			name:       "minor only is not the patch release",
			dockerfile: "FROM golang:1.27@" + digest + "\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27@` + digest + ` names Go "1.27", want "1.27.4"`},
		},
		{
			name:       "version that only starts with want",
			dockerfile: "FROM golang:1.27.40@" + digest + "\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.40@` + digest + ` names Go "1.27.40", want "1.27.4"`},
		},
		{
			name:       "platform flag does not hide the image",
			dockerfile: "FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm@" + digest + " AS builder\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.3-bookworm@` + digest + ` names Go "1.27.3", want "1.27.4"`},
		},
		{
			name:       "lowercase keyword",
			dockerfile: "from golang:1.27.3@" + digest + "\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.3@` + digest + ` names Go "1.27.3", want "1.27.4"`},
		},
		{
			name:       "tag without digest",
			dockerfile: "FROM golang:1.27.4-bookworm AS builder\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.4-bookworm is not pinned by a sha256 digest`},
		},
		{
			name:       "truncated digest",
			dockerfile: "FROM golang:1.27.4@sha256:5f1b98fa02fe\n",
			wantFound:  1,
			wantProbs:  []string{`line 1: golang:1.27.4@sha256:5f1b98fa02fe is not pinned by a sha256 digest`},
		},
		{
			name:       "version from a build argument",
			dockerfile: "ARG GOLANG_VERSION=1.27.4\nFROM golang:${GOLANG_VERSION}-bookworm AS builder\n",
			wantFound:  1,
			wantProbs: []string{
				`line 2: golang:${GOLANG_VERSION}-bookworm names Go "${GOLANG_VERSION}", want "1.27.4"`,
				`line 2: golang:${GOLANG_VERSION}-bookworm is not pinned by a sha256 digest`,
			},
		},
		{
			name:       "no tag",
			dockerfile: "FROM golang\n",
			wantFound:  1,
			wantProbs: []string{
				`line 1: golang names Go "", want "1.27.4"`,
				`line 1: golang is not pinned by a sha256 digest`,
			},
		},
		{
			name: "other images and stages are ignored",
			dockerfile: "FROM debian:bookworm-slim\n" +
				"FROM golangci/golangci-lint:v2.1.0\n" +
				"FROM registry.example:5000/golang:1.20\n" +
				"FROM builder AS final\n" +
				"FROM scratch\n" +
				"# FROM golang:1.20\n",
			wantFound: 0,
		},
		{
			name: "each offending line is reported",
			dockerfile: "FROM golang:1.27.4@" + digest + " AS lib\n" +
				"RUN true\n" +
				"FROM golang:1.26.9@" + digest + " AS test\n",
			wantFound: 2,
			wantProbs: []string{`line 3: golang:1.26.9@` + digest + ` names Go "1.26.9", want "1.27.4"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			found, problems := golangFromProblems(tc.dockerfile, want)
			require.Equal(t, tc.wantFound, found, "golang FROM lines counted")
			require.Equal(t, tc.wantProbs, problems)
		})
	}
}

// TestGolangImagesMatchDevelVersion holds every golang builder image in the
// repository to the version hack/golang-version.sh reads from the devel
// Dockerfile, which is what CI's setup-go and the lint toolchain use.
func TestGolangImagesMatchDevelVersion(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	out, err := exec.Command("bash", filepath.Join(root, "hack", "golang-version.sh")).Output()
	require.NoError(t, err, "hack/golang-version.sh failed")
	lines := splitNonEmptyLines(string(out))
	require.Len(t, lines, 1, "expected a single version line, got %q", string(out))
	want := lines[0]

	total := 0
	var problems []string
	for _, path := range dockerfiles(t, root) {
		content, err := os.ReadFile(path)
		require.NoError(t, err)

		rel, err := filepath.Rel(root, path)
		require.NoError(t, err)

		found, fileProblems := golangFromProblems(string(content), want)
		total += found
		for _, p := range fileProblems {
			problems = append(problems, rel+": "+p)
		}
	}

	// The devel Dockerfile alone always matches itself; finding nothing else
	// means the walk missed the builders, not that they agree.
	require.Greater(t, total, 1, "found no golang FROM lines outside deployments/devel")
	require.Empty(t, problems,
		"every FROM golang line must name Go %s (from deployments/devel/Dockerfile) as a literal tag pinned by digest:\n%s",
		want, strings.Join(problems, "\n"))
}

// TestDockerfilesSkipsScratchDirectories pins which directories the walk
// skips. A gitignored root tmp/ can hold another repository's clone, whose
// Dockerfiles would fail TestGolangImagesMatchDevelVersion on files this
// repository does not own.
func TestDockerfilesSkipsScratchDirectories(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for _, rel := range []string{
		"Dockerfile",
		"deployments/devel/Dockerfile",
		".github/actions/build/Dockerfile",
		"tests/e2e/kind.Dockerfile",
		"cmd/agent/Dockerfile.debug",
		"pkg/tmp/Dockerfile",
		"tmp/topograph/Dockerfile",
		"tmp/bin/Dockerfile.tools",
		".worktrees/feature/Dockerfile",
		"node_modules/pkg/Dockerfile",
		"docs/README.md",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("FROM scratch\n"), 0o644))
	}

	paths := dockerfiles(t, root)
	got := make([]string, 0, len(paths))
	for _, path := range paths {
		rel, err := filepath.Rel(root, path)
		require.NoError(t, err)
		got = append(got, filepath.ToSlash(rel))
	}
	require.ElementsMatch(t, []string{
		"Dockerfile",
		"deployments/devel/Dockerfile",
		".github/actions/build/Dockerfile",
		"tests/e2e/kind.Dockerfile",
		"cmd/agent/Dockerfile.debug",
		"pkg/tmp/Dockerfile",
	}, got)
}

// dockerfiles lists the Dockerfiles under root. Hidden directories hold VCS
// data, worktrees and tool state rather than sources, so they are skipped;
// .github is the exception. The root tmp/ is skipped too: it is gitignored
// scratch space that can hold another repository's clone.
func dockerfiles(t *testing.T, root string) []string {
	t.Helper()

	var paths []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if skipDir(root, path, name) {
				return filepath.SkipDir
			}
			return nil
		}
		if name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.") || strings.HasSuffix(name, ".Dockerfile") {
			paths = append(paths, path)
		}
		return nil
	})
	require.NoError(t, err)
	return paths
}

// skipDir matches tmp/ by path, not by name. The Makefile and hack scripts
// install tools into the root tmp/bin and keep the root tmp/ out of their own
// scans; a tmp/ directory deeper in the tree is nothing they write, so its
// Dockerfiles stay in scope.
func skipDir(root, path, name string) bool {
	if path == root {
		return false
	}
	return name == "node_modules" || path == filepath.Join(root, "tmp") || (strings.HasPrefix(name, ".") && name != ".github")
}
