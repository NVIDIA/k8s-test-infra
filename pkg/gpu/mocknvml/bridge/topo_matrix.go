// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// This file answers the cells of `nvidia-smi topo -m`, which nvidia-smi asks
// of an internal export-table call (internal.go) once per ordered pair of the
// GPUs and the NICs it found.

package main

/*
#include <stdlib.h>
#include <string.h>
#include <stdio.h>
#include <unistd.h>

#include "nvml_types.h"

// mockReadLink reads a symlink through libc, and mockReadFile the start of a
// file, rather than through Go's os package, which makes its syscalls
// directly: a process that sees its sysfs through a preloaded redirect, as
// tools in the node agent's container do, reaches the same tree here as
// nvidia-smi's own PCI discovery does.
static int mockReadLink(const char* path, char* buf, size_t len) {
    ssize_t n = readlink(path, buf, len - 1);
    if (n < 0) {
        return -1;
    }
    buf[n] = 0;
    return (int)n;
}

static int mockReadFile(const char* path, char* buf, size_t len) {
    FILE* f = fopen(path, "r");
    if (f == NULL) {
        return -1;
    }
    size_t n = fread(buf, 1, len - 1, f);
    fclose(f);
    buf[n] = 0;
    return (int)n;
}
*/
import "C"

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// sysPCIDevices is where nvidia-smi finds each PCI function it lists. A
// variable so tests can point it at a tree of their own.
var sysPCIDevices = "/sys/bus/pci/devices"

// sysfsReadMax bounds a link target or numa_node read; a PCI path nests a few
// hundred bytes deep at most.
const sysfsReadMax = 4096

// mockInternalTopoMatrixLevel is the `nvidia-smi topo -m` cell between the
// two PCI functions whose bus IDs nvidia-smi passes. Two of the mock's GPUs
// are the engine's to answer: NVLink and the profile's PCIe layout. Every
// other pair involves a NIC, which the mock knows only as nvidia-smi does,
// from the PCI tree in /sys, so it reads both functions' places there.
//
//export mockInternalTopoMatrixLevel
func mockInternalTopoMatrixLevel(a, b *C.char) C.uint {
	busA := C.GoStringN(a, C.int(C.strnlen(a, C.NVML_DEVICE_PCI_BUS_ID_BUFFER_SIZE)))
	busB := C.GoStringN(b, C.int(C.strnlen(b, C.NVML_DEVICE_PCI_BUS_ID_BUFFER_SIZE)))
	return C.uint(topoMatrixLevel(busA, busB))
}

// unplaceableBusIDs holds the bus IDs topoMatrixLevel has warned about:
// nvidia-smi asks once per ordered pair, so one missing function would
// otherwise repeat its warning across a whole row and column.
var unplaceableBusIDs sync.Map

func topoMatrixLevel(busA, busB string) engine.TopoMatrixLevel {
	if l, ok := engine.GetEngine().GPUPairTopoMatrixLevel(busA, busB); ok {
		debugLog("[NVML] topo matrix %s <-> %s: GPUs, level %d\n", busA, busB, l)
		return l
	}
	placeA, errA := sysfsPCIPlace(busA)
	placeB, errB := sysfsPCIPlace(busB)
	if errA != nil || errB != nil {
		// nvidia-smi lists only functions it found in /sys, so a miss here
		// means the two views of /sys differ. SYS, the farthest level, claims
		// no locality the tree does not show; the word nvidia-smi prefilled
		// would print a link the pair does not have.
		warnUnplaceable(busA, errA)
		warnUnplaceable(busB, errB)
		return engine.TopoMatrixSYS
	}
	l := engine.PCILevel(placeA, placeB)
	debugLog("[NVML] topo matrix %s <-> %s: level %d\n", busA, busB, l)
	return l
}

// warnUnplaceable warns, once per bus ID, that a function's place could not
// be read, when err says so.
func warnUnplaceable(busID string, err error) {
	if err == nil {
		return
	}
	if _, warned := unplaceableBusIDs.LoadOrStore(busID, struct{}{}); !warned {
		warnLog("[NVML] topo matrix: no place in the PCI tree for %s, its cells read SYS: %v\n", busID, err)
	}
}

// sysfsPCIPlace is the place in the PCI tree of the function at busID, as
// /sys/bus/pci/devices shows it.
func sysfsPCIPlace(busID string) (engine.PCIPlace, error) {
	addr, err := engine.SysfsPCIAddress(busID)
	if err != nil {
		return engine.PCIPlace{}, err
	}
	dir := filepath.Join(sysPCIDevices, addr)
	link, err := readSysfs(dir, sysfsLink)
	if err != nil {
		return engine.PCIPlace{}, err
	}
	numa, err := readSysfs(filepath.Join(dir, "numa_node"), sysfsFile)
	if err != nil {
		return engine.PCIPlace{}, err
	}
	node, err := strconv.Atoi(strings.TrimSpace(numa))
	if err != nil {
		return engine.PCIPlace{}, fmt.Errorf("%s/numa_node: %w", dir, err)
	}
	return engine.ParsePCIPlace(link, node)
}

// sysfsEntry picks the C reader readSysfs calls: cgo cannot pass a C function
// as a Go value.
type sysfsEntry int

const (
	sysfsLink sysfsEntry = iota // a symlink's target
	sysfsFile                   // a file's content
)

// readSysfs goes through the libc readers above so that a preloaded /sys
// redirect applies, as it does to nvidia-smi.
func readSysfs(path string, entry sysfsEntry) (string, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	buf := (*C.char)(C.malloc(sysfsReadMax))
	defer C.free(unsafe.Pointer(buf))
	var n C.int
	if entry == sysfsLink {
		n = C.mockReadLink(cpath, buf, sysfsReadMax)
	} else {
		n = C.mockReadFile(cpath, buf, sysfsReadMax)
	}
	if n < 0 {
		return "", fmt.Errorf("read %s", path)
	}
	return C.GoStringN(buf, n), nil
}
