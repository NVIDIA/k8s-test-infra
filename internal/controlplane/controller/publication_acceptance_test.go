// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/retry"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	sgpustatus "github.com/NVIDIA/k8s-test-infra/internal/sgpu/status"
	"github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
	mokkatyped "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/typed/api/v1alpha1"
)

func TestControllerPublishesRackStateWhenBindingsChange(t *testing.T) {
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	publications := watchPublications(t, mokka)
	runAcceptanceController(t, nodes, mokka)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups = append(inventory.Spec.RackGroups, mokkav1alpha1.RackGroup{
		ID: "spare", Count: 1,
		ProfileRef: mokkav1alpha1.ProfileReference{Name: profile.Name},
		Placement: &mokkav1alpha1.RackPlacement{NodeSelector: &mokkav1alpha1.RackNodeSelector{
			MatchLabels: map[string]string{"pool": "spare"},
		}},
	})
	_, err := mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(t.Context(), inventory, metav1.CreateOptions{})
	require.NoError(t, err)
	compute := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	spare := rackrender.RackName(inventory.Name, inventory.UID, "spare", 0)
	freeCompute := waitForPublishedRack(t, mokka, compute, inventory.Generation, "")
	freeSpare := waitForPublishedRack(t, mokka, spare, inventory.Generation, "")

	nodes.create(acceptanceNode("node", "node-uid", 1))
	bound := waitForPublishedRack(t, mokka, compute, inventory.Generation, "node-uid")
	requireAdvanced(t, freeCompute, bound, "binding a slot")

	nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "spare" })
	movedOut := waitForPublishedRack(t, mokka, compute, inventory.Generation, "")
	movedIn := waitForPublishedRack(t, mokka, spare, inventory.Generation, "node-uid")
	requireAdvanced(t, bound, movedOut, "moving a Node out of the rack")
	requireAdvanced(t, freeSpare, movedIn, "moving a Node into the rack")

	nodes.delete("node")
	released := waitForPublishedRack(t, mokka, spare, inventory.Generation, "")
	requireAdvanced(t, movedIn, released, "releasing a slot")

	publications.requireNeverReused(t)
}

func TestControllerPublishedGenerationSurvivesALeaderChange(t *testing.T) {
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	publications := watchPublications(t, mokka)
	profile := acceptanceProfile(2)
	inventory := acceptanceInventory()
	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)

	// While the leader is stopping, its rack status updates fail, and the
	// first one that publishes stays in flight to arrive after a new leader.
	var stopping atomic.Bool
	var published atomic.Int64
	var inFlight atomic.Pointer[mokkav1alpha1.SGPURack]
	mokka.PrependReactor("update", "sgpuracks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" || !stopping.Load() {
			return false, nil, nil
		}
		candidate := action.(k8stesting.UpdateAction).GetObject().(*mokkav1alpha1.SGPURack)
		if record := candidate.Status.Published; candidate.Name == rackName && record != nil &&
			record.Generation > published.Load() {
			inFlight.CompareAndSwap(nil, candidate.DeepCopy())
		}
		return true, nil, apierrors.NewServiceUnavailable("the leader is stopping")
	})

	stopLeader := runAcceptanceController(t, nodes, mokka)
	_, err := mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(t.Context(), inventory, metav1.CreateOptions{})
	require.NoError(t, err)
	nodes.create(acceptanceNode("node-a", "node-a-uid", 1))
	before := waitForPublishedRack(t, mokka, rackName, inventory.Generation, "node-a-uid", "")
	published.Store(before.Status.Published.Generation)

	stopping.Store(true)
	nodes.create(acceptanceNode("node-b", "node-b-uid", 2))
	require.Eventually(t, func() bool { return inFlight.Load() != nil }, 10*time.Second, 20*time.Millisecond,
		"binding node-b must start a publication")
	stopLeader()

	// Without a leader the inventory changes, so the next leader publishes
	// other inputs than the update in flight.
	current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(t.Context(), inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	current.Spec.RackGroups[0].Count = 2
	current.Generation++
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(t.Context(), current, metav1.UpdateOptions{})
	require.NoError(t, err)
	stopping.Store(false)

	runAcceptanceController(t, nodes, mokka)
	after := waitForPublishedRack(t, mokka, rackName, current.Generation, "node-a-uid", "node-b-uid")
	require.Eventually(t, func() bool {
		next, ok := publications.following(before.UID, before.Status.Published.Generation)
		return ok && next.InventoryRef.Generation == current.Generation
	}, 5*time.Second, 20*time.Millisecond)
	next, _ := publications.following(before.UID, before.Status.Published.Generation)
	require.Equal(t, before.Status.Published.Generation+1, next.Generation,
		"the new leader continues from the stored generation")

	_, err = mokka.MokkaV1alpha1().SGPURacks().UpdateStatus(t.Context(), inFlight.Load(), metav1.UpdateOptions{})
	require.True(t, apierrors.IsConflict(err), "the update in flight must not replace the newer publication: %v", err)
	require.Equal(t, after.Status.Published, getAcceptanceRack(t.Context(), t, mokka, rackName).Status.Published)

	publications.requireNeverReused(t)
}

func TestControllerKeepsANewerPublicationWhenAPausedLeaderResumes(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	publications := watchPublications(t, mokka)
	profile := acceptanceProfile(2)
	inventory := acceptanceInventory()
	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)

	leaderA := newPausingClient(mokka, rackName)
	runAcceptanceController(t, nodes, leaderA)
	_, err := mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(t.Context(), inventory, metav1.CreateOptions{})
	require.NoError(t, err)
	nodes.create(acceptanceNode("node-a", "node-a-uid", 1))
	before := waitForPublishedRack(t, mokka, rackName, inventory.Generation, "node-a-uid", "")

	// Leader A lists the manifest of node-b's binding from its caches, then
	// pauses past its lease inside the update that publishes it.
	leaderA.pauseAbove(before.Status.Published.Generation)
	nodes.create(acceptanceNode("node-b", "node-b-uid", 2))
	require.Eventually(t, leaderA.paused, 10*time.Second, 20*time.Millisecond,
		"binding node-b must start a publication")

	// The inventory changes, and leader B publishes the binding with the new
	// inventory generation.
	current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(t.Context(), inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	current.Spec.RackGroups[0].Count = 2
	current.Generation++
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(t.Context(), current, metav1.UpdateOptions{})
	require.NoError(t, err)
	runAcceptanceController(t, nodes, mokka)
	after := waitForPublishedRack(t, mokka, rackName, current.Generation, "node-a-uid", "node-b-uid")

	// Leader A resumes: its update conflicts, and the retry rereads a record
	// of newer inputs than the manifest it listed before the pause.
	leaderA.resume()
	require.Eventually(t, func() bool { return requeuedBehind(logs, rackName) }, 10*time.Second, 20*time.Millisecond,
		"the resumed leader must retry instead of publishing its older inputs")
	require.Equal(t, after.Status.Published, getAcceptanceRack(t.Context(), t, mokka, rackName).Status.Published)

	publications.requireInputsNeverGoBack(t)
	publications.requireNeverReused(t)
}

func TestControllerPublishesTheCurrentPolicySetWhenAPausedLeaderResumes(t *testing.T) {
	t.Parallel()

	hot := acceptancePolicy("rack-hot", 1, acceptanceInventory().Name, mokkav1alpha1.PolicyTargetRef{}, gpuTemperature(90))
	tests := []struct {
		name string
		// before and after are the accepted policies before and after the pause.
		before, after []types.UID
	}{
		{name: "a policy created during the pause", after: []types.UID{hot.UID}},
		{name: "a policy deleted during the pause", before: []types.UID{hot.UID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			nodes := newAcceptanceNodeClient()
			mokka := mokkafake.NewSimpleClientset()
			installAcceptanceAPIReactors(t, mokka)
			publications := watchPublications(t, mokka)
			inventory := acceptanceInventory()
			rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
			policies := mokka.MokkaV1alpha1().SGPURuntimePolicies()

			leaderA := newPausingClient(mokka, rackName)
			runAcceptanceController(t, nodes, leaderA)
			_, err := mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), acceptanceProfile(2), metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(t.Context(), inventory, metav1.CreateOptions{})
			require.NoError(t, err)
			if tt.before != nil {
				_, err = policies.Create(t.Context(), hot.DeepCopy(), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			nodes.create(acceptanceNode("node-a", "node-a-uid", 1))
			before := waitForPublishedPolicies(t, mokka, rackName, []types.UID{"node-a-uid", ""}, tt.before...)

			// Leader A lists node-b's binding with the policies of the time,
			// and pauses inside the update that publishes it. The policy
			// changes, and leader B publishes the binding with the new set.
			leaderA.pauseAbove(before.Status.Published.Generation)
			nodes.create(acceptanceNode("node-b", "node-b-uid", 2))
			require.Eventually(t, leaderA.paused, 10*time.Second, 20*time.Millisecond,
				"binding node-b must start a publication")
			if tt.before != nil {
				require.NoError(t, policies.Delete(t.Context(), hot.Name, metav1.DeleteOptions{}))
			} else {
				_, err = policies.Create(t.Context(), hot.DeepCopy(), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			runAcceptanceController(t, nodes, mokka)
			bound := []types.UID{"node-a-uid", "node-b-uid"}
			current := waitForPublishedPolicies(t, mokka, rackName, bound, tt.after...).Status.Published

			// Leader A resumes and publishes the set it listed before the
			// pause: no revision orders a policy that only one side lists.
			// Leader B sees a publication it did not write, and publishes the
			// current set again.
			leaderA.resume()
			var repaired *mokkav1alpha1.SGPURackPublication
			require.Eventually(t, func() bool {
				repaired = getAcceptanceRack(t.Context(), t, mokka, rackName).Status.Published
				return repaired.Generation > current.Generation && slices.Equal(tt.after, policyUIDs(repaired))
			}, 10*time.Second, 20*time.Millisecond, "a leader must publish the current policies %v again", tt.after)
			resumed, ok := publications.following(before.UID, current.Generation)
			require.True(t, ok)
			require.ElementsMatch(t, tt.before, policyUIDs(&resumed),
				"leader A must publish its older policies, or the test does not reach the repair")
			require.Never(t, func() bool {
				return !equality.Semantic.DeepEqual(repaired, getAcceptanceRack(t.Context(), t, mokka, rackName).Status.Published)
			}, 200*time.Millisecond, 20*time.Millisecond, "the repaired record must stay")

			publications.requireNeverReused(t)
		})
	}
}

func TestControllerReplacesAPublicationCopiedFromAnEarlierRack(t *testing.T) {
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	profile := acceptanceProfile(2)
	inventory := acceptanceInventory()
	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)

	runAcceptanceController(t, nodes, mokka)
	_, err := mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(t.Context(), inventory, metav1.CreateOptions{})
	require.NoError(t, err)
	nodes.create(acceptanceNode("node-a", "node-a-uid", 1))
	before := waitForPublishedRack(t, mokka, rackName, inventory.Generation, "node-a-uid", "").Status.Published

	// A restore that recreates the rack with its old status leaves a record of
	// a rack spec that the rack has not reached.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		copied := getAcceptanceRack(t.Context(), t, mokka, rackName)
		copied.Status.Published.RackSpecGeneration = copied.Generation + 6
		_, err := mokka.MokkaV1alpha1().SGPURacks().UpdateStatus(t.Context(), copied, metav1.UpdateOptions{})
		return err
	}))

	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(t.Context(), t, mokka, rackName)
		return rack.Status.Published.Generation > before.Generation &&
			rack.Status.Published.RackSpecGeneration == rack.Generation
	}, 10*time.Second, 20*time.Millisecond, "the leader must replace a record copied from an earlier rack")
}

// runAcceptanceController runs a controller until the returned function stops
// it or the test ends, and waits until it leads.
func runAcceptanceController(t *testing.T, nodes *acceptanceNodeClient, client versioned.Interface) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	controller, err := newForNodes(nodes, client, Options{Workers: 2, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	t.Cleanup(stop)
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	return stop
}

// waitForPublishedRack waits until the rack's slots are bound to the Node UIDs
// in order, an empty UID for a free slot, and its published state records its
// current spec and inputs. It returns the rack.
func waitForPublishedRack(
	t *testing.T,
	client *mokkafake.Clientset,
	name string,
	inventoryGeneration int64,
	bindings ...types.UID,
) *mokkav1alpha1.SGPURack {
	t.Helper()
	var rack *mokkav1alpha1.SGPURack
	require.Eventually(t, func() bool {
		rack = getAcceptanceRack(t.Context(), t, client, name)
		return slices.Equal(bindings, boundUIDs(rack)) && publishesCurrentSpec(rack, inventoryGeneration)
	}, 10*time.Second, 20*time.Millisecond, "rack %s must publish its bindings %v", name, bindings)

	return rack
}

// waitForPublishedPolicies waits until the rack's slots are bound to the Node
// UIDs in order, and its published state records its current spec and lists
// exactly the accepted policies, ordered by UID. It returns the rack.
func waitForPublishedPolicies(
	t *testing.T,
	client *mokkafake.Clientset,
	name string,
	bindings []types.UID,
	policies ...types.UID,
) *mokkav1alpha1.SGPURack {
	t.Helper()
	var rack *mokkav1alpha1.SGPURack
	require.Eventually(t, func() bool {
		rack = getAcceptanceRack(t.Context(), t, client, name)
		published := rack.Status.Published
		return slices.Equal(bindings, boundUIDs(rack)) && published != nil &&
			published.RackSpecGeneration == rack.Generation && slices.Equal(policies, policyUIDs(published))
	}, 10*time.Second, 20*time.Millisecond, "rack %s must publish the policies %v", name, policies)

	return rack
}

// boundUIDs lists the Node UID bound to each of the rack's slots, in order, and
// an empty UID for a free slot.
func boundUIDs(rack *mokkav1alpha1.SGPURack) []types.UID {
	bound := make([]types.UID, 0, len(rack.Spec.Nodes))
	for _, slot := range rack.Spec.Nodes {
		var uid types.UID
		if slot.NodeRef != nil {
			uid = slot.NodeRef.UID
		}
		bound = append(bound, uid)
	}

	return bound
}

func policyUIDs(published *mokkav1alpha1.SGPURackPublication) []types.UID {
	uids := make([]types.UID, 0, len(published.AcceptedPolicies))
	for _, policy := range published.AcceptedPolicies {
		uids = append(uids, policy.UID)
	}

	return uids
}

// publishesCurrentSpec reports whether the rack's published state records its
// current spec, the inventory generation, and the profile it was rendered from.
func publishesCurrentSpec(rack *mokkav1alpha1.SGPURack, inventoryGeneration int64) bool {
	published := rack.Status.Published
	inventory := mokkav1alpha1.SGPURackDependency{UID: rack.Spec.InventoryRef.UID, Generation: inventoryGeneration}
	profile := mokkav1alpha1.SGPURackProfileDependency{
		UID:        rack.Spec.ProfileRef.UID,
		Generation: rack.Spec.ProfileRef.Generation,
		Revision:   rack.Spec.ProfileRef.Revision,
	}

	return published != nil && published.RackSpecGeneration == rack.Generation &&
		published.InventoryRef == inventory && published.ProfileRef == profile && len(published.AcceptedPolicies) == 0
}

func requireAdvanced(t *testing.T, before, after *mokkav1alpha1.SGPURack, change string) {
	t.Helper()
	require.Greater(t, after.Status.Published.Generation, before.Status.Published.Generation,
		"%s must advance the published generation of rack %s", change, after.Name)
}

// publicationLog keeps every distinct published state the API stores for
// each rack, in the order it stores them.
type publicationLog struct {
	mu      sync.Mutex
	records map[types.UID][]mokkav1alpha1.SGPURackPublication
}

func watchPublications(t *testing.T, client *mokkafake.Clientset) *publicationLog {
	t.Helper()
	watcher, err := client.MokkaV1alpha1().SGPURacks().Watch(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	t.Cleanup(watcher.Stop)

	log := &publicationLog{records: make(map[types.UID][]mokkav1alpha1.SGPURackPublication)}
	go func() {
		for event := range watcher.ResultChan() {
			if rack, ok := event.Object.(*mokkav1alpha1.SGPURack); ok && rack.Status.Published != nil {
				log.add(rack.UID, *rack.Status.Published)
			}
		}
	}()

	return log
}

func (l *publicationLog) add(uid types.UID, record mokkav1alpha1.SGPURackPublication) {
	l.mu.Lock()
	defer l.mu.Unlock()
	records := l.records[uid]
	if len(records) > 0 && equality.Semantic.DeepEqual(records[len(records)-1], record) {
		return
	}
	l.records[uid] = append(records, record)
}

// following returns the published state a rack stored right after the one
// with the generation.
func (l *publicationLog) following(uid types.UID, generation int64) (mokkav1alpha1.SGPURackPublication, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	records := l.records[uid]
	for i := range len(records) - 1 {
		if records[i].Generation == generation {
			return records[i+1], true
		}
	}

	return mokkav1alpha1.SGPURackPublication{}, false
}

// requireNeverReused checks that each rack's published generation only grows,
// so no generation was stored with two different manifests.
func (l *publicationLog) requireNeverReused(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.NotEmpty(t, l.records)
	for uid, records := range l.records {
		for i := 1; i < len(records); i++ {
			require.Greater(t, records[i].Generation, records[i-1].Generation,
				"rack %s stored published generation %d after %d", uid, records[i].Generation, records[i-1].Generation)
		}
	}
}

// requireInputsNeverGoBack checks that no published state records an older
// rack spec or inventory generation than the one stored before it.
func (l *publicationLog) requireInputsNeverGoBack(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for uid, records := range l.records {
		for i := range len(records) - 1 {
			previous, next := records[i], records[i+1]
			require.GreaterOrEqual(t, next.RackSpecGeneration, previous.RackSpecGeneration,
				"rack %s published rack spec generation %d after %d",
				uid, next.RackSpecGeneration, previous.RackSpecGeneration)
			require.GreaterOrEqual(t, next.InventoryRef.Generation, previous.InventoryRef.Generation,
				"rack %s published inventory generation %d after %d",
				uid, next.InventoryRef.Generation, previous.InventoryRef.Generation)
		}
	}
}

// requeuedBehind reports whether a leader retried the rack's status because
// its published state records newer inputs than the leader's manifest.
func requeuedBehind(logs *observer.ObservedLogs, rackName string) bool {
	return logs.FilterMessage("Controller reconciliation requeued").Filter(func(entry observer.LoggedEntry) bool {
		fields := entry.ContextMap()
		message, _ := fields["error"].(string)
		key, _ := fields["key"].(string)
		return strings.Contains(message, sgpustatus.ErrManifestBehind.Error()) && strings.Contains(key, rackName)
	}).Len() > 0
}

// pausingClient is the API client of a leader that pauses past its lease
// inside one rack status update, while its caches keep following the API.
// The fake clientset holds its lock while a reactor runs, so the pause has to
// happen before the call reaches it.
type pausingClient struct {
	*mokkafake.Clientset
	rack     string
	above    atomic.Int64
	pausing  chan struct{}
	resuming chan struct{}
}

func newPausingClient(client *mokkafake.Clientset, rack string) *pausingClient {
	return &pausingClient{Clientset: client, rack: rack, pausing: make(chan struct{}), resuming: make(chan struct{})}
}

func (c *pausingClient) MokkaV1alpha1() mokkatyped.MokkaV1alpha1Interface {
	return pausingGroup{MokkaV1alpha1Interface: c.Clientset.MokkaV1alpha1(), client: c}
}

// pauseAbove pauses the first status update of the rack that publishes a
// generation above the one given.
func (c *pausingClient) pauseAbove(generation int64) { c.above.Store(generation) }

func (c *pausingClient) paused() bool {
	select {
	case <-c.pausing:
		return true
	default:
		return false
	}
}

func (c *pausingClient) resume() { close(c.resuming) }

func (c *pausingClient) pauseOn(ctx context.Context, rack *mokkav1alpha1.SGPURack) {
	above := c.above.Load()
	record := rack.Status.Published
	if above == 0 || rack.Name != c.rack || record == nil || record.Generation <= above ||
		!c.above.CompareAndSwap(above, 0) {
		return
	}

	close(c.pausing)
	select {
	case <-c.resuming:
	case <-ctx.Done():
	}
}

type pausingGroup struct {
	mokkatyped.MokkaV1alpha1Interface
	client *pausingClient
}

func (g pausingGroup) SGPURacks() mokkatyped.SGPURackInterface {
	return pausingRacks{SGPURackInterface: g.MokkaV1alpha1Interface.SGPURacks(), client: g.client}
}

type pausingRacks struct {
	mokkatyped.SGPURackInterface
	client *pausingClient
}

func (r pausingRacks) UpdateStatus(
	ctx context.Context,
	rack *mokkav1alpha1.SGPURack,
	opts metav1.UpdateOptions,
) (*mokkav1alpha1.SGPURack, error) {
	r.client.pauseOn(ctx, rack)

	return r.SGPURackInterface.UpdateStatus(ctx, rack, opts)
}
