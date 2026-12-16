// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package liveports is the live-ports file: the simulated Ethernet ports that
// exist on a node right now, as the node agent's netdev simulator writes them.
// While the node agent is staged, a port is listed only while its network
// interface is in the node's network namespace, so a reader can rely on every
// listed name being a real link there. When the agent dies, as on a SIGKILL,
// the kernel removes the interfaces at once, but the file keeps its lines
// until the next agent's first Stage empties or rewrites it. A part of the
// agent reads it during a reconcile, after Stage; any other reader checks the
// agent's /stagedz first, which stays closed until then.
//
// The file sits at RelPath under the node agent's host path, one line per
// port:
//
//	<ifname> <mac> <function> <switch> <switch-port>
//
// with "-" for a port without a switch. Lines starting with "#" are comments.
//
// The writer adds a line only after its interface exists and removes it
// before the interface goes; a starting agent empties the file its
// predecessor left. It changes the file in place, never by rename, with one
// write, while it holds the agent's staging lock (package staginggate). A reader that holds the lock's
// shared side never sees a write in progress; Read, without it, reports one it
// catches as ErrPartial, and the reader reads again. A read caught between
// two lines returns a prefix of the new list instead; that is safe, since the
// writer truncates the file first, so a prefix lists fewer ports, never one
// that doesn't exist.
package liveports

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// RelPath is where the file sits below the node agent's host path.
const RelPath = "network/ports"

// none stands for an empty field in the file.
const none = "-"

const header = "# ifname mac function switch switch-port\n"

// Port is one live simulated Ethernet port.
type Port struct {
	// Name is the interface name in the node's network namespace.
	Name string
	// MAC is the interface's hardware address.
	MAC string
	// Function is the PCI address of the NIC function the port is on.
	Function string
	// Switch and SwitchPort name the switch port the port is cabled to;
	// both empty for a port without one.
	Switch, SwitchPort string
}

// Path is the file's path below root, the node agent's host path.
func Path(root string) string { return filepath.Join(root, RelPath) }

// Marshal formats ports as the file's content.
func Marshal(ports []Port) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(header)
	for _, p := range ports {
		fields := []string{p.Name, p.MAC, p.Function, orNone(p.Switch), orNone(p.SwitchPort)}
		for _, f := range fields {
			if f == "" || strings.ContainsFunc(f, unicode.IsSpace) || strings.HasPrefix(f, "#") {
				return nil, fmt.Errorf("port %q: field %q can't be written as one word", p.Name, f)
			}
		}
		if (p.Switch == "") != (p.SwitchPort == "") {
			return nil, fmt.Errorf("port %q: switch %q and switch port %q must be set together", p.Name, p.Switch, p.SwitchPort)
		}
		b.WriteString(strings.Join(fields, " "))
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// Parse reads the file's content.
func Parse(data []byte) ([]Port, error) {
	var out []Port
	s := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; s.Scan(); n++ {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 5 {
			return nil, fmt.Errorf("line %d: want 5 fields, got %d", n, len(f))
		}
		p := Port{Name: f[0], MAC: f[1], Function: f[2], Switch: fromNone(f[3]), SwitchPort: fromNone(f[4])}
		if (p.Switch == "") != (p.SwitchPort == "") {
			return nil, fmt.Errorf("line %d: switch and switch port must both be %q or neither", n, none)
		}
		out = append(out, p)
	}
	return out, s.Err()
}

// ErrPartial is Read's error for a file caught while it was being written:
// it lacks the header Write puts first or the newline that ends every line.
var ErrPartial = errors.New("live-ports file caught mid-write; read it again")

// Read reads the file at path. A missing file lists no ports.
func Read(path string) ([]Port, error) {
	data, err := readOnce(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, []byte(header)) || data[len(data)-1] != '\n' {
		return nil, ErrPartial
	}
	return Parse(data)
}

// Write replaces the file at path with ports, creating it and its directory
// when missing. It changes the file in place with a single write, never by
// rename: a reader that holds the file, or a bind mount of it, keeps seeing
// the current content.
func Write(path string, ports []Port) error {
	data, err := Marshal(ports)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func orNone(s string) string {
	if s == "" {
		return none
	}
	return s
}

func fromNone(s string) string {
	if s == none {
		return ""
	}
	return s
}

// readOnce reads the whole file with a single read. os.ReadFile reads until
// EOF, which takes a second read; a Write landing between the two joins the
// head of the old content to the tail of the new one: a malformed line, or a
// port neither write listed, that still starts with the header and ends in a
// newline. A file that fills the buffer is read again from the start into a
// larger one.
func readOnce(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	size := 4096
	if info, err := f.Stat(); err == nil && info.Size() >= int64(size) {
		size = 2 * int(info.Size())
	}
	for {
		buf := make([]byte, size)
		n, err := f.Read(buf)
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if n < len(buf) {
			return buf[:n], nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		size *= 2
	}
}
