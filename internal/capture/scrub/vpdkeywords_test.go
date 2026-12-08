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

package scrub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/collect"
)

// pciVPDKeywords is pci-vpd.txt for a NIC function with the keywords a
// ConnectX NIC carries, an NVMe drive with another vendor's, a NIC function
// without VPD, and an older capture's line. Every value is invented.
const pciVPDKeywords = "0006:01:00.0: name=Example Dual ConnectX Adapter | Liquid Cooled | PN=900-9X000-0000-000 | EC=A2 | " +
	"V2=900-9X000-0000-000 | SN=" + nicSerial + " | V3=" + nicV3 + " | VA=MLX:MN=MLNX:CSKU=V2:UUID=V3:PCI=V0:MODL=EX | " +
	"V0=PCIeGen6 x16 | VU=" + nicVU + "MLNXS0D0F0\n" +
	"0007:01:00.0: name=EXAMPLE-NVME-7T6 | MN=1234 | SN=NVSN00420042 | VF=EX123456 | VP=0123456789abcdef0123456789\n" +
	"0006:01:00.1:\n" +
	"0008:01:00.0: PN 900-9X000-0000-000\n"

func TestVPDKeywordsKeepTheProductAndTheLengthOfTheRest(t *testing.T) {
	t.Parallel()
	s := newScrubber(nil)
	s.learnFile(collect.PCIVPDFile, []byte(pciVPDKeywords))
	raw, err := s.scrubFile(collect.PCIVPDFile, []byte(pciVPDKeywords))
	require.NoError(t, err)
	require.Equal(t, "0006:01:00.0: name=Example Dual ConnectX Adapter | Liquid Cooled | PN=900-9X000-0000-000 | EC=A2 | "+
		"V2=900-9X000-0000-000 | SN=<12B> | V3=<32B> | VA=<42B> | V0=<12B> | VU=<74B>\n"+
		"0007:01:00.0: name=EXAMPLE-NVME-7T6 | MN=1234 | SN=<12B> | VF=<8B> | VP=<26B>\n"+
		"0006:01:00.1:\n"+
		"0008:01:00.0: PN 900-9X000-0000-000\n", string(raw))

	again, err := newScrubber(nil).scrubFile(collect.PCIVPDFile, raw)
	require.NoError(t, err)
	require.Equal(t, string(raw), string(again), "scrubbing the output again changes nothing")
}

// A serial only pci-vpd.txt names is scrubbed from every file of the run.
func TestRunScrubsAVPDKeywordSerialEverywhere(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "node-a")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, collect.PCIVPDFile), []byte(pciVPDKeywords), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "kernel-log-nic-gpu.txt"), []byte("[3.1] mlx5_core 0006:01:00.0: board "+nicSerial+"\n"), 0o600))
	dst := filepath.Join(t.TempDir(), "out")
	require.Equal(t, 0, run(options{out: dst}, nil, []string{src}, &strings.Builder{}))
	b, err := os.ReadFile(filepath.Join(dst, "node-a", "kernel-log-nic-gpu.txt"))
	require.NoError(t, err)
	require.Equal(t, "[3.1] mlx5_core 0006:01:00.0: board 1650000000001\n", string(b))
}

// A key the scrubber doesn't expect, lowercase or a control character, is
// still a field of its own and can't join a kept value; a line that doesn't
// parse keeps only its length. Every value is invented.
func TestVPDKeywordsFailClosed(t *testing.T) {
	t.Parallel()
	in := "0006:02:00.0: PN=900-9X000-0000-000 | sn=EXSN0099 | EC=A1\n" +
		"0006:02:00.1: PN=900-9X000-0000-000 | \x01N=EXSN0098\n" +
		"0006:02:00.2: PN=900-9X000-0000-000 | S =EXSN0097\n" +
		"0006:03:00.0: board EXSN0096 without fields\n" +
		"EXSN0095=after a broken key\n"
	out, err := newScrubber(nil).scrubFile(collect.PCIVPDFile, []byte(in))
	require.NoError(t, err)
	require.Equal(t, "0006:02:00.0: PN=900-9X000-0000-000 | sn=<8B> | EC=A1\n"+
		"0006:02:00.1: PN=900-9X000-0000-000 | \x01N=<8B>\n"+
		"0006:02:00.2: <35B>\n"+
		"0006:03:00.0: <29B>\n"+
		"<27B>\n", string(out))

	again, err := newScrubber(nil).scrubFile(collect.PCIVPDFile, out)
	require.NoError(t, err)
	require.Equal(t, string(out), string(again), "scrubbing the output again changes nothing")
}
