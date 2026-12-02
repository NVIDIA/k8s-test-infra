// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package subnet

import (
	"github.com/NVIDIA/k8s-test-infra/internal/ib/fabric"
)

const (
	// MAD header fields for SMP Direct Route (libibmad fields.c BE_OFFS / bit 1024).
	ibDRHopCntBit   = 32
	ibDRPathByteOff = 1024 / 8 // DrSmpPath array starts at bit 1024
)

// IsSMPSend reports whether umad carries a subnet management GET/SET.
//
// MgmtClass sits at byte 1 of the MAD header (IBA §13.4) and libibumad delivers
// the payload in wire order, so read it directly. Normalizing the header first
// would word-swap it and land on ClassVersion instead — 0x01 for nearly every
// class, which misclassifies vendor ping MADs as SMI and diverts them out of
// the cross-pod fabric path.
func IsSMPSend(umad []byte) bool {
	if len(umad) < umadMADOffset+24 {
		return false
	}
	cls := umad[umadMADOffset+1]
	return cls == ibClassSMI || cls == ibClassSMIDirect
}

//nolint:cyclop // existing complexity; refactor deferred
func resolveTarget(g *fabric.Graph, mad []byte, lid uint16, localCA string, localPort int) (fabric.Port, bool) {
	if g == nil {
		return fabric.Port{}, false
	}
	if p, ok := g.ByLID(lid); ok {
		return p, true
	}

	hopCnt := drHopCnt(mad)
	if hopCnt < 0 || hopCnt > 64 {
		hopCnt = 0
	}
	// ib_resolve_self uses DLID 0/0xffff with hopCnt=0; everything with hopCnt>0
	// is a genuine outbound DR walk (path[0] is reserved per IB spec 14.2.1.2).
	if (lid == 0 || lid == 0xffff) && hopCnt <= 0 {
		return g.ByCAPort(localCA, localPort)
	}

	current, ok := g.ByCAPort(localCA, localPort)
	if !ok {
		return fabric.Port{}, false
	}
	for i := range hopCnt {
		// path[0] is reserved; per-hop outbound port is path[i+1].
		outPort := drPathByte(mad, i+1)
		current, ok = g.PeerAtOutbound(current, outPort, i)
		if !ok {
			return fabric.Port{}, false
		}
	}
	return current, true
}

func drPathByte(mad []byte, idx int) uint8 {
	off := ibDRPathByteOff + idx
	if off < 0 || off >= len(mad) {
		return 0
	}
	return mad[off]
}

func drHopCnt(mad []byte) int {
	// HopCnt lives at MAD byte 7 (spec bit offset 56). libibmad's BITSOFFS maps
	// that to bitOff 32 in our word-swapped buffer view.
	return int(GetField(mad, ibDRHopCntBit, 8))
}
