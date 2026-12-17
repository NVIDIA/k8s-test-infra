// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package liveports_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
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

// A reader without the staging lock that races the writer gets the file
// before or after a write, ErrPartial, or a prefix of what was written: never
// the old file's start joined to the new one's end, which reads as a line cut
// in two or a port that isn't there.
func TestReadDuringWritesNeverJoinsTwoVersions(t *testing.T) {
	t.Parallel()

	path := liveports.Path(t.TempDir())
	short, long := ports[1:], []liveports.Port{ports[0], ports[1]}
	require.NoError(t, liveports.Write(path, short))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := liveports.Write(path, [][]liveports.Port{short, long}[i%2]); err != nil {
				t.Error(err)
				return
			}
		}
	})
	stopWriter := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer stopWriter()

	isPrefix := func(got []liveports.Port) bool {
		return len(got) <= len(short) && slices.Equal(got, short[:len(got)]) ||
			len(got) <= len(long) && slices.Equal(got, long[:len(got)])
	}
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
		got, err := liveports.Read(path)
		if errors.Is(err, liveports.ErrPartial) {
			continue
		}
		require.NoError(t, err)
		require.True(t, isPrefix(got), "%v", got)
	}

	// Once the writes stop, Read returns the whole list the last write left.
	stopWriter()
	require.NoError(t, liveports.Write(path, long))
	got, err := liveports.Read(path)
	require.NoError(t, err)
	require.Equal(t, long, got)
}
