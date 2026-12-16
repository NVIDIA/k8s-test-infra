// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faultapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.uber.org/zap"
	sigsjson "sigs.k8s.io/json"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// maxBodyBytes caps a request body.
const maxBodyBytes = 64 << 10

// errNotStaged marks a profile the API cannot load, as before the agent has
// staged one. It is answered 503: the request may succeed later.
var errNotStaged = errors.New("cannot load the staged profile")

// conflictError is a request at odds with the GPU its target names. It is
// answered 409, as a target that names several GPUs is.
type conflictError string

func (e conflictError) Error() string { return string(e) }

// routes returns the API's routes. listener names the listener they serve on,
// unix or tcp, for the log of each change.
func (s *Server) routes(listener string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/gpus", s.listGPUs)
	mux.HandleFunc("GET /v1/overrides", s.listOverrides)
	mux.Handle("POST /v1/gpus/{target}/fail", s.change(listener, "fail", readFail))
	mux.Handle("POST /v1/gpus/{target}/metrics", s.change(listener, "metrics", readMetrics))
	mux.Handle("POST /v1/gpus/{target}/set", s.change(listener, "set", readSet))
	mux.Handle("DELETE /v1/gpus/{target}/overrides", s.change(listener, "reset", readReset))
	return mux
}

// gpusReply lists GPUs, as GET /v1/gpus answers.
type gpusReply struct {
	GPUs []mockctl.GPU `json:"gpus"`
}

// changeReply answers a change with the GPUs it applied to.
type changeReply struct {
	Action string        `json:"action"`
	GPUs   []mockctl.GPU `json:"gpus"`
}

// errorReply carries the error a request failed with.
type errorReply struct {
	Error string `json:"error"`
}

// listGPUs answers GET /v1/gpus with every GPU of the staged profile.
func (s *Server) listGPUs(w http.ResponseWriter, _ *http.Request) {
	cfg, err := s.loadProfile()
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, gpusReply{GPUs: mockctl.Inventory(cfg)})
}

// listOverrides answers GET /v1/overrides with the override document, which
// is empty while there is no file. The file is replaced by a rename, so the
// read needs no lock.
func (s *Server) listOverrides(w http.ResponseWriter, _ *http.Request) {
	doc, err := mockctl.Load(s.cfg.OverridesPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("load: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// loadProfile loads the profile the agent staged.
func (s *Server) loadProfile() (*engine.Config, error) {
	cfg, err := mockctl.LoadConfig(s.cfg.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotStaged, err)
	}
	return cfg, nil
}

// A change is what one request to a mutating route asks for: the mutation of
// the override document, and the serial the request expects its GPU to have,
// or "" to check none.
type change struct {
	serial string
	apply  mockctl.Mutation
}

// changeReader reads a mutating route's request into the change it asks for.
type changeReader func(w http.ResponseWriter, r *http.Request) (change, error)

// change returns a mutating route. Every one runs the same steps, and only
// read differs: it reads the request, resolves the target, checks the serial,
// writes the override document under its lock, logs the change and answers
// with the GPUs the change applied to.
func (s *Server) change(listener, action string, read changeReader) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spec := r.PathValue("target")
		gpus, err := s.apply(w, r, spec, read)
		if err != nil {
			status := statusOf(err)
			if status == http.StatusInternalServerError {
				zap.L().Error("fault API change failed",
					zap.String("action", action), zap.String("target", spec), zap.Error(err))
			}
			writeError(w, status, err)
			return
		}

		indices := make([]int, len(gpus))
		for i, gpu := range gpus {
			indices[i] = gpu.Index
		}
		zap.L().Info("fault API change",
			zap.String("action", action),
			zap.String("target", spec),
			zap.Ints("gpus", indices),
			zap.String("listener", listener),
			zap.String("remote", r.RemoteAddr),
		)
		writeJSON(w, http.StatusOK, changeReply{Action: action, GPUs: gpus})
	})
}

// apply carries out the change a request asks of the GPUs spec names, and
// returns those GPUs.
func (s *Server) apply(w http.ResponseWriter, r *http.Request, spec string, read changeReader) ([]mockctl.GPU, error) {
	c, err := read(w, r)
	if err != nil {
		return nil, err
	}
	cfg, err := s.loadProfile()
	if err != nil {
		return nil, err
	}
	target, err := mockctl.ResolveTarget(spec, cfg)
	if err != nil {
		return nil, err
	}
	gpus, err := targetGPUs(cfg, target)
	if err != nil {
		return nil, err
	}
	if err := checkSerial(c.serial, target, gpus); err != nil {
		return nil, err
	}
	if err := mockctl.Mutate(s.cfg.OverridesPath, mockctl.DeviceDefaults(cfg), target, c.apply); err != nil {
		return nil, err
	}
	return gpus, nil
}

// targetGPUs lists the GPUs target names: every GPU for all, or the one at its
// index. An index the agent does not serve is unknown, so a change never
// answers 200 for a fault that reaches no GPU, whatever let the target
// through.
func targetGPUs(cfg *engine.Config, target mockctl.Target) ([]mockctl.GPU, error) {
	inventory := mockctl.Inventory(cfg)
	if target.All {
		return inventory, nil
	}
	for _, gpu := range inventory {
		if gpu.Index == target.Index {
			return []mockctl.GPU{gpu}, nil
		}
	}
	return nil, fmt.Errorf("%w %d: not served", mockctl.ErrUnknownTarget, target.Index)
}

// checkSerial checks the serial a request expects the GPU it names to have, so
// a caller working from a stale inventory cannot change the wrong GPU. An
// empty serial checks nothing; a GPU without one matches none.
func checkSerial(serial string, target mockctl.Target, gpus []mockctl.GPU) error {
	if serial == "" {
		return nil
	}
	if target.All {
		return errors.New("serial needs a single-GPU target, not all")
	}
	if len(gpus) != 1 || gpus[0].Serial != serial {
		have := ""
		if len(gpus) == 1 {
			have = gpus[0].Serial
		}
		return conflictError(fmt.Sprintf("GPU %d has serial %q, not %q", target.Index, have, serial))
	}
	return nil
}

// statusOf maps the error a request failed with to its HTTP status. A request
// the API cannot carry out as given is the caller's mistake, 400, unless it
// is one of these.
func statusOf(err error) int {
	var tooLarge *http.MaxBytesError
	var conflict conflictError
	switch {
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errNotStaged):
		return http.StatusServiceUnavailable
	case errors.Is(err, mockctl.ErrUnknownTarget):
		return http.StatusNotFound
	case errors.Is(err, mockctl.ErrAmbiguousTarget), errors.As(err, &conflict):
		return http.StatusConflict
	case errors.Is(err, mockctl.ErrOverrideIO):
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

// readFail reads POST /v1/gpus/{target}/fail: the failure mode, which is
// required, and the Xid and call count of nvml-mock-ctl fail.
func readFail(w http.ResponseWriter, r *http.Request) (change, error) {
	var body struct {
		Mode       string `json:"mode"`
		Xid        uint64 `json:"xid,omitempty"`
		AfterCalls int    `json:"after_calls,omitempty"`
		Serial     string `json:"serial,omitempty"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return change{}, err
	}
	if body.Mode == "" {
		return change{}, errors.New("mode is required")
	}
	if body.AfterCalls < 0 {
		return change{}, fmt.Errorf("after_calls %d is negative", body.AfterCalls)
	}
	return change{serial: body.Serial, apply: func(doc *mockctl.Doc, target mockctl.Target, _ *engine.DeviceConfig) error {
		return doc.Fail(target, body.Mode, body.AfterCalls, body.Xid)
	}}, nil
}

// readMetrics reads POST /v1/gpus/{target}/metrics: the readings to pin, as
// the reading verbs of nvml-mock-ctl pin them.
func readMetrics(w http.ResponseWriter, r *http.Request) (change, error) {
	var body struct {
		mockctl.Metrics
		Serial string `json:"serial,omitempty"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return change{}, err
	}
	return change{serial: body.Serial, apply: func(doc *mockctl.Doc, target mockctl.Target, base *engine.DeviceConfig) error {
		patch, err := body.Patch(base)
		if err != nil {
			return err
		}
		doc.SetFields(target, patch)
		return nil
	}}, nil
}

// readSet reads POST /v1/gpus/{target}/set: nested device fields, written as
// nvml-mock-ctl set writes them once the schema accepts them.
func readSet(w http.ResponseWriter, r *http.Request) (change, error) {
	var body struct {
		Fields map[string]any `json:"fields,omitempty"`
		Serial string         `json:"serial,omitempty"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return change{}, err
	}
	if len(body.Fields) == 0 {
		return change{}, errors.New("no field given")
	}
	return change{serial: body.Serial, apply: func(doc *mockctl.Doc, target mockctl.Target, base *engine.DeviceConfig) error {
		if err := mockctl.Validate(base, body.Fields); err != nil {
			return fmt.Errorf("invalid: %w", err)
		}
		doc.SetFields(target, body.Fields)
		return nil
	}}, nil
}

// readReset reads DELETE /v1/gpus/{target}/overrides, which clears the
// target's overrides as nvml-mock-ctl reset does. It has no body.
func readReset(http.ResponseWriter, *http.Request) (change, error) {
	return change{apply: func(doc *mockctl.Doc, target mockctl.Target, _ *engine.DeviceConfig) error {
		doc.Reset(target)
		return nil
	}}, nil
}

// decodeBody decodes the request body into v: one JSON value of at most
// maxBodyBytes, whose keys are v's JSON field names exactly, each at most
// once. encoding/json matches keys regardless of case, so it would take "xId"
// for xid; the decoding that Kubernetes uses for strict API objects does not.
// An integer bound for an untyped field decodes as an int64.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("request body: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	var value json.RawMessage
	if err := dec.Decode(&value); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("request body: empty")
		}
		return fmt.Errorf("request body: %w", err)
	}
	switch _, err := dec.Token(); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return fmt.Errorf("request body: %w", err)
	default:
		return errors.New("request body: more than one JSON value")
	}

	strict, err := sigsjson.UnmarshalStrict(value, v)
	if err != nil {
		return fmt.Errorf("request body: %w", err)
	}
	if len(strict) > 0 {
		problems := make([]string, len(strict))
		for i, err := range strict {
			problems[i] = err.Error()
		}
		return fmt.Errorf("request body: %s", strings.Join(problems, "; "))
	}
	return nil
}

// writeJSON answers with status and v as JSON.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		zap.L().Debug("writing a fault API reply failed", zap.Error(err))
	}
}

// writeError answers with status and {"error": "<err>"}.
func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, errorReply{Error: err.Error()})
}
