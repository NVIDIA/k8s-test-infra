// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package delivery

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// DecodeResponse decodes one complete snapshot, permitting additive informational
// fields. Transport status and response size must be checked by the HTTP caller.
func DecodeResponse(data []byte, request Request) (Response, error) {
	// Zero is a valid tombstone generation; absence or null must not invent it.
	response := Response{Cursor: Cursor{RackDeliveryGeneration: -1}}
	if err := json.Unmarshal(data, &response); err != nil {
		return Response{}, fmt.Errorf("decode node configuration: %w", err)
	}
	if err := validateResponseEnvelope(data, response.State); err != nil {
		return Response{}, fmt.Errorf("decode node configuration envelope: %w", err)
	}
	if err := response.Validate(request); err != nil {
		return Response{}, err
	}
	return response, nil
}

func validateResponseEnvelope(data []byte, state State) error {
	// Keep the payload and informational fields under the existing JSON rules.
	dec := jsontext.NewDecoder(bytes.NewReader(data), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	fields, err := readEnvelopeFields(dec, "apiVersion", "node", "assignmentRevision", "rackDeliveryGeneration", "state", "rack", "configuration")
	if err != nil {
		return err
	}
	if state == Unassigned && (fields["rack"] || fields["configuration"]) {
		return errors.New("unassigned configuration must omit rack and configuration")
	}
	return nil
}

// Inspect member names in the original JSON, since struct decoding loses duplicates and presence.
func readEnvelopeFields(dec *jsontext.Decoder, known ...string) (map[string]bool, error) {
	opening, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}
	if opening.Kind() != jsontext.KindBeginObject {
		return nil, errors.New("expected a JSON object")
	}
	seen := make(map[string]bool, len(known))
	for dec.PeekKind() != jsontext.KindEndObject {
		key, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		name := key.String()
		if !slices.Contains(known, name) {
			if slices.ContainsFunc(known, func(canonical string) bool { return strings.EqualFold(name, canonical) }) {
				return nil, fmt.Errorf("noncanonical field name %q", name)
			}
			if err := dec.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate field %q", name)
		}
		seen[name] = true
		if err := readEnvelopeValue(dec, name); err != nil {
			return nil, fmt.Errorf("field %q: %w", name, err)
		}
	}
	_, err = dec.ReadToken()
	return seen, err
}

func readEnvelopeValue(dec *jsontext.Decoder, name string) error {
	if dec.PeekKind() == jsontext.KindBeginObject {
		switch name {
		case "node":
			_, err := readEnvelopeFields(dec, "nodeName", "nodeUID")
			return err
		case "rack":
			_, err := readEnvelopeFields(dec, "name", "uid", "nodeIndex")
			return err
		}
	}
	return dec.SkipValue()
}

// Validate checks the wire invariants and the request's identity and lower bound.
// It does not acknowledge application or prove server-side cache consistency.
func (r Response) Validate(request Request) error {
	if err := request.Validate(); err != nil {
		return fmt.Errorf("invalid configuration request: %w", err)
	}
	if r.APIVersion != APIVersion {
		return fmt.Errorf("unsupported apiVersion %q", r.APIVersion)
	}
	if r.Node != request.Node {
		return errors.New("response nodeName and nodeUID must match the request")
	}
	if err := r.Cursor.validate(); err != nil {
		return err
	}
	if request.LastApplied != nil && r.Cursor.Compare(*request.LastApplied) < 0 {
		return errors.New("configuration regresses the last-applied cursor")
	}
	return r.validateState()
}

func (r Response) validateState() error {
	switch r.State {
	case Assigned:
		if r.RackDeliveryGeneration == 0 {
			return errors.New("assigned configuration requires a positive rackDeliveryGeneration")
		}
		if err := r.Rack.validate(); err != nil {
			return err
		}
		if r.Configuration == nil {
			return errors.New("assigned configuration requires a payload")
		}
		return r.Configuration.validate()
	case Unassigned:
		if r.RackDeliveryGeneration != 0 || r.Rack != nil || r.Configuration != nil {
			return errors.New("unassigned configuration requires generation zero and no rack or payload")
		}
		return nil
	default:
		return fmt.Errorf("unsupported configuration state %q", r.State)
	}
}

func (r *RackReference) validate() error {
	if r == nil || r.Name == "" || r.UID == "" || r.NodeIndex == nil || *r.NodeIndex < 0 {
		return errors.New("assigned configuration requires an exact rack and nonnegative nodeIndex")
	}
	return nil
}

// ValidateSuccessor additionally checks publication invariants against an already
// validated, successfully applied snapshot from the same configured authority.
// Equality is safe to deduplicate only after application in this agent lifecycle.
func (r Response) ValidateSuccessor(applied Response) error {
	if err := r.Validate(Request{Node: applied.Node, LastApplied: &applied.Cursor}); err != nil {
		return err
	}
	if r.AssignmentRevision != applied.AssignmentRevision {
		return nil
	}
	if r.State != applied.State || !reflect.DeepEqual(r.Rack, applied.Rack) {
		return errors.New("assignment changed without advancing assignmentRevision")
	}
	if r.RackDeliveryGeneration != applied.RackDeliveryGeneration || reflect.DeepEqual(r.Configuration, applied.Configuration) {
		return nil
	}

	// Compare the receipt representation so omitted empty collections match
	// nil after reload. JSON preserves list order and the explicit empty
	// process override, which uses omitzero rather than omitempty.
	offered, err := json.Marshal(r.Configuration)
	if err != nil {
		return fmt.Errorf("encode offered configuration for comparison: %w", err)
	}
	previous, err := json.Marshal(applied.Configuration)
	if err != nil {
		return fmt.Errorf("encode applied configuration for comparison: %w", err)
	}
	if !bytes.Equal(offered, previous) {
		return errors.New("configuration changed at an equal delivery cursor")
	}
	return nil
}
