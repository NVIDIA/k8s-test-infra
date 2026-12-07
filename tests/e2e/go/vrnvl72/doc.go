// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package vrnvl72 holds what the e2e knows about a Vera Rubin NVL72 compute
// tray without asking Mokka, taken from the capture in
// tests/hardware-captures/vr-nvl72/node-a. A consumer's output is joined to
// these tables by PCI address, after the node's domain moves, rather than to
// Mokka's NIC declaration, so a declaration that puts a NIC at another
// function's address fails the e2e. It has no build tag, so its tests run with
// `go test ./...`.
package vrnvl72
