// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faultapi

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

// shippedProfiles is where the chart keeps the profiles a node serves.
const shippedProfiles = "../../deployments/nvml-mock/helm/nvml-mock/profiles"

// staged returns a Config whose profile is a copy of the named shipped
// profile, as the agent stages it, beside an overrides file that does not
// exist yet.
func staged(t *testing.T, profile string) Config {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(shippedProfiles, profile+".yaml"))
	require.NoError(t, err)

	dir := t.TempDir()
	cfg := Config{
		ConfigPath:    filepath.Join(dir, "config.yaml"),
		OverridesPath: filepath.Join(dir, "overrides.yaml"),
	}
	require.NoError(t, os.WriteFile(cfg.ConfigPath, data, 0o600))
	return cfg
}

// routes returns the handler the socket serves for cfg.
func routes(t *testing.T, cfg Config) http.Handler {
	t.Helper()
	srv, err := New(cfg)
	require.NoError(t, err)
	return srv.Handler()
}

// do sends one request through h.
func do(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

// errorOf returns the text of a JSON error reply.
func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var reply struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply), rec.Body.String())
	require.NotEmpty(t, reply.Error, rec.Body.String())
	return reply.Error
}

// load reads back the overrides file the API wrote.
func load(t *testing.T, cfg Config) *mockctl.Doc {
	t.Helper()
	doc, err := mockctl.Load(cfg.OverridesPath)
	require.NoError(t, err)
	return doc
}

// The h100 GPUs the tests name, as GET /v1/gpus lists them.
const (
	h100GPU0 = `{"index":0,"uuid":"GPU-01000100-0000-0000-0000-000000000000","serial":"1562821083900","bdf":"0000:1A:00.0"}`
	h100GPU1 = `{"index":1,"uuid":"GPU-01000100-0000-0000-0000-000000000001","serial":"1562821083901","bdf":"0000:1B:00.0"}`
	h100GPU2 = `{"index":2,"uuid":"GPU-01000100-0000-0000-0000-000000000002","serial":"1562821083902","bdf":"0000:4A:00.0"}`
)

// A fail names its GPU by serial, and the reply lists the GPU it resolved.
func TestFailBySerial(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/serial:1562821083900/fail",
		`{"mode":"fallen_off_bus","xid":79}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"action":"fail","gpus":[`+h100GPU0+`]}`, rec.Body.String())
	doc := load(t, cfg)
	require.Equal(t, uint64(79), doc.FailureXid(0))
	require.Equal(t, map[string]map[string]any{
		"0": {"failure": map[string]any{"mode": "fallen_off_bus", "xid": map[string]any{"code": float64(79)}}},
	}, doc.Devices)
}

// The two GPUs of a GB200 superchip share a serial, which names neither.
func TestFailAmbiguousSerialIs409(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "gb200")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/serial:1562849103700/fail", `{"mode":"lost"}`)

	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, errorOf(t, rec), "0, 1")
	require.NoFileExists(t, cfg.OverridesPath)
}

// A serial in the body must be the serial of the GPU the target names, so a
// caller holding a stale inventory cannot fault the wrong GPU.
func TestFailSerialCrossCheck(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/bdf:0000:1B:00.0/fail",
		`{"mode":"lost","serial":"1562821083900"}`)

	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, `GPU 1 has serial "1562821083901", not "1562821083900"`, errorOf(t, rec))
	require.NoFileExists(t, cfg.OverridesPath)
}

// A matching serial passes the check.
func TestFailSerialCrossCheckMatches(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/1/fail", `{"mode":"lost","serial":"1562821083901"}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"action":"fail","gpus":[`+h100GPU1+`]}`, rec.Body.String())
	require.Contains(t, load(t, cfg).Devices, "1")
}

// A GPU whose profile declares no serial matches no serial a request
// expects: the caller's inventory named another GPU, or another profile.
func TestFailSerialCrossCheckWithoutASerial(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")
	require.NoError(t, os.WriteFile(cfg.ConfigPath, []byte(`version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-00000000-0000-0000-0000-000000000000"
    pci:
      bus_id: "0000:1A:00.0"
`), 0o600))

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/0/fail", `{"mode":"lost","serial":"1562821083900"}`)

	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, `GPU 0 has serial "", not "1562821083900"`, errorOf(t, rec))
	require.NoFileExists(t, cfg.OverridesPath)
}

// A misspelled field fails the whole request rather than being dropped.
func TestUnknownFieldIs400(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/0/fail", `{"mode":"lost","xId":79}`)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, errorOf(t, rec), "xId")
	require.NoFileExists(t, cfg.OverridesPath)
}

// A body over 64 KiB is refused, whatever it holds.
func TestBodyTooLargeIs413(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/0/fail",
		`{"mode":"lost","serial":"`+strings.Repeat("1", 65<<10)+`"}`)

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	errorOf(t, rec)
	require.NoFileExists(t, cfg.OverridesPath)
}

// A target carries a slash as %2F, as Part 2's vm:<name>/<index> needs: the
// route matches and the target names no GPU, so the reply is the API's JSON
// 404, not the mux's.
func TestUnknownTargetIs404JSON(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/vm:a%2F1/fail", `{"mode":"lost"}`)

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, `cannot resolve GPU target "vm:a/1" (not 'all', an index, a known UUID, serial:<serial> or bdf:<bus id>)`, errorOf(t, rec))
	require.NoFileExists(t, cfg.OverridesPath)
}

// stagedServing is staged with the profile's system.num_devices set to n, as
// the agent stages it when GPU_COUNT serves fewer GPUs than the profile lists:
// the devices past n stay in the list.
func stagedServing(t *testing.T, profile string, n int) Config {
	t.Helper()
	cfg := staged(t, profile)
	data, err := os.ReadFile(cfg.ConfigPath)
	require.NoError(t, err)
	trimmed := strings.Replace(string(data), "\nsystem:\n", fmt.Sprintf("\nsystem:\n  num_devices: %d\n", n), 1)
	require.NotEqual(t, string(data), trimmed, "%s.yaml has no system block", profile)
	require.NoError(t, os.WriteFile(cfg.ConfigPath, []byte(trimmed), 0o600))
	return cfg
}

// A GPU past the served count is not there, though the staged profile still
// lists its UUID, serial and bus ID. A change that names it, by any kind of
// target, answers 404 and writes nothing, so no fault waits in the overrides
// for the count to grow. GPU 6 of h100.yaml is past a count of 4.
func TestChangePastTheServedCountIs404(t *testing.T) {
	t.Parallel()

	for _, target := range []string{
		"6", "GPU-01000100-0000-0000-0000-000000000006", "serial:1562821083906", "bdf:0000:CA:00.0",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			cfg := stagedServing(t, "h100", 4)

			rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/"+target+"/fail", `{"mode":"lost"}`)

			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			errorOf(t, rec)
			require.NoFileExists(t, cfg.OverridesPath)
		})
	}
}

// The API's own guard behind ResolveTarget: a target that names no GPU the
// agent serves is unknown, so a change is refused rather than answered 200
// with no GPUs. all names every served GPU, and an index one.
func TestTargetGPUsRefusesAnUnservedGPU(t *testing.T) {
	t.Parallel()
	cfg, err := mockctl.LoadConfig(stagedServing(t, "h100", 4).ConfigPath)
	require.NoError(t, err)

	_, err = targetGPUs(cfg, mockctl.Target{Index: 6})
	require.ErrorIs(t, err, mockctl.ErrUnknownTarget)
	require.EqualError(t, err, "unknown GPU 6: not served")

	gpus, err := targetGPUs(cfg, mockctl.Target{Index: 3})
	require.NoError(t, err)
	require.Equal(t, []int{3}, indices(gpus))

	gpus, err = targetGPUs(cfg, mockctl.Target{All: true})
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2, 3}, indices(gpus))
}

// indices lists the index of each GPU.
func indices(gpus []mockctl.GPU) []int {
	out := make([]int, len(gpus))
	for i, gpu := range gpus {
		out[i] = gpu.Index
	}
	return out
}

// Until the agent stages the profile there are no GPUs to list.
func TestNotStagedIs503(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := Config{
		ConfigPath:    filepath.Join(dir, "config.yaml"),
		OverridesPath: filepath.Join(dir, "overrides.yaml"),
	}
	h := routes(t, cfg)

	for _, tc := range []struct{ method, target, body string }{
		{method: http.MethodGet, target: "/v1/gpus"},
		{method: http.MethodPost, target: "/v1/gpus/0/fail", body: `{"mode":"lost"}`},
	} {
		rec := do(h, tc.method, tc.target, tc.body)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s: %s", tc.method, tc.target, rec.Body.String())
		errorOf(t, rec)
	}
	require.NoFileExists(t, cfg.OverridesPath)
}

// Metrics pin readings on one GPU, the overrides show them, and a DELETE on
// the GPU's overrides clears them.
func TestMetricsAndResetRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")
	h := routes(t, cfg)

	rec := do(h, http.MethodPost, "/v1/gpus/2/metrics", `{"temp":91}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"action":"metrics","gpus":[`+h100GPU2+`]}`, rec.Body.String())

	rec = do(h, http.MethodGet, "/v1/overrides", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var doc mockctl.Doc
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	require.Contains(t, doc.Devices, "2")
	require.Equal(t, map[string]any{"temperature_gpu_c": float64(91)}, doc.Devices["2"]["thermal"])

	rec = do(h, http.MethodDelete, "/v1/gpus/2/overrides", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"action":"reset","gpus":[`+h100GPU2+`]}`, rec.Body.String())

	rec = do(h, http.MethodGet, "/v1/overrides", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	doc = mockctl.Doc{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	require.NotContains(t, doc.Devices, "2")
}

// set writes nested schema fields as given.
func TestSetWritesFields(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/1/set",
		`{"fields":{"clocks":{"sm_current":1500}},"serial":"1562821083901"}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"action":"set","gpus":[`+h100GPU1+`]}`, rec.Body.String())
	require.Equal(t, map[string]map[string]any{
		"1": {"clocks": map[string]any{"sm_current": float64(1500)}},
	}, load(t, cfg).Devices)
}

// The all target lists every GPU and writes the shared bucket.
func TestAllListsEveryGPU(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "gb200")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/all/fail", `{"mode":"lost"}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"action":"fail","gpus":`+gb200GPUs+`}`, rec.Body.String())
	doc := load(t, cfg)
	require.Equal(t, map[string]any{"failure": map[string]any{"mode": "lost"}}, doc.All)
	require.Empty(t, doc.Devices)
}

// gb200GPUs is the inventory of gb200.yaml: the GPUs of each superchip share
// a serial.
const gb200GPUs = `[
	{"index":0,"uuid":"GPU-b200b200-0000-0000-0000-000000000000","serial":"1562849103700","bdf":"0000:0A:00.0"},
	{"index":1,"uuid":"GPU-b200b200-0000-0000-0000-000000000001","serial":"1562849103700","bdf":"0000:0B:00.0"},
	{"index":2,"uuid":"GPU-b200b200-0000-0000-0000-000000000002","serial":"1562849103701","bdf":"0000:4A:00.0"},
	{"index":3,"uuid":"GPU-b200b200-0000-0000-0000-000000000003","serial":"1562849103701","bdf":"0000:4B:00.0"}
]`

// GET /v1/gpus lists every GPU under each name a target accepts.
func TestGPUsInventory(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "gb200")

	rec := do(routes(t, cfg), http.MethodGet, "/v1/gpus", "")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"gpus":`+gb200GPUs+`}`, rec.Body.String())
}

// Without an overrides file there are no overrides, which is no error.
func TestOverridesWithoutAFile(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodGet, "/v1/overrides", "")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{}`, rec.Body.String())
}

// A request the API cannot carry out as given is the caller's mistake, 400,
// and writes nothing: a malformed target, a serial check on all GPUs, bad
// JSON, and a value the verb or the schema refuses.
func TestBadRequestIs400(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, method, target, body, want string }{
		{
			name: "malformed target", method: http.MethodPost, target: "/v1/gpus/bdf:zz/fail", body: `{"mode":"lost"}`,
			want: `bdf target "zz" is not a PCI bus ID (expected DDDD:BB:DD.F, DDDDDDDD:BB:DD.F or BB:DD.F)`,
		},
		{
			name: "serial with all", method: http.MethodPost, target: "/v1/gpus/all/fail",
			body: `{"mode":"lost","serial":"1562821083900"}`,
			want: "serial needs a single-GPU target, not all",
		},
		{
			name: "no body", method: http.MethodPost, target: "/v1/gpus/0/fail",
			want: "request body: empty",
		},
		{
			name: "not JSON", method: http.MethodPost, target: "/v1/gpus/0/fail", body: `mode=lost`,
			want: "request body: invalid character 'm' looking for beginning of value",
		},
		{
			name: "data after the JSON", method: http.MethodPost, target: "/v1/gpus/0/fail", body: `{"mode":"lost"}{}`,
			want: "request body: more than one JSON value",
		},
		{
			name: "no mode", method: http.MethodPost, target: "/v1/gpus/0/fail", body: `{"xid":79}`,
			want: "mode is required",
		},
		{
			name: "unknown mode", method: http.MethodPost, target: "/v1/gpus/0/fail", body: `{"mode":"melted"}`,
			want: `invalid mode "melted" (want healthy|lost|fallen_off_bus|ecc_uncorrectable)`,
		},
		{
			name: "negative after_calls", method: http.MethodPost, target: "/v1/gpus/0/fail",
			body: `{"mode":"lost","after_calls":-1}`,
			want: "after_calls -1 is negative",
		},
		{
			name: "metric out of range", method: http.MethodPost, target: "/v1/gpus/0/metrics", body: `{"temp":500}`,
			want: "temp 500 out of range [0,200]",
		},
		{
			name: "no metric", method: http.MethodPost, target: "/v1/gpus/0/metrics", body: `{}`,
			want: "no metric given",
		},
		{
			name: "no field", method: http.MethodPost, target: "/v1/gpus/0/set", body: `{"fields":{}}`,
			want: "no field given",
		},
		{
			name: "a field the schema lacks", method: http.MethodPost, target: "/v1/gpus/0/set",
			body: `{"fields":{"temperature":"hot"}}`,
			want: `invalid: decoding merged config: json: unknown field "temperature"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := staged(t, "h100")

			rec := do(routes(t, cfg), tc.method, tc.target, tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, errorOf(t, rec))
			require.NoFileExists(t, cfg.OverridesPath)
		})
	}
}

// A route called with the wrong method is the mux's 405.
func TestWrongMethodIs405(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")

	rec := do(routes(t, cfg), http.MethodGet, "/v1/gpus/0/fail", "")

	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
	require.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
}

// An overrides file the API cannot lock, load or write is the node's fault,
// not the caller's.
func TestOverrideIOIs500(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")
	parent := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(parent, nil, 0o600))
	cfg.OverridesPath = filepath.Join(parent, "overrides.yaml")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/0/fail", `{"mode":"lost"}`)

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Equal(t, "lock: mkdir "+parent+": not a directory", errorOf(t, rec))
}

// Each mutation is logged at info with what it did, to which GPUs, and who
// asked.
func TestMutationIsLogged(t *testing.T) {
	// Not parallel: the test replaces the global logger.
	core, logs := observer.New(zapcore.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	cfg := staged(t, "gb200")

	rec := do(routes(t, cfg), http.MethodPost, "/v1/gpus/bdf:0000:4B:00.0/fail", `{"mode":"lost"}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	entries := logs.FilterMessage("fault API change").AllUntimed()
	require.Len(t, entries, 1)
	require.Equal(t, zapcore.InfoLevel, entries[0].Level)
	require.Equal(t, map[string]any{
		"action":   "fail",
		"target":   "bdf:0000:4B:00.0",
		"gpus":     []any{3},
		"listener": "unix",
		"remote":   "192.0.2.1:1234",
	}, entries[0].ContextMap())
}

// A change over TLS is logged as one from the tcp listener, with the client's
// loopback address.
func TestTCPChangeIsLogged(t *testing.T) {
	// Not parallel: the test replaces the global logger.
	core, logs := observer.New(zapcore.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	srv, roots := tlsServer(t, staged(t, "h100"), "")
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"https://"+srv.TCPAddr().String()+"/v1/gpus/1/fail", strings.NewReader(`{"mode":"lost"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer s3cret")

	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Equal(t, http.StatusOK, resp.StatusCode)
	entries := logs.FilterMessage("fault API change").AllUntimed()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, "tcp", fields["listener"])
	require.Equal(t, []any{1}, fields["gpus"])
	remote, ok := fields["remote"].(string)
	require.True(t, ok, "remote is %T", fields["remote"])
	host, _, err := net.SplitHostPort(remote)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
}
