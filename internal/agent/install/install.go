// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package install ties the node's run-time state to one install of Mokka
// (MEP-0020 D8).
//
// Some state outlives the node agent on purpose: the NIC faults
// nvml-mock-ctl injects, and the run-time values the NIC renderer keeps, stay
// in the state folder across an agent restart and a Helm upgrade. The agent
// can't tell an uninstall from a restart, since both reach it as SIGTERM, so
// that state would outlive an uninstall too, and the next install on the
// node would start faulted.
//
// So the agent records the install the state belongs to in IDRelPath: the
// UID of the controller that runs its pod, the chart's DaemonSet, which a
// restart, an upgrade and a rollback keep and an uninstall ends. An agent of
// another install drops the install-owned state, the files Owned lists,
// before anything reads or renders it.
package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/installid"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// IDRelPath is the marker below the agent's host path that names the
// install the node's state belongs to.
const IDRelPath = installid.RelPath

// Owned is the install-owned state below the agent's host path: what an
// install leaves on the node that the next install must not inherit. A new
// kind of run-time state that outlives the agent, such as another fault
// document, belongs here. Boot values, such as the renderer's seeds, are no
// install's: they are what the node shows without any.
var Owned = []string{
	// The NIC faults in force.
	faults.RelPath,
	// The run-time values the renderer gives back, such as a faulted port's
	// state; without them going too, a port would come back down with no
	// fault left to clear.
	nicsysfs.KeptRelPath,
}

// Claim makes the node's state the install id's and returns the files it
// removed. State another install left is removed first. State that names no
// install, as one an agent from before install IDs left, is kept: an upgrade
// to this agent must not clear a fault. An empty id, an install the agent
// couldn't learn, changes nothing.
//
// The marker names id before any file goes, so an agent of the earlier
// install still shutting down sees it and writes none of them back
// (installid.Foreign). When a file can't be removed, the marker names the
// earlier install again, so the next start tries again.
func Claim(h *host.Host, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	marker := h.RootPath(IDRelPath)
	b, err := os.ReadFile(marker)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", marker, err)
	}
	prev := strings.TrimSpace(string(b))
	if prev == id {
		return nil, nil
	}
	if err := fsutil.Write(marker, []byte(id+"\n"), 0o644); err != nil {
		return nil, err
	}
	if prev == "" {
		return nil, nil
	}
	return dropOwned(h, marker, prev)
}

// dropOwned removes the files install prev left. When one can't be removed,
// marker names prev again, so the next start tries again.
func dropOwned(h *host.Host, marker, prev string) ([]string, error) {
	var dropped []string
	for _, rel := range Owned {
		p := h.RootPath(rel)
		err := os.Remove(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			err = fmt.Errorf("remove %s, left by install %s: %w", p, prev, err)
			if rerr := fsutil.Write(marker, []byte(prev+"\n"), 0o644); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return dropped, err
		default:
			dropped = append(dropped, p)
		}
	}
	return dropped, nil
}

// errNoController is a pod no controller owns, as a pod made by hand.
var errNoController = errors.New("the pod has no controller")

// OwnerUID returns the UID of the controller that owns the pod, the agent's
// DaemonSet, through client, a REST client for the core API group.
func OwnerUID(ctx context.Context, client rest.Interface, namespace, pod string) (string, error) {
	var p corev1.Pod
	if err := client.Get().Namespace(namespace).Resource("pods").Name(pod).Do(ctx).Into(&p); err != nil {
		return "", fmt.Errorf("get pod %s/%s: %w", namespace, pod, err)
	}
	owner := metav1.GetControllerOf(&p)
	if owner == nil || owner.UID == "" {
		return "", fmt.Errorf("pod %s/%s: %w", namespace, pod, errNoController)
	}
	return string(owner.UID), nil
}

// Lookup is OwnerUID, tried again every retry while the API can't be reached,
// until timeout. An answer that won't change, such as a denied or missing
// pod, isn't tried again, so a start never waits on it.
func Lookup(ctx context.Context, client rest.Interface, namespace, pod string, timeout, retry time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		id, err := OwnerUID(ctx, client, namespace, pod)
		if err == nil || final(err) {
			return id, err
		}
		zap.L().Debug("install not learned yet; trying again", zap.Error(err))
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(retry):
		}
	}
}

// final reports whether err is an answer asking again won't change.
func final(err error) bool {
	return errors.Is(err, errNoController) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
		apierrors.IsNotFound(err) || apierrors.IsBadRequest(err)
}
