# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
import unittest

from cdi_spec import CDI_KIND, build_spec


class BuildSpecTest(unittest.TestCase):
    def test_one_device_per_gpu_with_its_node(self):
        spec = build_spec("/opt/root", ["GPU-a", "GPU-b"])
        self.assertEqual(spec["kind"], CDI_KIND)
        self.assertEqual([d["name"] for d in spec["devices"]], ["0", "GPU-a", "1", "GPU-b"])
        self.assertEqual(spec["devices"][3]["containerEdits"]["deviceNodes"], [{"path": "/dev/nvidia1"}])

    def test_libraries_and_profile_reach_every_container(self):
        edits = build_spec("/opt/root", ["GPU-a"])["containerEdits"]
        self.assertEqual({m["hostPath"] for m in edits["mounts"]}, {"/opt/root/usr/lib64", "/opt/root/config"})
        self.assertIn("MOCK_NVML_CONFIG=/usr/local/mokka/config/config.yaml", edits["env"])


if __name__ == "__main__":
    unittest.main()
