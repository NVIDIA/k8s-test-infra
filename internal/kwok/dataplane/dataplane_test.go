// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
)

func TestReplica(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rack := &mokkav1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: "owned", UID: "first", Labels: map[string]string{inventory.KWOKShardLabel: "replica-0"}}}
	rack.Spec.NodeType = mokkav1.NodeTypeKWOK
	other := rack.DeepCopy()
	other.Name = "other"
	other.UID = "second"
	other.Labels[inventory.KWOKShardLabel] = "replica-1"
	for i := range 20 {
		name := fmt.Sprintf("initial-node-%d", i)
		uid := types.UID(name)
		if i == 0 {
			name, uid = "initial-node", "initial-uid"
		}
		rack.Spec.Nodes = append(rack.Spec.Nodes, mokkav1.SGPURackNode{Index: int32(i), NodeRef: &mokkav1.SGPUNodeReference{Name: name, UID: uid, AssignmentGeneration: 1}})
	}
	rack.Status.Published = &mokkav1.SGPURackPublication{Generation: 1}
	mokka := mokkafake.NewSimpleClientset(rack, other)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "test"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	foreign := pod.DeepCopy()
	foreign.Name = "foreign"
	foreign.Spec.NodeName = "cpu"
	initial := pod.DeepCopy()
	initial.Name = "initial"
	initial.Spec.NodeName = "initial-node"
	kube := kubefake.NewSimpleClientset(pod, foreign, initial)
	firstRequest := make(chan struct{})
	allowReply := make(chan struct{})
	server := rackDataPlaneServer(t, firstRequest, allowReply)
	c := Config{Shard: "replica-0", ControlPlaneURL: server.URL, Batch: BatchConfig{100, time.Millisecond, 2}}
	for _, slot := range rack.Spec.Nodes {
		_, err := kube.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: slot.NodeRef.Name, UID: slot.NodeRef.UID}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	_, err := kube.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	m, err := newReplica(mokka, kube, c, nil)
	require.NoError(t, err)
	require.False(t, m.Readiness().OK)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- m.Run(runCtx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	select {
	case <-firstRequest:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial rack request")
	}
	require.Never(t, m.pods.hasSynced, 300*time.Millisecond, 10*time.Millisecond)
	for _, action := range kube.Actions() {
		require.NotEqual(t, "pods", action.GetResource().Resource)
	}
	close(allowReply)
	require.Eventually(t, func() bool { return m.Readiness().OK }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"owned"}, m.racks.GetStore().ListKeys())
	owned, err := m.racks.GetIndexer().IndexKeys(rackUIDIndex, "first")
	require.NoError(t, err)
	require.Equal(t, []string{"owned"}, owned)
	require.Eventually(t, func() bool { return retainedPods(m.pods).Equal(sets.New("test/initial")) }, 5*time.Second, 10*time.Millisecond)
	requireSingleInitialPodList(t, kube.Actions())
	racks := mokka.MokkaV1alpha1().SGPURacks()
	rack.Spec.Nodes = []mokkav1.SGPURackNode{{NodeRef: &mokkav1.SGPUNodeReference{Name: "node-a", UID: "uid", AssignmentGeneration: 2}}}
	rack.Status.Published = &mokkav1.SGPURackPublication{Generation: 2}
	_, err = racks.Update(ctx, rack, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return retainedPods(m.pods).Equal(sets.New("test/worker"))
	}, 5*time.Second, 10*time.Millisecond)

	newPod := pod.DeepCopy()
	newPod.Name = "second"
	_, err = kube.CoreV1().Pods("test").Create(ctx, newPod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return retainedPods(m.pods).Equal(sets.New("test/worker", "test/second"))
	}, 5*time.Second, 10*time.Millisecond)

	// Binding removal arrives on the rack before its next hardware publication.
	rack.Spec.Nodes = nil
	_, err = racks.Update(ctx, rack, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		m.fetcher.mu.RLock()
		defer m.fetcher.mu.RUnlock()
		_, floor := m.fetcher.floors["uid"]
		_, cached := m.fetcher.nodes["uid"]
		return !floor && !cached && len(retainedPods(m.pods)) == 0
	}, 5*time.Second, 10*time.Millisecond)

	requireNoNodeListOrWatch(t, kube.Actions())
	require.NoError(t, racks.Delete(ctx, rack.Name, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		return len(m.racks.GetIndexer().ListIndexFuncValues(rackUIDIndex)) == 0 && len(retainedPods(m.pods)) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func requireNoNodeListOrWatch(t *testing.T, actions []clienttesting.Action) {
	t.Helper()
	for _, action := range actions {
		if action.GetResource().Resource == "nodes" {
			require.NotContains(t, []string{"list", "watch"}, action.GetVerb())
		}
	}
}

// Hold the first response so the test can observe the startup barrier.
func rackDataPlaneServer(t *testing.T, firstRequest chan<- struct{}, allowReply <-chan struct{}) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req state.BatchGetRequest
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
			t.Error(e)
			return
		}
		ref := req.Racks[0]
		if ref.MinPublishedGeneration == 1 {
			close(firstRequest)
			select {
			case <-allowReply:
			case <-r.Context().Done():
				return
			}
		}
		node := "initial-node"
		if ref.MinPublishedGeneration == 2 {
			node = "node-a"
		}
		entry := state.RackState{Rack: state.Rack{Name: ref.Name, UID: ref.UID, PublishedGeneration: ref.MinPublishedGeneration}, Nodes: []state.Slot{{NodeRef: &mokkav1.SGPUNodeReference{Name: node, UID: "uid", AssignmentGeneration: ref.MinPublishedGeneration}}}}
		if ref.MinPublishedGeneration == 1 {
			entry.Nodes[0].NodeRef.UID = "initial-uid"
			for i := 1; i < 20; i++ {
				name := fmt.Sprintf("initial-node-%d", i)
				entry.Nodes = append(entry.Nodes, state.Slot{Index: int32(i), NodeRef: &mokkav1.SGPUNodeReference{Name: name, UID: types.UID(name), AssignmentGeneration: 1}})
			}
		}
		if e := json.NewEncoder(w).Encode(state.BatchGetResponse{APIVersion: state.APIVersion, Racks: []state.BatchEntry{{State: &entry}}}); e != nil {
			t.Error(e)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func requireSingleInitialPodList(t *testing.T, actions []clienttesting.Action) {
	t.Helper()
	initialLists := 0
	for _, action := range actions {
		if action.GetResource().Resource != "pods" {
			continue
		}
		switch a := action.(type) {
		case clienttesting.ListAction:
			initialLists++
			require.Equal(t, "spec.nodeName!=", a.GetListRestrictions().Fields.String())
		case clienttesting.WatchAction:
			require.Equal(t, "spec.nodeName!=", a.GetWatchRestrictions().Fields.String())
		}
	}

	require.Equal(t, 1, initialLists, "one initial Pod list for all 20 Nodes")
}

func retainedPods(s *shardPods) sets.Set[string] {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := sets.New[string]()
	for _, node := range s.nodes {
		for key := range node.pods {
			keys.Insert(key.String())
		}
	}
	return keys
}

func TestPodBackfillWhileWatchChanges(t *testing.T) {
	t.Parallel()
	s := newShardPods()
	defer s.backfills.ShutDown()
	deleted := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "deleted"}, Spec: corev1.PodSpec{NodeName: "node"}}
	s.setRack("rack", sets.New("node"))
	require.NoError(t, s.Replace([]any{deleted}, "1"))
	require.True(t, retainedPods(s).Has("deleted"))
	s.setRack("rack", nil)
	s.setRack("rack", sets.New("node"))

	kube := kubefake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		require.Equal(t, "spec.nodeName=node", action.(clienttesting.ListAction).GetListRestrictions().Fields.String())
		added := deleted.DeepCopy()
		added.Name = "added"
		require.NoError(t, s.Add(added))
		require.NoError(t, s.Delete(deleted))
		return true, &corev1.PodList{Items: []corev1.Pod{*deleted}}, nil
	})
	require.NoError(t, s.backfill(t.Context(), kube.CoreV1().Pods(""), "node"))
	require.Equal(t, sets.New("added"), retainedPods(s))
}

func TestLatePodListAfterReassignment(t *testing.T) {
	t.Parallel()
	s := newShardPods()
	defer s.backfills.ShutDown()
	require.NoError(t, s.Replace(nil, "1"))
	s.setRack("rack", sets.New("node"))
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "stale"}, Spec: corev1.PodSpec{NodeName: "node"}}
	kube := kubefake.NewSimpleClientset()
	kube.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		s.setRack("rack", nil)
		s.setRack("another-rack", sets.New("node"))
		return true, &corev1.PodList{Items: []corev1.Pod{pod}}, nil
	})
	require.NoError(t, s.backfill(t.Context(), kube.CoreV1().Pods(""), "node"))
	require.Empty(t, retainedPods(s))
	require.True(t, s.nodes["node"].needsList)
}
