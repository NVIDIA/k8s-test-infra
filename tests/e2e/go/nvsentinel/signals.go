// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nvsentinel

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// The checks of NVSentinel's NIC health monitor. NVSentinel's platform
// connector names a node condition, and the type of a node Event, after the
// check that raised it.
const (
	InfiniBandStateCheck       = "InfiniBandStateCheck"
	InfiniBandDegradationCheck = "InfiniBandDegradationCheck"
	InfiniBandCharDeviceCheck  = "InfiniBandCharDeviceCheck"
	EthernetStateCheck         = "EthernetStateCheck"
	EthernetDegradationCheck   = "EthernetDegradationCheck"
)

// EventNamespace is where the platform connector records the Events of
// non-fatal checks.
const EventNamespace = "default"

// A fatal event sets its check's node condition True and adds its message;
// a recovery removes the message, and the condition goes False once none is
// left. A non-fatal event becomes a node Event and leaves the condition as
// it is.

// Node is the part of a Kubernetes Node the NVSentinel e2e reads.
type Node struct {
	Spec struct {
		Unschedulable bool `json:"unschedulable"`
	} `json:"spec"`
	Status struct {
		Conditions []Condition `json:"conditions"`
	} `json:"status"`
}

// Condition is a node condition.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// ParseNode reads `kubectl get node -o json`.
func ParseNode(data []byte) (Node, error) {
	var n Node
	if err := json.Unmarshal(data, &n); err != nil {
		return Node{}, fmt.Errorf("parse node: %w", err)
	}
	return n, nil
}

// Condition is the node's condition for check, if the monitor has reported
// that check on the node.
func (n Node) Condition(check string) (Condition, bool) {
	for _, c := range n.Status.Conditions {
		if c.Type == check {
			return c, true
		}
	}
	return Condition{}, false
}

// Failing reports whether check's condition is True with a message naming
// entity, as Port or Device spell it.
func (n Node) Failing(check string, entity *regexp.Regexp) bool {
	c, ok := n.Condition(check)
	return ok && c.Status == "True" && entity.MatchString(c.Message)
}

// Port matches the NIC monitor's name for an RDMA port, such as
// "mlx5_0 port 1", and not another device or port that starts the same.
func Port(device string, port int) *regexp.Regexp {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(fmt.Sprintf("%s port %d", device, port)) + `\b`)
}

// Device matches an RDMA device's name, and not another device that starts
// the same, such as mlx5_10 for mlx5_1.
func Device(device string) *regexp.Regexp {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(device) + `\b`)
}

// Event is the part of a Kubernetes Event the NVSentinel e2e reads.
type Event struct {
	// Type is the check's name for an NVSentinel event.
	Type           string    `json:"type"`
	Reason         string    `json:"reason"`
	Message        string    `json:"message"`
	LastTimestamp  time.Time `json:"lastTimestamp"`
	InvolvedObject struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"involvedObject"`
}

// ParseEvents reads `kubectl get events -o json`.
func ParseEvents(data []byte) ([]Event, error) {
	var list struct {
		Items []Event `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse events: %w", err)
	}
	return list.Items, nil
}

// NonFatal returns the events check raised on node since since, whose
// message names entity and holds every one of words, such as a counter's
// name. The platform connector records only non-fatal events this way.
func NonFatal(events []Event, node, check string, entity *regexp.Regexp, since time.Time, words ...string) []Event {
	var out []Event
	for _, e := range events {
		if e.InvolvedObject.Kind != "Node" || e.InvolvedObject.Name != node || e.Type != check ||
			e.LastTimestamp.Before(since) || !entity.MatchString(e.Message) {
			continue
		}
		all := true
		for _, w := range words {
			all = all && strings.Contains(e.Message, w)
		}
		if all {
			out = append(out, e)
		}
	}
	return out
}

// Gauge reads the value of the sample of metric whose labels include
// labels, from a Prometheus text exposition such as node_exporter serves. It
// reports false when no sample matches.
func Gauge(exposition, metric string, labels map[string]string) (float64, bool, error) {
	values, err := Samples(exposition, metric, labels)
	if err != nil || len(values) == 0 {
		return 0, false, err
	}
	return values[0], true, nil
}

// Samples reads the values of every sample of metric whose labels include
// labels, in the exposition's order.
func Samples(exposition, metric string, labels map[string]string) ([]float64, error) {
	p := expfmt.NewTextParser(model.UTF8Validation)
	families, err := p.TextToMetricFamilies(strings.NewReader(exposition))
	if err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	var values []float64
	for _, m := range families[metric].GetMetric() {
		if !hasLabels(m, labels) {
			continue
		}
		switch {
		case m.GetGauge() != nil:
			values = append(values, m.GetGauge().GetValue())
		case m.GetUntyped() != nil:
			values = append(values, m.GetUntyped().GetValue())
		case m.GetCounter() != nil:
			values = append(values, m.GetCounter().GetValue())
		}
	}
	return values, nil
}

func hasLabels(m *dto.Metric, want map[string]string) bool {
	found := 0
	for _, l := range m.GetLabel() {
		if v, ok := want[l.GetName()]; ok && v == l.GetValue() {
			found++
		}
	}
	return found == len(want)
}
