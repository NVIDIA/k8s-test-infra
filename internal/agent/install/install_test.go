// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package install

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/podevents"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// nodeWithState is a node whose state folder holds a NIC fault, a kept
// run-time value and the renderer's seeds, with the marker naming install,
// if any. Identifiers are synthetic.
func nodeWithState(t *testing.T, install string) *host.Host {
	t.Helper()
	h := host.New(t.TempDir())
	write := func(rel, data string) {
		p := h.RootPath(rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(data), 0o644))
	}
	write(faults.RelPath, "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: down\n")
	write(nicsysfs.KeptRelPath, `{"sys/x/ports/1/state":"1: DOWN\n"}`)
	write(nicsysfs.SeedsRelPath, `{}`)
	if install != "" {
		write(IDRelPath, install+"\n")
	}
	return h
}

func exists(h *host.Host, rel string) bool {
	_, err := os.Stat(h.RootPath(rel))
	return err == nil
}

func marker(t *testing.T, h *host.Host) string {
	t.Helper()
	b, err := os.ReadFile(h.RootPath(IDRelPath))
	require.NoError(t, err)
	return string(b)
}

// A restart, an upgrade or a rollback runs under the same DaemonSet: its
// state stays.
func TestTheSameInstallKeepsItsState(t *testing.T) {
	t.Parallel()
	h := nodeWithState(t, "ds-1")

	dropped, err := Claim(h, "ds-1")

	require.NoError(t, err)
	require.Empty(t, dropped)
	for _, rel := range Owned {
		require.True(t, exists(h, rel), rel)
	}
}

// An install after an uninstall drops every file the earlier one owned,
// keeps the boot values, and claims the node.
func TestAnotherInstallDropsTheStateItLeft(t *testing.T) {
	t.Parallel()
	h := nodeWithState(t, "ds-1")

	dropped, err := Claim(h, "ds-2")

	require.NoError(t, err)
	require.ElementsMatch(t, []string{h.RootPath(faults.RelPath), h.RootPath(nicsysfs.KeptRelPath)}, dropped)
	for _, rel := range Owned {
		require.False(t, exists(h, rel), rel)
	}
	require.True(t, exists(h, nicsysfs.SeedsRelPath), "boot values are no install's")
	require.Equal(t, "ds-2\n", marker(t, h))

	dropped, err = Claim(h, "ds-2")
	require.NoError(t, err)
	require.Empty(t, dropped, "a restart of the new install drops nothing")
}

// State that names no install, from an agent before install IDs, is kept,
// so an upgrade to this agent keeps a fault, and is claimed.
func TestUnclaimedStateIsKeptAndClaimed(t *testing.T) {
	t.Parallel()
	h := nodeWithState(t, "")

	dropped, err := Claim(h, "ds-1")

	require.NoError(t, err)
	require.Empty(t, dropped)
	require.True(t, exists(h, faults.RelPath))
	require.Equal(t, "ds-1\n", marker(t, h))
}

// An agent that couldn't learn its install changes nothing.
func TestAnUnknownInstallChangesNothing(t *testing.T) {
	t.Parallel()
	h := nodeWithState(t, "ds-1")

	dropped, err := Claim(h, "")

	require.NoError(t, err)
	require.Empty(t, dropped)
	require.True(t, exists(h, faults.RelPath))
	require.Equal(t, "ds-1\n", marker(t, h))
}

// A file that can't be removed leaves the marker naming the earlier
// install, so the next start tries again.
func TestAFileThatCantGoKeepsTheEarlierInstall(t *testing.T) {
	t.Parallel()
	h := nodeWithState(t, "ds-1")
	kept := h.RootPath(nicsysfs.KeptRelPath)
	require.NoError(t, os.Remove(kept))
	require.NoError(t, os.MkdirAll(filepath.Join(kept, "not-empty"), 0o755))

	_, err := Claim(h, "ds-2")

	require.Error(t, err)
	require.Equal(t, "ds-1\n", marker(t, h))
}

// apiServer serves the agent's pod, owned by a DaemonSet and another
// object, after answering the first fails requests with status.
func apiServer(t *testing.T, status, fails int) (rest.Interface, *atomic.Int32) {
	t.Helper()
	yes := true
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "nvml-mock-abcde", Namespace: "mokka", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "v1", Kind: "ConfigMap", Name: "not-the-controller", UID: "cm-1"},
		{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "nvml-mock", UID: "ds-1", Controller: &yes},
	}}}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/mokka/pods/nvml-mock-abcde" {
			http.Error(w, r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if int(n) <= fails {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusFailure, Code: int32(status)})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pod)
	}))
	t.Cleanup(srv.Close)
	client, err := podevents.CoreClient(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	return client, &calls
}

func TestOwnerUIDIsThePodsController(t *testing.T) {
	t.Parallel()
	client, _ := apiServer(t, 0, 0)

	uid, err := OwnerUID(t.Context(), client, "mokka", "nvml-mock-abcde")
	require.NoError(t, err)
	require.Equal(t, "ds-1", uid)

	_, err = OwnerUID(t.Context(), client, "mokka", "gone")
	require.Error(t, err)
}

// A denied call is asked once: the start doesn't wait on it.
func TestLookupDoesNotRetryADeniedCall(t *testing.T) {
	t.Parallel()
	client, calls := apiServer(t, http.StatusForbidden, 100)

	_, err := Lookup(t.Context(), client, "mokka", "nvml-mock-abcde", time.Minute, time.Millisecond)

	require.Error(t, err)
	require.EqualValues(t, 1, calls.Load())
}

// A missing pod is asked once.
func TestLookupDoesNotRetryAMissingPod(t *testing.T) {
	t.Parallel()
	client, calls := apiServer(t, 0, 0)

	_, err := Lookup(t.Context(), client, "mokka", "gone", time.Minute, time.Millisecond)

	require.Error(t, err)
	require.EqualValues(t, 1, calls.Load())
}

// A pod no controller owns, as one made by hand, is asked once.
func TestLookupDoesNotRetryAPodWithNoController(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "mokka",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "x", UID: "ds-1"}}}})
	}))
	t.Cleanup(srv.Close)
	client, err := podevents.CoreClient(&rest.Config{Host: srv.URL})
	require.NoError(t, err)

	_, err = Lookup(t.Context(), client, "mokka", "p", time.Minute, time.Millisecond)

	require.ErrorIs(t, err, errNoController)
	require.EqualValues(t, 1, calls.Load())
}

// An API that answers after a few failures is asked again.
func TestLookupRetriesAnAPIThatIsntReady(t *testing.T) {
	t.Parallel()
	client, calls := apiServer(t, http.StatusServiceUnavailable, 2)

	uid, err := Lookup(t.Context(), client, "mokka", "nvml-mock-abcde", time.Minute, time.Millisecond)

	require.NoError(t, err)
	require.Equal(t, "ds-1", uid)
	require.EqualValues(t, 3, calls.Load())
}

// An API that never answers delays the start by the timeout at most.
func TestLookupGivesUpAfterTheTimeout(t *testing.T) {
	t.Parallel()
	client, _ := apiServer(t, http.StatusInternalServerError, 1<<30)

	start := time.Now()
	_, err := Lookup(t.Context(), client, "mokka", "nvml-mock-abcde", 200*time.Millisecond, 10*time.Millisecond)

	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}
