// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package subnet synthesizes subnet management MAD responses for iblinkinfo.
package subnet

import (
	"encoding/binary"
	"fmt"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/fabric"
)

// logComponent tags SMP synthesis output so it is separable from the rest of
// the node agent's stream. Directed-route walks are verbose and only wanted when
// diagnosing a failed iblinkinfo, hence Debug rather than Info.
var logComponent = zap.String("component", "mock-ib-smp")

// hexPath renders the first four directed-route hop bytes the way a MAD dump
// does, so a logged path lines up with ibnetdiscover output.
func hexPath(mad []byte) string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x",
		drPathByte(mad, 1), drPathByte(mad, 2), drPathByte(mad, 3), drPathByte(mad, 4))
}

const (
	umadMADOffset = 56
	// Full legacy umad buffer: 56-byte header + 256-byte MAD (libibumad umad_size + MAD).
	minUmadLen     = umadMADOffset + 256
	ibMADMethodOff = 3
	// AttributeID is a BE16 at wire bytes 16..17 of the common MAD header
	// (IBA §13.4.6: BaseVer, MgmtClass, ClassVer, Method, Status, ClassSpec,
	// 64-bit TID, then AttributeID@16). Read straight from the wire payload.
	ibMADAttrIDOff = 16

	// SMP payload is copied from MAD+64 (see libibmad: IB_SMP_DATA_OFFS).
	ibSMPDataOff = 64

	ibAttrNodeDesc   = 0x0010
	ibAttrNodeInfo   = 0x0011
	ibAttrPortInfo   = 0x0015
	ibAttrSMInfo     = 0x0020
	ibClassSMI       = 0x01
	ibClassSMIDirect = 0x81

	// SMInfo (IBA Vol.1 §14.2.5.13, Table 120) values for the mock master SM.
	// sminfo prints ActCount and Priority verbatim; the mock has no live SM, so
	// they are deterministic constants rather than mutable state.
	smStateMaster     = 3      // SMINFO_MASTER
	defaultSMPriority = 15     // cosmetic
	defaultSMKey      = 0      // unprotected subnet
	smActCount        = 0x1000 // deterministic, non-zero

	// PortInfo / NodeInfo values understood by libibmad / iblinkinfo.
	portStateActive     = 4 // PORT_ACTIVE
	portPhysStateLinkUp = 5
	linkWidth4X         = 2
	linkSpeed10G        = 4
	nodeTypeCA          = 1
	defaultSMLID        = 1
	defaultGidPrefix    = 0xfe80000000000000
)

// TrySynthesize returns a RECV umad buffer for subnet GETs, or (nil, false).
// localCA and localPort are the umad-opened HCA port (e.g. mlx5_0 port 1),
// used to resolve self-queries (dlid 0) and directed routes from it.
//
//nolint:cyclop // existing complexity; refactor deferred
func TrySynthesize(sendMad []byte, g *fabric.Graph, localCA string, localPort int) ([]byte, bool) {
	if g == nil || len(sendMad) < umadMADOffset+16 {
		return nil, false
	}
	mad := sendMad[umadMADOffset:]
	if len(mad) < 24 {
		return nil, false
	}

	// MAD wire header (IBA §13.4): BaseVer | MgmtClass | ClassVer | Method,
	// then Status, TID, AttrID (BE16 @16), Reserved, AttrMod (BE32 @20).
	// libibumad delivers MADs in wire byte order, so read fields straight from
	// the payload — normalizing first shifts MgmtClass onto ClassVersion. See
	// IsSMPSend.
	cls := mad[1]
	if cls != ibClassSMI && cls != ibClassSMIDirect {
		return nil, false
	}
	method := mad[ibMADMethodOff] & 0x7f
	if method != 0x01 { // GET
		return nil, false
	}
	attrID := binary.BigEndian.Uint16(mad[ibMADAttrIDOff : ibMADAttrIDOff+2])

	// SMInfo (sminfo) reports a fabric-global SM identity, not a DR-target
	// attribute. sminfo LID-routes it to the advertised SM LID (defaultSMLID=1),
	// which is not a real port in the graph, so resolveTarget below would reject
	// it. Answer it here, before any target/DLID resolution, from the elected
	// master SM (lowest-PortGUID port) so every pod reports the same identity.
	if attrID == ibAttrSMInfo {
		sm, smOK := g.MasterSM()
		if !smOK {
			return nil, false
		}
		out := newSMPResp(sendMad, method)
		fillSMInfo(out[umadMADOffset:], sm)
		zap.L().Debug("smp SMInfo resolved to master SM", logComponent,
			zap.Uint16("attr", attrID), zap.String("sm_port_guid", sm.PortGUID), zap.Uint16("sm_lid", sm.LID))
		return out, true
	}

	attrMod := binary.BigEndian.Uint32(mad[20:24])

	lid, ok := destLID(sendMad)
	if !ok {
		return nil, false
	}
	target, ok := resolveTarget(g, mad, lid, localCA, localPort)
	if !ok {
		zap.L().Debug("smp directed route resolved no target", logComponent,
			zap.Uint16("attr", attrID), zap.Uint32("attr_mod", attrMod), zap.Uint16("lid", lid), zap.String("local_ca", localCA),
			zap.Int("hop_count", drHopCnt(mad)), zap.String("hops", hexPath(mad)))
		return nil, false
	}
	zap.L().Debug("smp directed route resolved", logComponent,
		zap.Uint16("attr", attrID), zap.Uint32("attr_mod", attrMod), zap.Uint16("lid", lid), zap.String("local_ca", localCA),
		zap.Int("hop_count", drHopCnt(mad)), zap.String("hops", hexPath(mad)),
		zap.String("target_ca", target.CAName), zap.String("target_port_guid", target.PortGUID),
		zap.Uint16("target_lid", target.LID), zap.Bool("target_local", target.Local), zap.String("target_pod_ip", target.PodIP))
	out := newSMPResp(sendMad, method)
	respMAD := out[umadMADOffset:]
	switch attrID {
	case ibAttrNodeDesc:
		fillNodeDesc(respMAD, target)
		return out, true
	case ibAttrNodeInfo:
		fillNodeInfo(respMAD, target, attrMod)
		return out, true
	case ibAttrPortInfo:
		// PortInfo's attribute modifier names a port of the resolved device;
		// 0 is the port the query arrived on.
		if attrMod != 0 {
			if target, ok = g.Sibling(target, int(attrMod)); !ok {
				return nil, false
			}
		}
		fillPortInfo(respMAD, target, attrMod)
		return out, true
	default:
		return nil, false
	}
}

// newSMPResp clones a SEND umad into a GETRESP buffer. Three things the reply
// will not survive without: padding to a full legacy umad frame, since short
// libibmad sends must still carry the 256-byte MAD; a zeroed umad.status, which
// libibmad treats as "discard"; and the method's response bit.
func newSMPResp(sendMad []byte, method byte) []byte {
	out := make([]byte, len(sendMad))
	if len(sendMad) < minUmadLen {
		out = make([]byte, minUmadLen)
	}
	copy(out, sendMad)
	if len(out) >= 8 {
		binary.LittleEndian.PutUint32(out[4:8], 0)
	}
	out[umadMADOffset+ibMADMethodOff] = method | 0x80
	return out
}

// fillSMInfo writes a master-SM SMInfo payload (AttrID 0x0020) into the SMP data
// block. Layout per IBA Vol.1 §14.2.5.13 Table 120: GUID {0,64}, SM_Key {64,64},
// ActCount {128,32}, Priority {160,4}, SMState {164,4}. The 64-bit fields are
// plain big-endian; the sub-32-bit ones follow libibmad's BITSOFFS packing, so
// byte 20 ends up (Priority<<4)|SMState.
func fillSMInfo(mad []byte, sm fabric.Port) {
	if len(mad) < ibSMPDataOff+64 {
		return
	}
	pl := mad[ibSMPDataOff:]
	for i := range pl {
		pl[i] = 0
	}
	putGUID64(pl, 0, sm.PortGUID)    // GUID @ bit 0
	SetField64(pl, 64, defaultSMKey) // SM_Key @ bit 64
	SetFieldSpec(pl, 128, 32, smActCount)
	SetFieldSpec(pl, 160, 4, defaultSMPriority)
	SetFieldSpec(pl, 164, 4, smStateMaster)
}

func fillNodeDesc(mad []byte, p fabric.Port) {
	if len(mad) < ibSMPDataOff+64 {
		return
	}
	pl := mad[ibSMPDataOff:]
	copy(pl[:64], []byte("mock-ib "+p.CAName))
}

func destLID(umad []byte) (uint16, bool) {
	if len(umad) < 30 {
		return 0, false
	}
	return binary.BigEndian.Uint16(umad[28:30]), true
}

func fillNodeInfo(mad []byte, p fabric.Port, attrMod uint32) {
	if len(mad) < ibSMPDataOff+64 {
		return
	}
	pl := mad[ibSMPDataOff:]
	_ = attrMod

	SetFieldSpec(pl, 16, 8, nodeTypeCA)
	SetFieldSpec(pl, 24, 8, uint32(max(p.NumPorts, 1))) // NumPorts
	putGUID64(pl, 4, p.NodeGUID)                        // SystemGuid @ bit 32
	putGUID64(pl, 12, p.NodeGUID)                       // NodeGuid @ bit 96
	putGUID64(pl, 20, p.PortGUID)                       // PortGuid @ bit 160

	portNum := attrMod
	if portNum == 0 {
		// ib_resolve_self and CA port discovery use mod 0: the target port.
		portNum = uint32(max(p.Num, 1))
	}
	SetFieldSpec(pl, 288, 8, portNum) // LocalPort
}

func fillPortInfo(mad []byte, p fabric.Port, attrMod uint32) {
	if len(mad) < ibSMPDataOff+64 {
		return
	}
	pl := mad[ibSMPDataOff:]
	for i := range pl {
		pl[i] = 0
	}

	portNum := attrMod
	if portNum == 0 {
		// ib_resolve_self and CA port discovery use mod 0: the target port.
		portNum = uint32(max(p.Num, 1))
	}

	// libibmad fields.c PORT_INFO layout; use BITSOFFS via SetFieldSpec for SMP fields.
	SetField64(pl, 64, defaultGidPrefix) // GidPrefix {64,64} byte-aligned
	SetFieldSpec(pl, 128, 16, uint32(p.LID))
	SetFieldSpec(pl, 144, 16, defaultSMLID)
	SetFieldSpec(pl, 224, 8, portNum) // LocalPort
	SetFieldSpec(pl, 232, 8, linkWidth4X)
	SetFieldSpec(pl, 240, 8, linkWidth4X)
	SetFieldSpec(pl, 248, 8, linkWidth4X)
	SetFieldSpec(pl, 256, 4, linkSpeed10G)
	SetFieldSpec(pl, 260, 4, portStateActive)
	SetFieldSpec(pl, 264, 4, portPhysStateLinkUp)
	SetFieldSpec(pl, 277, 3, 0) // LMC
	SetFieldSpec(pl, 280, 4, linkSpeed10G)
	SetFieldSpec(pl, 284, 4, linkSpeed10G)
}

func putGUID64(mad []byte, byteOff int, guidColon string) {
	if len(mad) < byteOff+8 {
		return
	}
	var parts [4]uint16
	n, _ := parseGUID(guidColon)
	copy(parts[:], n[:])
	for i := range 4 {
		binary.BigEndian.PutUint16(mad[byteOff+i*2:], parts[i])
	}
}

//nolint:cyclop // existing complexity; refactor deferred
func parseGUID(s string) ([4]uint16, bool) {
	var out [4]uint16
	var hex []byte
	for i := range len(s) {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hex = append(hex, c)
		}
	}
	if len(hex) < 16 {
		return out, false
	}
	hex = hex[len(hex)-16:]
	for i := range 4 {
		var v uint16
		for j := range 4 {
			v = v<<4 | hexDigit(hex[i*4+j])
		}
		out[i] = v
	}
	return out, true
}

func hexDigit(c byte) uint16 {
	switch {
	case c >= '0' && c <= '9':
		return uint16(c - '0')
	case c >= 'a' && c <= 'f':
		return uint16(c - 'a' + 10)
	case c >= 'A' && c <= 'F':
		return uint16(c - 'A' + 10)
	default:
		return 0
	}
}
