// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package libcublas_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSgemmMatchesReference(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skipf("requires linux, running on %s", runtime.GOOS)
	}
	bin, err := filepath.Abs("sgemm-check")
	require.NoError(t, err)
	if _, statErr := os.Stat(bin); statErr != nil {
		t.Skipf("sgemm-check not built: %v (run make -C shims/libcublas test)", statErr)
	}

	out, err := exec.Command(bin).Output()
	require.NoError(t, err)
	r := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if k, v, ok := bytes.Cut(sc.Bytes(), []byte("=")); ok {
			r[string(k)] = string(v)
		}
	}

	require.Equal(t, "120400", r["version"])
	require.Equal(t, "1", r["nn"], "A*B with beta 0 ignores NaN in C")
	require.Equal(t, "1", r["beta"], "alpha and beta scale and accumulate")
	require.Equal(t, "1", r["tt"], "transposed operands")
	require.Equal(t, "1", r["alpha0"], "alpha 0 must not read A")
	require.Equal(t, "7", r["bad_ld"], "CUBLAS_STATUS_INVALID_VALUE for lda < rows")
	require.Equal(t, "1", r["no_handle"], "CUBLAS_STATUS_NOT_INITIALIZED without a handle")
}
