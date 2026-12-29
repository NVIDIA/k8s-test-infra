// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package main: nvmlDeviceGetFieldValues bridge. nvidia-smi enumerates the
// NVLink subcommands (`nvlink -s/-c/-e`) by first reading
// NVML_FI_DEV_NVLINK_LINK_COUNT via this API; while it was an unimplemented
// stub (NVML_ERROR_NOT_SUPPORTED) nvidia-smi saw zero NVLinks and printed
// nothing. This marshals the request array and resolves each entry through the
// engine's field dispatch: device-scope fields (ECC, remapped rows, memory
// temperature — see engine/field_values.go, read by DCGM) and the NVLink field
// set from the immutable NodeFabric (see engine/nvlink_fields.go).

package main

/*
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include "nvml_types.h"

// nvmlValueType_t enumerators (subset) used to tag the union member written.
#define MOCK_NVML_VALUE_TYPE_DOUBLE             0
#define MOCK_NVML_VALUE_TYPE_UNSIGNED_INT       1
#define MOCK_NVML_VALUE_TYPE_UNSIGNED_LONG_LONG 3
#define MOCK_NVML_VALUE_TYPE_SIGNED_INT         5

// Accessors/mutators for nvmlFieldValue_t. CGo represents the nvmlValue_t
// union as an opaque byte array, so the union members are written here in C
// rather than from Go.
static unsigned int fvFieldId(nvmlFieldValue_t *fv)  { return fv->fieldId; }
static unsigned int fvScopeId(nvmlFieldValue_t *fv)  { return fv->scopeId; }
static void fvSetTimestamp(nvmlFieldValue_t *fv, long long ts) { fv->timestamp = ts; }
static void fvSetReturn(nvmlFieldValue_t *fv, nvmlReturn_t r)  { fv->nvmlReturn = r; }
static void fvSetUInt(nvmlFieldValue_t *fv, unsigned int v) {
	fv->valueType = MOCK_NVML_VALUE_TYPE_UNSIGNED_INT;
	fv->value.uiVal = v;
}
static void fvSetInt(nvmlFieldValue_t *fv, int v) {
	fv->valueType = MOCK_NVML_VALUE_TYPE_SIGNED_INT;
	fv->value.siVal = v;
}
static void fvSetULL(nvmlFieldValue_t *fv, unsigned long long v) {
	fv->valueType = MOCK_NVML_VALUE_TYPE_UNSIGNED_LONG_LONG;
	fv->value.ullVal = v;
}
// fvSetDoubleBits writes the raw IEEE-754 bits into the shared union and tags
// the value as a double; nvidia-smi reads value.dVal back from the same bytes.
static void fvSetDoubleBits(nvmlFieldValue_t *fv, unsigned long long bits) {
	fv->valueType = MOCK_NVML_VALUE_TYPE_DOUBLE;
	fv->value.ullVal = bits;
}
*/
import "C"

import (
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

//export nvmlDeviceGetFieldValues
//nolint:cyclop // existing complexity; refactor deferred
func nvmlDeviceGetFieldValues(device C.nvmlDevice_t, valuesCount C.int, values *C.nvmlFieldValue_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetFieldValues"); !ok {
		return ret
	}
	if values == nil || valuesCount <= 0 {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}

	driverVersion := engine.GetEngine().GetConfig().DriverVersion
	fields := unsafe.Slice(values, int(valuesCount))
	ts := C.longlong(time.Now().UnixMicro())
	for i := range fields {
		fv := &fields[i]
		fieldID := uint32(C.fvFieldId(fv))
		scopeID := uint32(C.fvScopeId(fv))
		C.fvSetTimestamp(fv, ts)

		vt, val, ret := engine.FieldValueUnsupported, uint64(0), nvml.ERROR_NOT_SUPPORTED
		if servedID, ok := engine.CanonicalFieldID(fieldID, driverVersion); ok && engine.FieldAvailable(servedID, driverVersion) {
			vt, val, ret = dev.GetFieldValue(servedID, scopeID)
		}
		if ret != nvml.SUCCESS {
			// 580.65.06 nvidia-smi nvlink -sLowPwrThres scans field 165 past
			// field 91 until nvmlDeviceGetFieldValues itself returns
			// INVALID_ARGUMENT when no active link exists.
			if valuesCount == 1 && ret == nvml.ERROR_INVALID_ARGUMENT {
				return toReturn(ret)
			}
			// Named explicitly because a declined field is otherwise invisible:
			// the overall call still succeeds, the consumer renders the entry as
			// a blank or N/A, and no unimplemented-symbol stub is reached. That
			// is how the throttle counters read N/A for as long as they did
			// (NVIDIA/k8s-test-infra#678).
			debugLog("[NVML] nvmlDeviceGetFieldValues: field %d scope %d -> %d (declined)\n",
				fieldID, scopeID, ret)
			C.fvSetReturn(fv, toReturn(ret))
			continue
		}
		switch vt {
		case engine.FieldValueUint:
			C.fvSetUInt(fv, C.uint(val))
		case engine.FieldValueInt:
			C.fvSetInt(fv, C.int(int32(val)))
		case engine.FieldValueUint64:
			C.fvSetULL(fv, C.ulonglong(val))
		case engine.FieldValueDouble:
			C.fvSetDoubleBits(fv, C.ulonglong(val))
		default:
			C.fvSetReturn(fv, C.NVML_ERROR_NOT_SUPPORTED)
			continue
		}
		C.fvSetReturn(fv, C.NVML_SUCCESS)
	}
	debugLog("[NVML] nvmlDeviceGetFieldValues(count=%d) -> filled\n", int(valuesCount))
	return C.NVML_SUCCESS
}

//export nvmlDeviceClearFieldValues
func nvmlDeviceClearFieldValues(device C.nvmlDevice_t, valuesCount C.int, values *C.nvmlFieldValue_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceClearFieldValues"); !ok {
		return ret
	}
	if values == nil || valuesCount <= 0 {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}

	fields := unsafe.Slice(values, int(valuesCount))
	requests := make([]nvml.FieldValue, len(fields))
	for i := range fields {
		requests[i].FieldId = uint32(C.fvFieldId(&fields[i]))
		requests[i].ScopeId = uint32(C.fvScopeId(&fields[i]))
	}
	if ret := dev.ClearFieldValues(requests); ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	for i := range fields {
		C.fvSetTimestamp(&fields[i], C.longlong(requests[i].Timestamp))
		C.fvSetReturn(&fields[i], C.nvmlReturn_t(requests[i].NvmlReturn))
	}
	return C.NVML_SUCCESS
}
