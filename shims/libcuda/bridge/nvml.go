// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

/*
#cgo CFLAGS: -D_GNU_SOURCE
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <libgen.h>
#include <stdio.h>
#include <string.h>

// The NVML structures this file reads, laid out as documented in
// https://docs.nvidia.com/deploy/nvml-api/index.html
typedef struct {
	char busIdLegacy[16];
	unsigned int domain, bus, device, pciDeviceId, pciSubSystemId;
	char busId[32];
} mock_nvml_pci_t;
typedef struct { unsigned long long total, free, used; } mock_nvml_mem_t;
typedef void *mock_nvml_dev_t;

typedef struct {
	char name[96];
	char uuid[96];
	unsigned int domain, bus, device;
	unsigned long long total;
	int major, minor;
	unsigned int cores;
} mock_gpu_t;

#define NVML_ERROR_NOT_SUPPORTED 3
// MOCK_NVML_MISSING marks "no NVML library", outside NVML's own codes.
#define MOCK_NVML_MISSING -1

static void *nvml;

// mock_nvml_open loads the NVML staged beside this library first, the mock the
// node agent ships with it, then whatever the loader finds.
static int mock_nvml_open(void) {
	Dl_info info;
	char path[4096];
	if (nvml != NULL) {
		return 0;
	}
	if (dladdr((void *)mock_nvml_open, &info) != 0 && info.dli_fname != NULL) {
		char lib[4096];
		snprintf(path, sizeof(path), "%s", info.dli_fname);
		snprintf(lib, sizeof(lib), "%s/libnvidia-ml.so.1", dirname(path));
		nvml = dlopen(lib, RTLD_NOW | RTLD_LOCAL);
	}
	if (nvml == NULL) {
		nvml = dlopen("libnvidia-ml.so.1", RTLD_NOW | RTLD_LOCAL);
	}
	return nvml == NULL ? MOCK_NVML_MISSING : 0;
}

typedef int (*init_fn)(void);
typedef int (*count_fn)(unsigned int *);
typedef int (*version_fn)(int *);
typedef int (*handle_fn)(unsigned int, mock_nvml_dev_t *);
typedef int (*str_fn)(mock_nvml_dev_t, char *, unsigned int);
typedef int (*pci_fn)(mock_nvml_dev_t, mock_nvml_pci_t *);
typedef int (*mem_fn)(mock_nvml_dev_t, mock_nvml_mem_t *);
typedef int (*cc_fn)(mock_nvml_dev_t, int *, int *);
typedef int (*uint_fn)(mock_nvml_dev_t, unsigned int *);

// sym resolves an NVML entry point; a missing one reads as MOCK_NVML_MISSING.
static void *sym(const char *name) {
	return dlsym(nvml, name);
}

static int mock_nvml_init(unsigned int *count, int *cuda_version) {
	init_fn init;
	count_fn get_count;
	version_fn get_version;
	int r;

	if ((r = mock_nvml_open()) != 0) {
		return r;
	}
	init = (init_fn)sym("nvmlInit_v2");
	get_count = (count_fn)sym("nvmlDeviceGetCount_v2");
	get_version = (version_fn)sym("nvmlSystemGetCudaDriverVersion_v2");
	if (init == NULL || get_count == NULL) {
		return MOCK_NVML_MISSING;
	}
	if ((r = init()) != 0 || (r = get_count(count)) != 0) {
		return r;
	}
	if (get_version == NULL || get_version(cuda_version) != 0) {
		*cuda_version = 0;
	}
	return 0;
}

static int mock_nvml_gpu(unsigned int index, mock_gpu_t *g) {
	handle_fn get_handle = (handle_fn)sym("nvmlDeviceGetHandleByIndex_v2");
	str_fn get_name = (str_fn)sym("nvmlDeviceGetName");
	str_fn get_uuid = (str_fn)sym("nvmlDeviceGetUUID");
	pci_fn get_pci = (pci_fn)sym("nvmlDeviceGetPciInfo_v3");
	mem_fn get_mem = (mem_fn)sym("nvmlDeviceGetMemoryInfo");
	cc_fn get_cc = (cc_fn)sym("nvmlDeviceGetCudaComputeCapability");
	uint_fn get_cores = (uint_fn)sym("nvmlDeviceGetNumGpuCores");
	mock_nvml_dev_t dev;
	mock_nvml_pci_t pci;
	mock_nvml_mem_t mem;
	int r;

	memset(g, 0, sizeof(*g));
	if (get_handle == NULL || get_name == NULL || get_uuid == NULL || get_pci == NULL ||
	    get_mem == NULL || get_cc == NULL) {
		return MOCK_NVML_MISSING;
	}
	if ((r = get_handle(index, &dev)) != 0 ||
	    (r = get_name(dev, g->name, sizeof(g->name))) != 0 ||
	    (r = get_uuid(dev, g->uuid, sizeof(g->uuid))) != 0 ||
	    (r = get_pci(dev, &pci)) != 0 ||
	    (r = get_mem(dev, &mem)) != 0 ||
	    (r = get_cc(dev, &g->major, &g->minor)) != 0) {
		return r;
	}
	// Profiles without a core count answer NOT_SUPPORTED; SMCount handles 0.
	if (get_cores != NULL) {
		r = get_cores(dev, &g->cores);
		if (r != 0 && r != NVML_ERROR_NOT_SUPPORTED) {
			return r;
		}
	}
	g->domain = pci.domain;
	g->bus = pci.bus;
	g->device = pci.device;
	g->total = mem.total;
	return 0;
}
*/
import "C"

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/k8s-test-infra/shims/libcuda/engine"
)

func init() {
	engine.SetDeviceSource(nvmlDevices)
}

// nvmlDevices reads the GPUs from the mock NVML library, so the CUDA view of
// the node is whatever nvidia-smi shows, including profile and visibility.
// Only a missing library is an error, which falls back to the defaults; a GPU
// NVML fails to report, such as one injected as lost, is marked Lost so the
// engine can drop it after CUDA_VISIBLE_DEVICES picks devices by index.
func nvmlDevices() ([]engine.DeviceInfo, int, error) {
	var count C.uint
	var cudaVersion C.int
	r := C.mock_nvml_init(&count, &cudaVersion)
	if r == C.MOCK_NVML_MISSING {
		return nil, 0, errors.New("mock NVML library not found")
	}
	devs := []engine.DeviceInfo{}
	if r != 0 {
		debugLog("[CUDA] mock NVML init: status %d, no devices\n", int(r))
		return devs, 0, nil
	}
	for i := range uint(count) {
		var g C.mock_gpu_t
		if r := C.mock_nvml_gpu(C.uint(i), &g); r != 0 {
			if r == C.MOCK_NVML_MISSING {
				return nil, 0, fmt.Errorf("mock NVML device %d: entry point missing", i)
			}
			debugLog("[CUDA] mock NVML device %d: status %d, left out\n", i, int(r))
			devs = append(devs, engine.DeviceInfo{Lost: true})
			continue
		}
		uuid, err := engine.ParseUUID(C.GoString(&g.uuid[0]))
		if err != nil {
			return nil, 0, fmt.Errorf("mock NVML device %d: %w", i, err)
		}
		major, minor := int(g.major), int(g.minor)
		devs = append(devs, engine.DeviceInfo{
			Name:     C.GoString(&g.name[0]),
			UUID:     uuid,
			TotalMem: uint64(g.total),
			CCMajor:  major,
			CCMinor:  minor,
			SMCount:  engine.SMCount(int(g.cores), major, minor),
			Domain:   uint32(g.domain),
			Bus:      uint32(g.bus),
			Device:   uint32(g.device),
		})
	}
	return devs, int(cudaVersion), nil
}
