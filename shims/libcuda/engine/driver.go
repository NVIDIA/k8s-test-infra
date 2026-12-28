// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// CUresult is a CUDA driver API status. Its codes diverge from cudaError_t
// above 3, so the driver entry points use this type, never CudaError.
type CUresult int

// Driver API status codes, values from the CUresult enum in
// https://docs.nvidia.com/cuda/cuda-driver-api/group__CUDA__TYPES.html
const (
	CUDASuccess             CUresult = 0
	CUDAErrorInvalidValue   CUresult = 1
	CUDAErrorOutOfMemory    CUresult = 2
	CUDAErrorNotInitialized CUresult = 3
	CUDAErrorNoDevice       CUresult = 100
	CUDAErrorInvalidDevice  CUresult = 101
	CUDAErrorInvalidContext CUresult = 201
	CUDAErrorNotFound       CUresult = 500
)

// driverErrors pairs each code's CUDA_ERROR_* name, from the same page, with a
// short description in Mokka's own words.
var driverErrors = map[CUresult][2]string{
	CUDASuccess:             {"CUDA_SUCCESS", "no error"},
	CUDAErrorInvalidValue:   {"CUDA_ERROR_INVALID_VALUE", "invalid argument"},
	CUDAErrorOutOfMemory:    {"CUDA_ERROR_OUT_OF_MEMORY", "out of memory"},
	CUDAErrorNotInitialized: {"CUDA_ERROR_NOT_INITIALIZED", "initialization error"},
	CUDAErrorNoDevice:       {"CUDA_ERROR_NO_DEVICE", "no CUDA device is available"},
	CUDAErrorInvalidDevice:  {"CUDA_ERROR_INVALID_DEVICE", "invalid device ordinal"},
	CUDAErrorInvalidContext: {"CUDA_ERROR_INVALID_CONTEXT", "invalid context"},
	CUDAErrorNotFound:       {"CUDA_ERROR_NOT_FOUND", "symbol not found"},
}

// DriverErrorName returns the CUDA_ERROR_* name of a driver status, or false
// for a code the mock does not know, as cuGetErrorName does.
func DriverErrorName(r CUresult) (string, bool) {
	e, ok := driverErrors[r]
	return e[0], ok
}

// DriverErrorString returns the description of a driver status, or false for
// a code the mock does not know, as cuGetErrorString does.
func DriverErrorString(r CUresult) (string, bool) {
	e, ok := driverErrors[r]
	return e[1], ok
}

// DeviceInfo is what the driver API reports about one GPU.
type DeviceInfo struct {
	Name     string
	UUID     [16]byte
	TotalMem uint64
	CCMajor  int
	CCMinor  int
	SMCount  int
	Domain   uint32
	Bus      uint32
	Device   uint32
	// Lost marks a GPU NVML could not report. It keeps its index until
	// CUDA_VISIBLE_DEVICES is applied, then it is left out.
	Lost bool
}

// PCIBusID formats the address the way cuDeviceGetPCIBusId does.
func (d DeviceInfo) PCIBusID() string {
	return fmt.Sprintf("%04X:%02X:%02X.0", d.Domain, d.Bus, d.Device)
}

// Device attribute IDs the mock answers with a real value, from the
// CUdevice_attribute enum in
// https://docs.nvidia.com/cuda/cuda-driver-api/group__CUDA__TYPES.html
const (
	attrMaxThreadsPerBlock    = 1
	attrMaxBlockDimX          = 2
	attrMaxBlockDimY          = 3
	attrMaxBlockDimZ          = 4
	attrMaxGridDimX           = 5
	attrMaxGridDimY           = 6
	attrMaxGridDimZ           = 7
	attrMaxSharedMemPerBlock  = 8
	attrWarpSize              = 10
	attrMaxRegistersPerBlock  = 12
	attrMultiprocessorCount   = 16
	attrPCIBusID              = 33
	attrPCIDeviceID           = 34
	attrMaxThreadsPerSM       = 39
	attrUnifiedAddressing     = 41
	attrPCIDomainID           = 50
	attrComputeCapabilityMajr = 75
	attrComputeCapabilityMinr = 76
	// attrLimit bounds the IDs accepted; the documented enum ends below it.
	attrLimit = 256
)

// fixedAttributes hold the values every modelled GPU shares.
var fixedAttributes = map[int]int{
	attrMaxThreadsPerBlock:   1024,
	attrMaxBlockDimX:         1024,
	attrMaxBlockDimY:         1024,
	attrMaxBlockDimZ:         64,
	attrMaxGridDimX:          2147483647,
	attrMaxGridDimY:          65535,
	attrMaxGridDimZ:          65535,
	attrMaxSharedMemPerBlock: 49152,
	attrWarpSize:             32,
	attrMaxRegistersPerBlock: 65536,
	attrMaxThreadsPerSM:      2048,
	attrUnifiedAddressing:    1,
}

// Attribute returns a device attribute. IDs the mock does not model report 0,
// so callers probing optional features see them as absent.
func (d DeviceInfo) Attribute(attr int) (int, CUresult) {
	if v, ok := fixedAttributes[attr]; ok {
		return v, CUDASuccess
	}
	switch attr {
	case attrMultiprocessorCount:
		return d.SMCount, CUDASuccess
	case attrPCIBusID:
		return int(d.Bus), CUDASuccess
	case attrPCIDeviceID:
		return int(d.Device), CUDASuccess
	case attrPCIDomainID:
		return int(d.Domain), CUDASuccess
	case attrComputeCapabilityMajr:
		return d.CCMajor, CUDASuccess
	case attrComputeCapabilityMinr:
		return d.CCMinor, CUDASuccess
	}
	if attr <= 0 || attr >= attrLimit {
		return 0, CUDAErrorInvalidValue
	}
	debugLog("[CUDA] cuDeviceGetAttribute(%d) not modelled -> 0\n", attr)
	return 0, CUDASuccess
}

// SMCount derives the SM count from the CUDA core count: 64 cores per SM on
// compute capability 7.x (Volta, Turing) and 8.0 (A100), 128 on every later
// part the profiles ship.
func SMCount(cores, major, minor int) int {
	if cores <= 0 {
		return 108 // the A100 the default mock models reports no core count
	}
	if major == 7 || (major == 8 && minor == 0) {
		return cores / 64
	}
	return cores / 128
}

// ParseUUID turns "GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" into 16 bytes.
func ParseUUID(s string) ([16]byte, error) {
	var out [16]byte
	hex := strings.ReplaceAll(strings.TrimPrefix(s, "GPU-"), "-", "")
	if len(hex) != 32 {
		return out, fmt.Errorf("uuid %q: want 32 hex digits", s)
	}
	for i := range out {
		b, err := strconv.ParseUint(hex[2*i:2*i+2], 16, 8)
		if err != nil {
			return out, fmt.Errorf("uuid %q: %w", s, err)
		}
		out[i] = byte(b)
	}
	return out, nil
}

// FormatUUID is the inverse of ParseUUID.
func FormatUUID(u [16]byte) string {
	return fmt.Sprintf("GPU-%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// visibleDevices applies CUDA_VISIBLE_DEVICES: a comma-separated list of
// indices or UUID prefixes, in the order given. As in CUDA, the list stops at
// the first entry that matches no device or repeats one.
func visibleDevices(all []DeviceInfo, list string) []DeviceInfo {
	visible := []DeviceInfo{}
	seen := map[int]bool{}
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		i := matchDevice(all, entry)
		if i < 0 || seen[i] {
			break
		}
		seen[i] = true
		visible = append(visible, all[i])
	}
	return visible
}

func matchDevice(all []DeviceInfo, entry string) int {
	if n, err := strconv.Atoi(entry); err == nil {
		if n >= 0 && n < len(all) {
			return n
		}
		return -1
	}
	if !strings.HasPrefix(entry, "GPU-") {
		return -1
	}
	found := -1
	for i, d := range all {
		if !d.Lost && strings.HasPrefix(FormatUUID(d.UUID), entry) {
			if found >= 0 {
				return -1 // an ambiguous prefix selects nothing
			}
			found = i
		}
	}
	return found
}

// DeviceSource reports the node's GPUs and the CUDA version the driver
// advertises (0 when unknown). The bridge reads both from the mock NVML
// library beside it, so CUDA and nvidia-smi describe the same GPUs.
type DeviceSource func() (devices []DeviceInfo, cudaVersion int, err error)

var deviceSource DeviceSource

// SetDeviceSource installs the source the next NewEngine reads.
func SetDeviceSource(src DeviceSource) {
	deviceSource = src
}

func loadDevices(src DeviceSource) ([]DeviceInfo, int, error) {
	if src == nil {
		return nil, 0, errors.New("no device source installed")
	}
	return src()
}

// syntheticDevice stands in for an index NVML does not cover, such as when
// MOCK_CUDA_NUM_DEVICES asks for more GPUs than the profile has.
func syntheticDevice(index int) DeviceInfo {
	uuid, _ := ParseUUID(fmt.Sprintf("GPU-4d4f434b-4355-4441-0000-%012x", index))
	return DeviceInfo{
		Name:     "Mock NVIDIA A100-SXM4-40GB",
		UUID:     uuid,
		TotalMem: 40 << 30,
		CCMajor:  8,
		SMCount:  108,
		Bus:      uint32(index + 1),
	}
}

// envInt returns the non-negative integer in an environment variable.
func envInt(name string) (int, bool) {
	v, err := strconv.Atoi(os.Getenv(name))
	return v, err == nil && v >= 0
}
