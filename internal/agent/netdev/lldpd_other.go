// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package netdev

import (
	"context"
	"errors"
)

var errLLDPDUnsupported = errors.New("lldpd runs only on Linux")

func newLLDPD(lldpdOptions) lldpdRunner { return unsupportedLLDPD{} }

type unsupportedLLDPD struct{}

func (unsupportedLLDPD) Start(context.Context, []string) (<-chan error, error) {
	return nil, errLLDPDUnsupported
}
func (unsupportedLLDPD) SetInterfaces(context.Context, []string) error {
	return errLLDPDUnsupported
}
func (unsupportedLLDPD) Stop() {}
func (unsupportedLLDPD) Neighbors(context.Context) (map[string][]neighbor, error) {
	return nil, errLLDPDUnsupported
}
