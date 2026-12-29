// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faultapi

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// The environment that makes the test binary the second writer of
// TestOtherProcessLosesNoUpdate: the override document it writes and the
// profile it resolves GPUs in.
const (
	helperOverridesEnv = "FAULTAPI_TEST_HELPER_OVERRIDES"
	helperConfigEnv    = "FAULTAPI_TEST_HELPER_CONFIG"
)

// gpusPerWriter is how many GPUs each process faults: the API the first
// ones, the helper process the rest.
const gpusPerWriter = 16

// The Xids the two writers give their faults, so the document shows which
// process wrote each.
const (
	apiXid    = 79
	helperXid = 48
)

// TestWriterHelperProcess is no test of its own. TestOtherProcessLosesNoUpdate
// runs the test binary again with only it selected and helperOverridesEnv
// set, and it is then the second process that writes the override document.
// It faults GPUs gpusPerWriter to 2*gpusPerWriter-1 as nvml-mock-ctl fail
// does, all at once, when its stdin closes.
func TestWriterHelperProcess(t *testing.T) {
	overrides := os.Getenv(helperOverridesEnv)
	if overrides == "" {
		t.Skip("runs only as the second writer of TestOtherProcessLosesNoUpdate")
	}
	cfg, err := mockctl.LoadConfig(os.Getenv(helperConfigEnv))
	require.NoError(t, err)
	base := mockctl.DeviceDefaults(cfg)

	start := make(chan struct{})
	var ready, wg sync.WaitGroup
	errs := make([]error, gpusPerWriter)
	for i := range errs {
		ready.Add(1)
		wg.Go(func() {
			ready.Done()
			<-start
			target, err := mockctl.ResolveTarget(strconv.Itoa(gpusPerWriter+i), cfg)
			if err != nil {
				errs[i] = err
				return
			}
			errs[i] = mockctl.Mutate(overrides, base, target,
				func(doc *mockctl.Doc, target mockctl.Target, _ *engine.DeviceConfig) error {
					return doc.Fail(target, engine.FailureModeLost, 0, helperXid)
				})
		})
	}
	ready.Wait()
	_, err = fmt.Fprintln(os.Stdout, "ready")
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, os.Stdin) // returns once the parent closes it
	require.NoError(t, err)
	close(start)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "GPU %d", gpusPerWriter+i)
	}
}

// nvml-mock-ctl and the fault API write one override document from two
// processes, and each holds the document's lock from load to write, so
// neither loses the other's update. The test binary, re-run as the second
// writer, faults half of 32 GPUs while the API faults the other half, all at
// once. The document ends with every fault, each with its writer's Xid.
func TestOtherProcessLosesNoUpdate(t *testing.T) {
	t.Parallel()
	cfg := staged(t, "h100")
	profile, err := os.ReadFile(cfg.ConfigPath)
	require.NoError(t, err)
	widened := strings.Replace(string(profile), "\nsystem:\n",
		fmt.Sprintf("\nsystem:\n  num_devices: %d\n", 2*gpusPerWriter), 1)
	require.NotEqual(t, string(profile), widened, "the profile has no system block to widen")
	require.NoError(t, os.WriteFile(cfg.ConfigPath, []byte(widened), 0o600))
	h := routes(t, cfg)

	helper := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWriterHelperProcess$")
	helper.Env = append(os.Environ(),
		helperOverridesEnv+"="+cfg.OverridesPath, helperConfigEnv+"="+cfg.ConfigPath)
	release, err := helper.StdinPipe()
	require.NoError(t, err)
	stdout, err := helper.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	helper.Stderr = &stderr
	require.NoError(t, helper.Start())

	// The helper says ready once its writers wait on its stdin.
	out := bufio.NewReader(stdout)
	var seen strings.Builder
	for {
		line, err := out.ReadString('\n')
		seen.WriteString(line)
		if line == "ready\n" {
			break
		}
		if err != nil {
			_ = helper.Wait()
			require.FailNow(t, "the helper exited before it was ready", "%s%s", seen.String(), stderr.String())
		}
	}

	start := make(chan struct{})
	var ready, wg sync.WaitGroup
	replies := make([]*httptest.ResponseRecorder, gpusPerWriter)
	for i := range replies {
		ready.Add(1)
		wg.Go(func() {
			ready.Done()
			<-start
			replies[i] = do(h, http.MethodPost, fmt.Sprintf("/v1/gpus/%d/fail", i),
				fmt.Sprintf(`{"mode":"lost","xid":%d}`, apiXid))
		})
	}
	ready.Wait()
	require.NoError(t, release.Close())
	close(start)
	wg.Wait()
	rest, err := io.ReadAll(out)
	require.NoError(t, err)
	require.NoError(t, helper.Wait(), "the helper failed:\n%s%s%s", seen.String(), rest, stderr.String())
	for i, rec := range replies {
		require.Equal(t, http.StatusOK, rec.Code, "GPU %d: %s", i, rec.Body.String())
	}

	doc := load(t, cfg)
	want := make(map[int]uint64, 2*gpusPerWriter)
	got := make(map[int]uint64, 2*gpusPerWriter)
	for i := range 2 * gpusPerWriter {
		want[i] = apiXid
		if i >= gpusPerWriter {
			want[i] = helperXid
		}
		got[i] = doc.FailureXid(i)
	}
	require.Equal(t, want, got, "an Xid of 0 is an update one writer lost")
}
