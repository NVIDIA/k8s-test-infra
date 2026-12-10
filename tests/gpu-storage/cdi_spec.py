# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
"""Write a CDI spec that gives containers the Mokka GPUs of this host.

Container engines that attach GPUs through CDI (podman, or docker with CDI
enabled) then hand a container the mock libraries and, per allocated GPU, its
/dev/nvidiaN node. The mock NVML shows only the GPUs whose nodes a container
sees, so each container sees exactly its allocation.

The GPUs are read through the mock libcuda in the driver root, so device
names follow the same UUIDs nvidia-smi and the CUDA driver API report.
"""

import argparse
import ctypes
import json
import os
import sys

CDI_KIND = "nvidia.com/gpu"
CONTAINER_ROOT = "/usr/local/mokka"


def discover_uuids(driver_root):
    """UUIDs of the GPUs in CUDA ordinal order, as GPU-xxxxxxxx-... strings."""
    os.environ["MOCK_NVML_CONFIG"] = os.path.join(driver_root, "config", "config.yaml")
    cuda = ctypes.CDLL(os.path.join(driver_root, "usr", "lib64", "libcuda.so.1"))
    if cuda.cuInit(0) != 0:
        raise RuntimeError("cuInit failed")
    count = ctypes.c_int()
    if cuda.cuDeviceGetCount(ctypes.byref(count)) != 0:
        raise RuntimeError("cuDeviceGetCount failed")
    uuids = []
    for i in range(count.value):
        raw = (ctypes.c_ubyte * 16)()
        if cuda.cuDeviceGetUuid_v2(raw, i) != 0:
            raise RuntimeError(f"cuDeviceGetUuid_v2({i}) failed")
        h = bytes(raw).hex()
        uuids.append(f"GPU-{h[:8]}-{h[8:12]}-{h[12:16]}-{h[16:20]}-{h[20:]}")
    return uuids


def build_spec(driver_root, uuids):
    # shortcut: the node for ordinal i is /dev/nvidia<i>, true for every
    # shipped profile; read minor_number from the profile if one diverges.
    # Each GPU answers to its index and its UUID, as in nvidia-ctk's specs:
    # docker's nvidia driver passes indices, CDI-native engines pass UUIDs.
    devices = [
        {"name": name, "containerEdits": {"deviceNodes": [{"path": f"/dev/nvidia{i}"}]}}
        for i, uuid in enumerate(uuids)
        for name in (str(i), uuid)
    ]
    mount_opts = ["ro", "nosuid", "nodev", "rbind"]
    return {
        "cdiVersion": "0.6.0",
        "kind": CDI_KIND,
        "devices": devices,
        "containerEdits": {
            "env": [
                f"LD_LIBRARY_PATH={CONTAINER_ROOT}/lib64",
                f"MOCK_NVML_CONFIG={CONTAINER_ROOT}/config/config.yaml",
            ],
            "mounts": [
                {"hostPath": os.path.join(driver_root, "usr", "lib64"),
                 "containerPath": f"{CONTAINER_ROOT}/lib64", "options": mount_opts},
                {"hostPath": os.path.join(driver_root, "config"),
                 "containerPath": f"{CONTAINER_ROOT}/config", "options": mount_opts},
            ],
        },
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--driver-root", required=True,
                        help="directory holding usr/lib64 (mock libraries) and config/config.yaml")
    parser.add_argument("--output", default="/etc/cdi/mokka-gpu.json")
    args = parser.parse_args()

    root = os.path.abspath(args.driver_root)
    spec = build_spec(root, discover_uuids(root))
    os.makedirs(os.path.dirname(os.path.abspath(args.output)), exist_ok=True)
    with open(args.output, "w") as f:
        json.dump(spec, f, indent=2)
    print(f"{args.output}: {len(spec['devices']) // 2} GPUs")
    return 0


if __name__ == "__main__":
    sys.exit(main())
