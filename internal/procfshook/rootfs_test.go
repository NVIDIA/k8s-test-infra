// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procfshook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The rootfs is where the bundle's config.json says: containerd keeps it in
// the bundle, CRI-O in its storage.
func TestRootfsComesFromTheBundleConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, want string
	}{
		{"containerd", `{"root":{"path":"rootfs"}}`, "rootfs"},
		{"CRI-O", `{"root":{"path":"/var/lib/containers/storage/overlay/0123/merged"}}`, "/var/lib/containers/storage/overlay/0123/merged"},
		{"no config.json", "", "rootfs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bundle := t.TempDir()
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte(tc.config), 0o600))
			}
			want := tc.want
			if !filepath.IsAbs(want) {
				want = filepath.Join(bundle, want)
			}
			got, err := rootfsPath(bundle)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}

	bundle := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte(`{"root":{}}`), 0o600))
	_, err := rootfsPath(bundle)
	require.ErrorContains(t, err, "root.path")
}
