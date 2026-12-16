// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package liveports_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
)

var ports = []liveports.Port{
	{Name: "enp3s0f0np0", MAC: "02:00:00:00:00:01", Function: "0000:03:00.0", Switch: "leaf-plane0", SwitchPort: "swp1"},
	{Name: "enP22p1s0f0np0", MAC: "02:00:00:00:00:02", Function: "0016:01:00.0"},
}

func TestMarshalWritesOneLinePerPortWithDashForNoSwitch(t *testing.T) {
	t.Parallel()

	data, err := liveports.Marshal(ports)
	require.NoError(t, err)
	require.Equal(t, "# ifname mac function switch switch-port\n"+
		"enp3s0f0np0 02:00:00:00:00:01 0000:03:00.0 leaf-plane0 swp1\n"+
		"enP22p1s0f0np0 02:00:00:00:00:02 0016:01:00.0 - -\n", string(data))

	back, err := liveports.Parse(data)
	require.NoError(t, err)
	require.Equal(t, ports, back)
}

func TestMarshalRejectsFieldsThatAreNotOneWord(t *testing.T) {
	t.Parallel()

	for name, p := range map[string]liveports.Port{
		"space in switch":   {Name: "eth0", MAC: "02:00:00:00:00:01", Function: "0000:03:00.0", Switch: "leaf 0", SwitchPort: "swp1"},
		"empty MAC":         {Name: "eth0", Function: "0000:03:00.0"},
		"switch, no port":   {Name: "eth0", MAC: "02:00:00:00:00:01", Function: "0000:03:00.0", Switch: "leaf0"},
		"comment character": {Name: "#eth0", MAC: "02:00:00:00:00:01", Function: "0000:03:00.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := liveports.Marshal([]liveports.Port{p})
			require.Error(t, err)
		})
	}
}

func TestParseRejectsMalformedLines(t *testing.T) {
	t.Parallel()

	_, err := liveports.Parse([]byte("enp3s0f0np0 02:00:00:00:00:01 0000:03:00.0 leaf-plane0\n"))
	require.ErrorContains(t, err, "line 1")
	_, err = liveports.Parse([]byte("enp3s0f0np0 02:00:00:00:00:01 0000:03:00.0 leaf-plane0 -\n"))
	require.ErrorContains(t, err, "line 1")
}

func TestReadOfAMissingFileListsNoPorts(t *testing.T) {
	t.Parallel()

	got, err := liveports.Read(filepath.Join(t.TempDir(), "ports"))
	require.NoError(t, err)
	require.Empty(t, got)
}

// A consumer may hold the file open, or bind-mount it, while the agent
// rewrites it; a rename would leave it on the old content.
func TestWriteChangesTheFileInPlace(t *testing.T) {
	t.Parallel()

	path := liveports.Path(t.TempDir())
	require.NoError(t, liveports.Write(path, ports))
	before, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, liveports.Write(path, ports[:1]))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the file was replaced, not rewritten")

	got, err := liveports.Read(path)
	require.NoError(t, err)
	require.Equal(t, ports[:1], got)
}

// A reader without the staging lock can catch the in-place write emptied or
// cut short, and reads again.
func TestReadReportsAFileCaughtMidWrite(t *testing.T) {
	t.Parallel()

	path := liveports.Path(t.TempDir())
	require.NoError(t, liveports.Write(path, ports))
	full, err := os.ReadFile(path)
	require.NoError(t, err)

	for _, partial := range [][]byte{{}, full[:5], full[:len(full)-3]} {
		require.NoError(t, os.WriteFile(path, partial, 0o644))
		_, err := liveports.Read(path)
		require.ErrorIs(t, err, liveports.ErrPartial, "%q", partial)
	}

	require.NoError(t, liveports.Write(path, nil))
	got, err := liveports.Read(path)
	require.NoError(t, err, "a header alone lists no ports")
	require.Empty(t, got)
}

// A reader racing the writer sees the file before or after a write, a
// prefix of it, or ErrPartial; never the head of one list joined to the tail
// of another, which reads as a malformed line or a port that doesn't exist.
func TestReadNeverJoinsTwoWrites(t *testing.T) {
	t.Parallel()

	path := liveports.Path(t.TempDir())
	// The second list's first line is longer than the first list's only
	// one, so a read that ends after the first list and goes on into the
	// second ends mid-line.
	lists := [][]liveports.Port{ports[1:], ports}
	require.NoError(t, liveports.Write(path, lists[0]))

	done := make(chan struct{})
	writer := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-done:
				writer <- nil
				return
			default:
			}
			if err := liveports.Write(path, lists[i%2]); err != nil {
				writer <- err
				return
			}
		}
	}()
	isPrefix := func(got []liveports.Port) bool {
		for _, l := range lists {
			if len(got) <= len(l) && slices.Equal(got, l[:len(got)]) {
				return true
			}
		}
		return false
	}
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
		got, err := liveports.Read(path)
		if errors.Is(err, liveports.ErrPartial) {
			continue
		}
		if err != nil || !isPrefix(got) {
			close(done)
			require.NoError(t, <-writer)
			require.NoError(t, err)
			require.Fail(t, "a list no write made", "%v", got)
		}
	}
	close(done)
	require.NoError(t, <-writer)
}
