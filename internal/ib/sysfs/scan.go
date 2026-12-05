// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/gid"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/protocol"
)

// Scan walks every port of every device in root/sys/class/infiniband for its
// GUID and LID, whatever the declaration's RDMA name prefix. The legacy tree
// renders port 1 only; a device rendered from NIC slots has one directory per
// declared port.
func Scan(root string) ([]protocol.PortAdvert, error) {
	pattern := filepath.Join(root, "sys/class/infiniband", "*", "ports", "*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("glob ports: %w", err)
	}
	var out []protocol.PortAdvert
	for _, portDir := range matches {
		port, err := strconv.ParseUint(filepath.Base(portDir), 10, 8)
		if err != nil || port == 0 {
			continue
		}
		advert, err := scanPort(portDir, int(port))
		if err != nil {
			return nil, err
		}
		out = append(out, advert)
	}
	return out, nil
}

// scanPort reads a device's port number port from its directory.
func scanPort(portDir string, port int) (protocol.PortAdvert, error) {
	caDir := filepath.Dir(filepath.Dir(portDir))
	caName := filepath.Base(caDir)
	guidBytes, err := os.ReadFile(filepath.Join(portDir, "port_guid"))
	if err != nil {
		// The kernel has no port_guid file; only the legacy tree writes
		// one. The port GUID is then GID 0's interface ID, which on
		// InfiniBand is the port GUID itself.
		if guidBytes, err = portGUIDFromGID(portDir); err != nil {
			return protocol.PortAdvert{}, fmt.Errorf("read %s port_guid, or GID 0 without it: %w", caName, err)
		}
	}
	lidBytes, err := os.ReadFile(filepath.Join(portDir, "lid"))
	if err != nil {
		return protocol.PortAdvert{}, fmt.Errorf("read %s lid: %w", caName, err)
	}
	lid, err := parseLID(string(lidBytes))
	if err != nil {
		return protocol.PortAdvert{}, fmt.Errorf("parse %s lid: %w", caName, err)
	}
	// node_guid is optional in the tree. Normalize only a non-empty value:
	// NormalizePortGUID("") would yield the non-empty
	// "0000:0000:0000:0000", defeating fabric.coalesceGUID's nodeGUID==""
	// fallback and advertising a zero NodeGUID for every local port.
	nodeGUID := ""
	nodeGUIDBytes, _ := os.ReadFile(filepath.Join(caDir, "node_guid"))
	if raw := strings.TrimSpace(string(nodeGUIDBytes)); raw != "" {
		nodeGUID = gid.NormalizePortGUID(raw)
	}
	defaultGID := ""
	if rawGID, err := os.ReadFile(filepath.Join(portDir, "gids/0")); err == nil {
		defaultGID = gid.Normalize(strings.TrimSpace(string(rawGID)))
	}
	return protocol.PortAdvert{
		PortGUID:   gid.NormalizePortGUID(strings.TrimSpace(string(guidBytes))),
		NodeGUID:   nodeGUID,
		DefaultGID: defaultGID,
		CAName:     caName,
		Port:       port,
		LID:        lid,
	}, nil
}

func parseLID(s string) (uint16, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty lid")
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseUint(s, 0, 16)
		if err != nil {
			return 0, err
		}
		return uint16(v), nil
	}
	v, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, err
	}
	return uint16(v), nil
}

// portGUIDFromGID is the lower 64 bits of a port's GID 0, as a GUID.
func portGUIDFromGID(portDir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(portDir, "gids/0"))
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ":")
	if len(parts) != 8 {
		return nil, fmt.Errorf("gids/0 %q is not a GID", strings.TrimSpace(string(raw)))
	}
	return []byte(strings.Join(parts[4:], ":")), nil
}
