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

package collect

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// PCISysfsDumpFile holds what `rdma_topo dump` would have, read from sysfs
// with the shell when rdma_topo couldn't run, such as in a pod without
// python3. It has the dump's format, so `rdma_topo topology -F` and `check
// -F` read it offline.
const PCISysfsDumpFile = "pci-sysfs-dump.json"

// pciSysfsScript prints, for each PCI function, the sysfs files and links
// `rdma_topo dump` reads, its config space and VPD as hex. It needs only a
// shell and od, as a driver container has, and no lspci or python3.
const pciSysfsScript = skipNote + `cd /sys/bus/pci/devices 2>/dev/null || skip "no /sys/bus/pci/devices"
command -v od >/dev/null 2>&1 || skip "od not found"
for d in *; do
  echo "== $d"
  echo "realpath=$(readlink -f $d)"
  g=$(readlink $d/iommu_group 2>/dev/null) && echo "iommu_group=${g##*/}"
  [ -r $d/modalias ] && echo "modalias=$(cat $d/modalias)"
  [ -r $d/numa_node ] && echo "numa_node=$(cat $d/numa_node)"
  for s in drm infiniband net nvme; do
    [ -d $d/$s ] && echo "subsystem.$s=$(ls $d/$s | tr '\n' ' ')"
  done
  c=$(od -An -v -tx1 $d/config 2>/dev/null) && echo "config=$(echo $c | tr -d ' ')"
  [ -e $d/vpd ] && v=$(od -An -v -tx1 $d/vpd 2>/dev/null) && echo "vpd=$(echo $v | tr -d ' ')"
done
true
`

// sysfsDevice is one entry of `rdma_topo dump`, its fields in rdma_topo's order.
type sysfsDevice struct {
	Realpath   string              `json:"realpath"`
	Config     string              `json:"config"`
	IOMMUGroup *int                `json:"iommu_group"`
	Modalias   string              `json:"modalias"`
	NUMANode   *int                `json:"numa_node"`
	VPD        *string             `json:"vpd,omitempty"`
	Subsystems map[string][]string `json:"subsystems"`
}

// dumpIgnoredRE matches the device classes rdma_topo leaves out of a dump:
// generic and other system peripherals, ISA bridges, instrumentation and
// performance counters.
var dumpIgnoredRE = regexp.MustCompile(`^pci:.*bc(?:06sc00i00|06sc01i00|08sc07i00|08sc80i00|11sc01i00|13sc00i00)`)

// sysfsDump turns pciSysfsScript's listing into `rdma_topo dump`'s JSON:
// functions sorted by bus ID, config space and VPD compressed with zlib and
// base64-encoded, indented as rdma_topo's json.dump(indent=4) writes it.
func sysfsDump(listing []byte) ([]byte, error) {
	devices, err := readSysfsListing(listing)
	if err != nil {
		return nil, err
	}
	sort.Slice(devices, func(i, j int) bool {
		return filepath.Base(devices[i].Realpath) < filepath.Base(devices[j].Realpath)
	})
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "    ")
	if err := enc.Encode(devices); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// listingReader collects the functions of pciSysfsScript's listing.
type listingReader struct {
	devices []sysfsDevice
	cur     *sysfsDevice
	name    string
}

// flush ends the current function's block, leaving out the classes
// rdma_topo does.
func (l *listingReader) flush() error {
	d := l.cur
	if d == nil {
		return nil
	}
	l.cur = nil
	if d.Realpath == "" || d.Config == "" || d.Modalias == "" {
		return fmt.Errorf("%s: no realpath, config or modalias", l.name)
	}
	if !dumpIgnoredRE.MatchString(d.Modalias) {
		l.devices = append(l.devices, *d)
	}
	return nil
}

// readSysfsListing reads each function's block of the listing.
func readSysfsListing(listing []byte) ([]sysfsDevice, error) {
	l := listingReader{devices: []sysfsDevice{}}
	for _, line := range strings.Split(string(listing), "\n") {
		if n, ok := strings.CutPrefix(line, "== "); ok {
			if err := l.flush(); err != nil {
				return nil, err
			}
			l.name, l.cur = n, &sysfsDevice{Subsystems: map[string][]string{}}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || l.cur == nil {
			continue
		}
		if err := l.cur.set(key, value); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", l.name, key, err)
		}
	}
	return l.devices, l.flush()
}

func (d *sysfsDevice) set(key, value string) error {
	var err error
	switch key {
	case "realpath":
		d.Realpath = value
	case "modalias":
		d.Modalias = value
	case "iommu_group":
		d.IOMMUGroup, err = intValue(value)
	case "numa_node":
		d.NUMANode, err = intValue(value)
	case "config":
		var enc *string
		if enc, err = encodedValue(value); err == nil {
			d.Config = *enc
		}
	case "vpd":
		d.VPD, err = encodedValue(value)
	default:
		if s, ok := strings.CutPrefix(key, "subsystem."); ok {
			names := strings.Fields(value)
			sort.Strings(names)
			d.Subsystems[s] = append([]string{}, names...)
		}
	}
	return err
}

func intValue(s string) (*int, error) {
	n, err := strconv.Atoi(s)
	return &n, err
}

// encodedValue encodes hex bytes as rdma_topo does.
func encodedValue(s string) (*string, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	enc, err := ZlibBase64(b)
	return &enc, err
}

// ZlibBase64 encodes bytes as rdma_topo writes a config space or VPD in a
// dump: zlib-compressed, then base64-encoded.
func ZlibBase64(b []byte) (string, error) {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(b); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(z.Bytes()), nil
}

// capturePCISysfs records what sysfs gives when `rdma_topo dump` couldn't
// run: the same functions, files and links, in the dump's format.
func (c *collector) capturePCISysfs() {
	// An interrupted run leaves an earlier run's dump alone.
	if c.ctx.Err() != nil {
		return
	}
	path := filepath.Join(c.dir, PCISysfsDumpFile)
	if !c.capture(PCISysfsDumpFile, strings.NewReader(pciSysfsScript), c.hostStdin("sh", "-s")...) {
		// A listing cut short holds raw VPD and config space, serial numbers
		// among them, that scrub can't decode; none of it is kept.
		if _, err := os.Stat(path); err == nil {
			c.captureText(PCISysfsDumpFile, "", nil)
		}
		return
	}
	listing, err := os.ReadFile(path)
	if err == nil {
		var dump []byte
		if dump, err = sysfsDump(listing); err == nil {
			err = os.WriteFile(path, dump, 0o644)
		}
	}
	if err != nil {
		c.captureText(PCISysfsDumpFile, "", errors.Join(errors.New("reading the PCI sysfs listing"), err))
	}
}
