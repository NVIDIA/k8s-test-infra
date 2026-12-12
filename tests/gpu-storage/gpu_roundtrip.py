# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
"""Move matrices storage -> GPU -> cuBLAS -> GPU -> storage and check them.

Runs in a container on a Mokka GPU with only the standard library, so any
Python image can run it. The data directory is meant to be on the storage
under test, so the check covers the storage path as well as the GPU path: the
operands are written and read back from storage before they reach the GPU,
and the product is written and read back before it is compared with a CPU
reference. Small integer matrices keep float32 arithmetic exact.

Prints one JSON object and exits non-zero on any mismatch or API failure.
"""

import argparse
import array
import ctypes
import json
import os
import sys
import tempfile


class APIError(RuntimeError):
    pass


def check(lib_name, call, result):
    if result != 0:
        raise APIError(f"{lib_name} {call} returned {result}")


def write_matrix(path, values):
    with open(path, "wb") as f:
        array.array("f", values).tofile(f)
        f.flush()
        os.fsync(f.fileno())


def read_matrix(path, count):
    data = array.array("f")
    with open(path, "rb") as f:
        data.fromfile(f, count)
    return data


def operands(n):
    """Column-major n x n matrices of small integers, distinct per run size."""
    a = [float((i * 7 + 3) % 11 - 5) for i in range(n * n)]
    b = [float((i * 5 + 1) % 13 - 6) for i in range(n * n)]
    return a, b


def reference(a, b, n):
    c = [0.0] * (n * n)
    for j in range(n):
        for i in range(n):
            c[j * n + i] = sum(a[p * n + i] * b[j * n + p] for p in range(n))
    return c


def device_identity(cuda, dev):
    name = ctypes.create_string_buffer(256)
    check("cuda", "cuDeviceGetName", cuda.cuDeviceGetName(name, 256, dev))
    uuid = (ctypes.c_ubyte * 16)()
    check("cuda", "cuDeviceGetUuid_v2", cuda.cuDeviceGetUuid_v2(uuid, dev))
    h = bytes(uuid).hex()
    return name.value.decode(), f"GPU-{h[:8]}-{h[8:12]}-{h[12:16]}-{h[16:20]}-{h[20:]}"


def gemm_on_gpu(cuda, cublas, a, b, n):
    size = n * n * 4
    ptrs = [ctypes.c_uint64() for _ in range(3)]
    for p in ptrs:
        check("cuda", "cuMemAlloc_v2", cuda.cuMemAlloc_v2(ctypes.byref(p), ctypes.c_size_t(size)))
    try:
        a_host = (ctypes.c_float * (n * n))(*a)
        b_host = (ctypes.c_float * (n * n))(*b)
        c_host = (ctypes.c_float * (n * n))()
        check("cuda", "cuMemcpyHtoD_v2(A)", cuda.cuMemcpyHtoD_v2(ptrs[0], a_host, ctypes.c_size_t(size)))
        check("cuda", "cuMemcpyHtoD_v2(B)", cuda.cuMemcpyHtoD_v2(ptrs[1], b_host, ctypes.c_size_t(size)))

        handle = ctypes.c_void_p()
        check("cublas", "cublasCreate_v2", cublas.cublasCreate_v2(ctypes.byref(handle)))
        one, zero = ctypes.c_float(1.0), ctypes.c_float(0.0)
        check("cublas", "cublasSgemm_v2", cublas.cublasSgemm_v2(
            handle, 0, 0, n, n, n, ctypes.byref(one),
            ctypes.c_void_p(ptrs[0].value), n, ctypes.c_void_p(ptrs[1].value), n,
            ctypes.byref(zero), ctypes.c_void_p(ptrs[2].value), n))
        check("cublas", "cublasDestroy_v2", cublas.cublasDestroy_v2(handle))

        check("cuda", "cuMemcpyDtoH_v2(C)", cuda.cuMemcpyDtoH_v2(c_host, ptrs[2], ctypes.c_size_t(size)))
        result = list(c_host)
    finally:
        # Runs on failure too, where an error from the copy or GEMM propagates
        # and a free failure would only hide it, so it is reported only here.
        freed = [cuda.cuMemFree_v2(p) for p in ptrs]
    bad = [r for r in freed if r != 0]
    if bad:
        raise APIError(f"cuda cuMemFree_v2 returned {bad[0]}")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data-dir", required=True, help="directory on the storage under test")
    parser.add_argument("--size", type=int, default=64, help="matrix order")
    parser.add_argument("--device", type=int, default=0, help="CUDA device ordinal")
    args = parser.parse_args()
    n = args.size

    report = {"size": n, "data_dir": args.data_dir}
    try:
        cuda = ctypes.CDLL("libcuda.so.1")
        cublas = ctypes.CDLL("libcublas.so.12")
        cuda.cuMemcpyHtoD_v2.argtypes = [ctypes.c_uint64, ctypes.c_void_p, ctypes.c_size_t]
        cuda.cuMemcpyDtoH_v2.argtypes = [ctypes.c_void_p, ctypes.c_uint64, ctypes.c_size_t]
        cuda.cuMemFree_v2.argtypes = [ctypes.c_uint64]

        check("cuda", "cuInit", cuda.cuInit(0))
        count = ctypes.c_int()
        check("cuda", "cuDeviceGetCount", cuda.cuDeviceGetCount(ctypes.byref(count)))
        dev = ctypes.c_int()
        check("cuda", "cuDeviceGet", cuda.cuDeviceGet(ctypes.byref(dev), args.device))
        ctx = ctypes.c_void_p()
        check("cuda", "cuDevicePrimaryCtxRetain", cuda.cuDevicePrimaryCtxRetain(ctypes.byref(ctx), dev))
        check("cuda", "cuCtxSetCurrent", cuda.cuCtxSetCurrent(ctx))
        report["visible_gpus"] = count.value
        report["gpu"], report["uuid"] = device_identity(cuda, dev)

        a, b = operands(n)
        os.makedirs(args.data_dir, exist_ok=True)
        # A directory per run, so runs sharing the storage never read each other's files.
        run_dir = tempfile.mkdtemp(prefix="run-", dir=args.data_dir)
        report["run_dir"] = run_dir
        paths = {k: os.path.join(run_dir, f"{k}-{n}.f32") for k in ("a", "b", "c")}
        write_matrix(paths["a"], a)
        write_matrix(paths["b"], b)
        a_read = read_matrix(paths["a"], n * n)
        b_read = read_matrix(paths["b"], n * n)
        report["operands_intact"] = list(a_read) == a and list(b_read) == b

        c = gemm_on_gpu(cuda, cublas, list(a_read), list(b_read), n)
        write_matrix(paths["c"], c)
        c_read = read_matrix(paths["c"], n * n)
        want = reference(a, b, n)
        mismatches = sum(1 for got, w in zip(c_read, want) if got != w)
        report["mismatches"] = mismatches
        report["ok"] = report["operands_intact"] and mismatches == 0
    except (APIError, OSError, EOFError) as e:
        report["ok"] = False
        report["error"] = str(e)

    print(json.dumps(report))
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
