// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
)

// LLDP as IEEE 802.1AB defines it: frames to the nearest-bridge group
// address, with the LLDP EtherType.
var lldpMulticast = net.HardwareAddr{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}

const (
	ethTypeLLDP = 0x88cc
	// lldpTTL is how long a neighbor holds the frame, four times the
	// interval at which the switch sends it, as lldpd's defaults have it.
	lldpTTL = 120
	// minFrame is the shortest Ethernet frame without its FCS.
	minFrame = 60
	// maxIDLen is the longest chassis ID, port ID or system name 802.1AB
	// allows, in octets; the TLV length field couldn't hold much more.
	maxIDLen = 255
)

// TLV types.
const (
	tlvEnd          = 0
	tlvChassisID    = 1
	tlvPortID       = 2
	tlvTTL          = 3
	tlvPortDesc     = 4
	tlvSystemName   = 5
	tlvSystemDesc   = 6
	tlvCapabilities = 7
)

const (
	chassisIDMAC             = 4 // chassis ID subtype: MAC address
	portIDIfName             = 5 // port ID subtype: interface name
	capBridge                = 1 << 2
	capRouter                = 1 << 4
	standInSystemDescription = "Mokka stand-in switch"
)

// switchChassis is a stand-in switch's chassis ID: a locally administered
// MAC from its name, so every port of a switch reports the same chassis.
func switchChassis(name string) net.HardwareAddr {
	h := sha256.Sum256([]byte("mokka-standin-switch/" + name))
	mac := net.HardwareAddr(h[:6])
	mac[0] = mac[0]&0xfe | 0x02
	return mac
}

// switchPortMAC is the MAC of the stand-in switch port cabled to a node's
// port, which the switch's frames to it come from: a locally administered
// unicast MAC from the node port's name.
func switchPortMAC(nodePort string) net.HardwareAddr {
	h := sha256.Sum256([]byte("mokka-standin-switch-port/" + nodePort))
	mac := net.HardwareAddr(h[:6])
	mac[0] = mac[0]&0xfe | 0x02
	return mac
}

// lldpdu is the LLDP data unit the switch at the far end of a port sends:
// switchName's chassis, port switchPort, held for ttl seconds. A TTL of 0 is
// a shutdown LLDPDU, which tells the neighbor to drop the switch at once; it
// carries only the mandatory TLVs. A switch or port name longer than
// 802.1AB allows gets no LLDPDU.
func lldpdu(switchName, switchPort string, ttl uint16) ([]byte, error) {
	if len(switchName) > maxIDLen {
		return nil, fmt.Errorf("switch name is %d octets, LLDP allows %d", len(switchName), maxIDLen)
	}
	if len(switchPort) > maxIDLen {
		return nil, fmt.Errorf("switch port name is %d octets, LLDP allows %d", len(switchPort), maxIDLen)
	}
	var b []byte
	b = appendTLV(b, tlvChassisID, append([]byte{chassisIDMAC}, switchChassis(switchName)...))
	b = appendTLV(b, tlvPortID, append([]byte{portIDIfName}, switchPort...))
	b = appendTLV(b, tlvTTL, binary.BigEndian.AppendUint16(nil, ttl))
	if ttl > 0 {
		b = appendTLV(b, tlvPortDesc, []byte(switchPort))
		b = appendTLV(b, tlvSystemName, []byte(switchName))
		b = appendTLV(b, tlvSystemDesc, []byte(standInSystemDescription))
		// System capabilities, then enabled capabilities: a bridge and
		// router that routes, as a leaf switch is.
		caps := binary.BigEndian.AppendUint16(nil, capBridge|capRouter)
		b = appendTLV(b, tlvCapabilities, binary.BigEndian.AppendUint16(caps, capRouter))
	}
	return appendTLV(b, tlvEnd, nil), nil
}

func appendTLV(b []byte, typ int, value []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(typ<<9|len(value)))
	return append(b, value...)
}

// lldpFrame wraps an LLDPDU in an Ethernet frame from src, padded to the
// minimum frame size.
func lldpFrame(src net.HardwareAddr, pdu []byte) []byte {
	f := make([]byte, 0, max(minFrame, 14+len(pdu)))
	f = append(f, lldpMulticast...)
	f = append(f, src...)
	f = binary.BigEndian.AppendUint16(f, ethTypeLLDP)
	f = append(f, pdu...)
	for len(f) < minFrame {
		f = append(f, 0)
	}
	return f
}
