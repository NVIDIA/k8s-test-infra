// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package procfshook

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// A symlink an image plants at /proc/driver resolves inside the rootfs, never
// on the node, and a target off procfs is refused.
func TestResolveStaysInRootAndRequiresProcfs(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "proc"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "etc"), 0o755))
	require.NoError(t, os.Symlink("/etc", filepath.Join(rootDir, "proc/driver")))
	root, err := unix.Open(rootDir, unix.O_PATH|unix.O_DIRECTORY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { closeFD(root) })

	fd, err := openInRoot(root)
	require.NoError(t, err)
	resolved, err := os.Readlink(fdPath(fd))
	closeFD(fd)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(rootDir, "etc"), resolved, "the link must resolve inside the rootfs")

	_, err = resolveProcDriver(root)
	require.ErrorContains(t, err, "off procfs")
}

// Without openat2 the hook skips the mount; it never falls back to a path
// walk that follows the image's symlinks.
func TestNoOpenat2SkipsRatherThanResolvingUnsafely(t *testing.T) { //nolint:paralleltest // replaces the package resolver
	saved := openat2
	t.Cleanup(func() { openat2 = saved })
	openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }

	_, err := openInRoot(unix.AT_FDCWD)
	require.ErrorContains(t, err, "openat2 is unavailable")
}

// Without the mount API that prepares the mount read-only before attaching
// it, the hook skips the container rather than mount it writable first.
func TestNoMountSetattrSkipsRatherThanMountingWritable(t *testing.T) { //nolint:paralleltest // replaces the package mount API
	saved := mountSetattr
	t.Cleanup(func() { mountSetattr = saved })
	mountSetattr = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
	src, err := unix.Open(t.TempDir(), unix.O_PATH|unix.O_DIRECTORY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { closeFD(src) })

	_, err = readOnlyTree(src)
	if errors.Is(err, unix.EPERM) {
		t.Skip("open_tree needs CAP_SYS_ADMIN; run with make test-privileged")
	}
	require.ErrorContains(t, err, "not mounting writable")
}

// A report or log write that never returns still lets the hook exit 0
// shortly after its deadline, before the runtime's timeout.
func TestStuckReportStillExits(t *testing.T) { //nolint:paralleltest // runs Main's watchdog
	codes := make(chan int, 2)
	started := time.Now()
	go Main([]string{"--source=/nonexistent", "--deadline=100ms"}, strings.NewReader(`{}`), stuckWriter{}, func(code int) { codes <- code })

	select {
	case code := <-codes:
		require.Zero(t, code)
		require.Less(t, time.Since(started), 100*time.Millisecond+ExitGrace+time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not exit")
	}
	require.Less(t, Deadline+ExitGrace, Timeout, "the hook exits before the runtime kills it")
}

type stuckWriter struct{}

func (stuckWriter) Write([]byte) (int, error) { select {} }

// Every path out of the hook exits 0 and reports what it did: a non-zero
// exit, or a hook the runtime kills at its timeout, fails the container.
func TestMainAlwaysExitsZero(t *testing.T) { //nolint:paralleltest // subtests share nothing but run Main's watchdog
	staged := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(staged, StagedEntry), 0o755))
	unstaged := t.TempDir()
	bundle := t.TempDir() // has no rootfs
	withRootfs := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(withRootfs, "rootfs"), 0o755))

	for _, tc := range []struct {
		name    string
		args    []string
		stdin   string
		outcome Outcome
		detail  string
		// panics makes the resolver panic for the run.
		panics bool
	}{
		{"unknown flag", []string{"--bogus"}, `{}`, OutcomeSkipped, "bogus", false},
		{"state is not JSON", nil, `not json`, OutcomeSkipped, "decode OCI state", false},
		{"relative bundle", nil, `{"id":"c1","bundle":"rel"}`, OutcomeSkipped, "not an absolute path", false},
		{"nothing staged", []string{"--source=/nonexistent"}, `{"id":"c1","bundle":"` + bundle + `"}`, OutcomeSkipped, "no staged", false},
		{"no rootfs", []string{"--source=" + staged}, `{"id":"c1","bundle":"` + bundle + `"}`, OutcomeSkipped, "open rootfs", false},
		{"a panic", []string{"--source=" + staged}, `{"id":"c1","bundle":"` + withRootfs + `"}`, OutcomeSkipped, "panic:", true},
		{
			"GPUs never staged before the deadline",
			[]string{"--source=" + unstaged, "--deadline=100ms", "--wait=10s"},
			`{"id":"c1","bundle":"` + bundle + `"}`, OutcomeTimedOut, "gave up after 100ms", false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.panics {
				saved := openat2
				t.Cleanup(func() { openat2 = saved })
				openat2 = func(int, string, *unix.OpenHow) (int, error) { panic("resolver failed") }
			}
			reports := t.TempDir()
			codes := make(chan int, 2)
			var stderr bytes.Buffer
			done := make(chan struct{})
			go func() {
				defer close(done)
				// A short deadline, so the watchdog's own exit falls inside the test.
				args := append([]string{"--reports=" + reports, "--deadline=" + testDeadline.String()}, tc.args...)
				Main(args, strings.NewReader(tc.stdin), &stderr, func(code int) { codes <- code })
			}()

			select {
			case code := <-codes:
				require.Zero(t, code)
			case <-time.After(5 * time.Second):
				t.Fatal("the hook did not exit")
			}
			stored, err := ReadReports(reports)
			require.NoError(t, err)
			require.Len(t, stored, 1)
			require.NoError(t, stored[0].Err)
			got := stored[0].Report
			require.Equal(t, tc.outcome, got.Outcome)
			require.Contains(t, got.Detail, tc.detail)
			if tc.outcome == OutcomeTimedOut {
				// Main itself is still waiting; the watchdog has exited for it.
				return
			}
			<-done
			time.Sleep(testDeadline + ExitGrace + 100*time.Millisecond)
			require.Empty(t, codes, "exit is called once, also after the watchdog fires")
		})
	}
}

// testDeadline is the hook deadline of the Main tests that do not time out:
// short, so the watchdog's own exit falls inside the test, and long enough
// that a busy race-detector run still settles before the watchdog claims it.
const testDeadline = 500 * time.Millisecond

// The staged tree lands over the container's /proc/driver read-only, with
// nosuid, nodev and noexec, from the moment it is attached.
func TestDeliverBindsTheStagedTreeReadOnly(t *testing.T) { //nolint:paralleltest // mounts
	skipUnlessRootLinux(t)
	staged := t.TempDir()
	info := filepath.Join(StagedEntry, "gpus", "0000:01:00.0", "information")
	require.NoError(t, os.MkdirAll(filepath.Join(staged, filepath.Dir(info)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staged, info), []byte("GPU UUID: GPU-00000000-0000-0000-0000-000000000001\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(staged, "rtc"), []byte("rtc_time\t: 12:00:00\n"), 0o644))

	bundle := t.TempDir()
	proc := filepath.Join(bundle, "rootfs", "proc")
	require.NoError(t, os.MkdirAll(proc, 0o755))
	require.NoError(t, unix.Mount("proc", proc, "proc", 0, ""))
	t.Cleanup(func() { require.NoError(t, unix.Unmount(proc, unix.MNT_DETACH)) })
	driver := filepath.Join(proc, "driver")
	t.Cleanup(func() { _ = unix.Unmount(driver, unix.MNT_DETACH) })

	var timedOut settle
	require.True(t, timedOut.claim())
	outcome, _ := deliver(ociState{ID: "c1", Bundle: bundle}, Options{Source: staged}, time.Now(), &timedOut)
	require.Equal(t, OutcomeTimedOut, outcome, "a run the watchdog settled attaches nothing")
	require.NoFileExists(t, filepath.Join(driver, info))

	outcome, detail := deliver(ociState{ID: "c1", Bundle: bundle}, Options{Source: staged}, time.Now(), &settle{})
	require.Equal(t, OutcomeMounted, outcome, detail)
	require.Empty(t, detail)

	got, err := os.ReadFile(filepath.Join(driver, info))
	require.NoError(t, err)
	require.Contains(t, string(got), "GPU-00000000-0000-0000-0000-000000000001")
	require.FileExists(t, filepath.Join(driver, "rtc"))
	err = os.WriteFile(filepath.Join(driver, "planted"), nil, 0o644)
	require.ErrorIs(t, err, unix.EROFS, "the bind must be read-only")
	var fs unix.Statfs_t
	require.NoError(t, unix.Statfs(driver, &fs))
	for _, flag := range []int64{unix.ST_RDONLY, unix.ST_NOSUID, unix.ST_NODEV, unix.ST_NOEXEC} {
		require.NotZero(t, fs.Flags&flag, "mount flag %#x", flag)
	}
}

func skipUnlessRootLinux(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount; run with make test-privileged")
	}
}
