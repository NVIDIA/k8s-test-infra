// Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

// Package main provides a stub generator for the mock NVML bridge.
//
// This generator scans the NVML Go wrapper (nvml.go) for all exported functions,
// then scans the bridge directory for existing implementations, and generates
// stubs only for functions that are not yet implemented. It parses nvml.h to
// extract correct C function prototypes so that generated stubs have
// ABI-compatible signatures.
//
// Usage:
//
//	go run ./cmd/generate-bridge \
//	    -input $GO_NVML_DIR/pkg/nvml/nvml.go \
//	    -header $GO_NVML_DIR/pkg/nvml/nvml.h \
//	    -bridge pkg/gpu/mocknvml/bridge \
//	    -output pkg/gpu/mocknvml/bridge/stubs_generated.go
//
// The go-nvml sources live in the module cache under a version-stamped path, so
// `make gen` downloads the module and passes the resolved paths in; run it
// rather than invoking this generator by hand.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//nolint:cyclop // existing complexity; refactor deferred
func main() {
	input := flag.String("input", "", "NVML Go wrapper file (nvml.go)")
	header := flag.String("header", "", "NVML C header file for prototype extraction (nvml.h)")
	bridge := flag.String("bridge", "pkg/gpu/mocknvml/bridge", "Bridge directory to scan for existing implementations")
	output := flag.String("output", "pkg/gpu/mocknvml/bridge/stubs_generated.go", "Output file for generated stubs")
	stats := flag.Bool("stats", false, "Print coverage statistics and exit")
	validate := flag.Bool("validate", false, "Validate hand-written export parameter counts against nvml.h prototypes")
	symbols := flag.String("symbols", "", "File listing the exported symbols of a real libnvidia-ml.so (`nm -D --defined-only` output or bare names); report how the bridge answers each and exit")
	mockSymbols := flag.String("mock-symbols", "", "With -symbols: the same listing for the built mock library, to count exports the bridge sources do not show")
	flag.Parse()

	if *symbols != "" {
		if err := runSymbols(os.Stdout, *symbols, *mockSymbols, *bridge); err != nil {
			log.Fatalf("%v", err)
		}
		return
	}

	if *stats {
		allFunctions, err := parseNVMLFunctions(requirePath("input", *input))
		if err != nil {
			log.Fatalf("Failed to parse input: %v", err)
		}
		printStats(os.Stdout, allFunctions, *bridge)
		return
	}

	if *validate {
		headerFile, err := os.Open(requirePath("header", *header))
		if err != nil {
			log.Fatalf("Failed to open header: %v", err)
		}
		defer func() { _ = headerFile.Close() }()

		prototypes, err := parseNVMLPrototypes(headerFile)
		if err != nil {
			log.Fatalf("Failed to parse header: %v", err)
		}

		mismatches, err := validateSignatures(*bridge, prototypes)
		if err != nil {
			log.Fatalf("Failed to scan bridge directory: %v", err)
		}
		if len(mismatches) == 0 {
			fmt.Println("All hand-written exports match nvml.h parameter counts.")
			return
		}
		for _, m := range mismatches {
			fmt.Printf("WARNING: %s\n", m)
		}
		os.Exit(1)
	}

	inputPath, headerPath := requirePath("input", *input), requirePath("header", *header)

	// Step 1: Parse input file to get all NVML function names
	allFunctions, err := parseNVMLFunctions(inputPath)
	if err != nil {
		log.Fatalf("Failed to parse input: %v", err)
	}

	// Step 2: Parse nvml.h to get C function prototypes
	headerFile, err := os.Open(headerPath)
	if err != nil {
		log.Fatalf("Failed to open header: %v", err)
	}
	defer func() { _ = headerFile.Close() }()

	prototypes, err := parseNVMLPrototypes(headerFile)
	if err != nil {
		log.Fatalf("Failed to parse header: %v", err)
	}
	log.Printf("Parsed %d C prototypes from %s", len(prototypes), headerPath)

	// Step 3: Scan bridge directory for existing //export functions
	existingFunctions, err := scanBridgeExports(*bridge)
	if err != nil {
		log.Fatalf("Failed to scan bridge: %v", err)
	}

	// Step 4: Find missing functions (need stubs)
	missingFunctions := findMissing(allFunctions, existingFunctions)

	log.Printf("Found %d total NVML functions", len(allFunctions))
	log.Printf("Found %d existing implementations", len(existingFunctions))
	log.Printf("Generating %d stub functions", len(missingFunctions))

	// Step 5: Generate stub file with correct ABI signatures
	code := generateStubsFileWithPrototypes(missingFunctions, prototypes)

	formatted, err := format.Source([]byte(code))
	if err != nil {
		log.Printf("Warning: formatting failed: %v", err)
		formatted = []byte(code)
	}

	if err := os.WriteFile(*output, formatted, 0o644); err != nil {
		log.Fatalf("Failed to write: %v", err)
	}

	log.Printf("Successfully generated %s", *output)
}

// makeGenHint names the flow that owns dependency resolution, so every failure to
// locate a go-nvml source points at it rather than at a half-expanded path.
const makeGenHint = "run `make gen`, which downloads go-nvml and passes its resolved paths in"

// requirePath rejects a source path that is unset or unreadable. Both happen when
// the generator is run outside `make gen`: the flag is missing, or GO_NVML_DIR is
// unset and the go:generate directive expands to a bare "/pkg/nvml/nvml.go".
func requirePath(name, value string) string {
	if value == "" {
		log.Fatalf("-%s is required; %s", name, makeGenHint)
	}
	if _, err := os.Stat(value); err != nil {
		log.Fatalf("-%s %q is unreadable: %v; %s", name, value, err, makeGenHint)
	}
	return value
}

// parseNVMLFunctions extracts the C symbol behind every "nvml" wrapper in the
// input file. A wrapper's Go name is not always the symbol it calls: go-nvml
// names its bindings to the legacy unversioned entry points with a _v1 suffix
// (nvmlDeviceGetAttributes_v1 calls C.nvmlDeviceGetAttributes), and no real
// driver exports those _v1 names. The library must export what the C side
// links against, so the called symbol wins and the Go name is only the
// fallback for a wrapper that calls nothing.
func parseNVMLFunctions(filename string) ([]string, error) {
	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	var functions []string
	for _, decl := range node.Decls {
		funcDecl, ok := decl.(*ast.FuncDecl)
		if !ok || !strings.HasPrefix(funcDecl.Name.Name, "nvml") {
			continue
		}
		name := calledCSymbol(funcDecl)
		if name == "" {
			name = funcDecl.Name.Name
		}
		if !seen[name] {
			seen[name] = true
			functions = append(functions, name)
		}
	}

	return functions, nil
}

// calledCSymbol returns the first C.nvml* function a wrapper calls, or "".
func calledCSymbol(funcDecl *ast.FuncDecl) string {
	if funcDecl.Body == nil {
		return ""
	}
	var name string
	ast.Inspect(funcDecl.Body, func(n ast.Node) bool {
		if name != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && strings.HasPrefix(sel.Sel.Name, "nvml") {
			name = sel.Sel.Name
			return false
		}
		return true
	})
	return name
}

// scanBridgeExports scans all .go files in the bridge directory for //export comments.
// Returns a map of function names that are already exported.
func scanBridgeExports(bridgeDir string) (map[string]bool, error) {
	exports := make(map[string]bool)

	err := filepath.Walk(bridgeDir, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		// Skip the stubs_generated.go file to avoid circular dependency
		// but include bridge_generated.go since it contains existing implementations
		if strings.HasSuffix(path, "stubs_generated.go") {
			return nil
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		lines := strings.Split(string(content), "\n")
		for i, line := range lines {
			var nextLine string
			if i+1 < len(lines) {
				nextLine = strings.TrimSpace(lines[i+1])
			}
			if name := exportedFuncName(strings.TrimSpace(line), nextLine); name != "" {
				exports[name] = true
			}
		}
		return nil
	})

	return exports, err
}

// exportedFuncName parses a single trimmed source line for a cgo //export
// directive and returns the exported function name. Handles both the inline
// form ("//export foo") and the split form ("//export\nfunc foo(...)").
// Returns "" when the line is not an //export directive or the name cannot
// be resolved.
func exportedFuncName(trimmed, nextLine string) string {
	if name, ok := strings.CutPrefix(trimmed, "//export "); ok {
		return strings.TrimSpace(name)
	}
	if !strings.HasPrefix(trimmed, "//export") || !strings.HasPrefix(nextLine, "func ") {
		return ""
	}
	// Split form: "func nvmlInit_v2(..."
	parts := strings.Fields(nextLine)
	if len(parts) < 2 {
		return ""
	}
	return strings.Split(parts[1], "(")[0]
}

// findMissing returns functions that exist in allFunctions but not in existingFunctions.
func findMissing(allFunctions []string, existingFunctions map[string]bool) []string {
	var missing []string
	for _, fn := range allFunctions {
		if !existingFunctions[fn] {
			missing = append(missing, fn)
		}
	}
	// Sort for consistent output
	sort.Strings(missing)
	return missing
}

// generateStubsFileWithPrototypes generates the stub file content with correct
// ABI-compatible function signatures parsed from nvml.h.
func generateStubsFileWithPrototypes(functions []string, prototypes map[string]FuncProto) string {
	var buf strings.Builder

	// The SPDX header is written separately so no line of this file starts with
	// the "Code generated" marker, which would make linters skip the generator.
	buf.WriteString("// SPDX-License-Identifier: Apache-2.0\n// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION\n")
	buf.WriteString(`// Code generated by cmd/generate-bridge. DO NOT EDIT.
// Copyright (c) 2025-2026, NVIDIA CORPORATION.  All rights reserved.
//
// This file contains stub implementations for NVML functions that are
// not yet implemented in hand-written files.
//
// To implement a function, add it to one of the implementation files
// (init.go, device.go, device_info.go, system.go) and regenerate this file.
// The generator will automatically detect the new implementation and
// remove the stub.

package main

/*
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

// Include NVML type definitions for strict ABI compatibility.
#include "nvml_types.h"
*/
import "C"

`)

	if len(functions) == 0 {
		buf.WriteString("// All NVML functions are implemented - no stubs needed.\n")
		return buf.String()
	}

	var stubs strings.Builder
	stubs.WriteString(fmt.Sprintf("// %d stub functions for unimplemented NVML functions.\n", len(functions)))
	stubs.WriteString("// These return NVML_ERROR_NOT_SUPPORTED (3).\n\n")

	var withProto, withoutProto int
	for _, fn := range functions {
		proto, ok := lookupProto(fn, prototypes)
		if ok {
			// Use the actual function name (not the fallback name)
			proto.Name = fn
			stubs.WriteString(generateStubWithSignature(proto))
			stubs.WriteString("\n")
			withProto++
		} else {
			// Fallback: generate zero-arg stub if no prototype found
			stubs.WriteString(fmt.Sprintf("//export %s\n", fn))
			stubs.WriteString(fmt.Sprintf("func %s() C.nvmlReturn_t {\n", fn))
			stubs.WriteString(fmt.Sprintf("\treturn stubReturn(\"%s\")\n", fn))
			stubs.WriteString("}\n\n")
			withoutProto++
		}
	}

	if strings.Contains(stubs.String(), "unsafe.Pointer") {
		buf.WriteString("import \"unsafe\"\n\n")
	}
	buf.WriteString(stubs.String())

	if withoutProto > 0 {
		log.Printf("Warning: %d functions had no prototype in nvml.h (generated zero-arg stubs)", withoutProto)
	}
	log.Printf("Generated %d stubs with correct signatures, %d without", withProto, withoutProto)

	return buf.String()
}

// printStats writes NVML function coverage statistics to w.
//
//nolint:cyclop // existing complexity; refactor deferred
func printStats(w io.Writer, allFunctions []string, bridgeDir string) {
	exports, err := scanBridgeExports(bridgeDir)
	if err != nil {
		_, _ = fmt.Fprintf(w, "Error scanning bridge: %v\n", err)
		return
	}

	// Count only exports that correspond to functions in allFunctions
	// to avoid overcounting bridge-internal exports not in nvml.go.
	allSet := make(map[string]bool, len(allFunctions))
	for _, fn := range allFunctions {
		allSet[fn] = true
	}
	implemented := 0
	for fn := range exports {
		if allSet[fn] {
			implemented++
		}
	}

	total := len(allFunctions)
	stubs := total - implemented
	pctImpl := 0.0
	pctStub := 0.0
	if total > 0 {
		pctImpl = float64(implemented) / float64(total) * 100
		pctStub = float64(stubs) / float64(total) * 100
	}

	_, _ = fmt.Fprintf(w, "NVML Function Coverage:\n")
	_, _ = fmt.Fprintf(w, "  Total functions:               %d\n", total)
	_, _ = fmt.Fprintf(w, "  Hand-written implementations:  %d (%.1f%%)\n", implemented, pctImpl)
	_, _ = fmt.Fprintf(w, "  Generated stubs:               %d (%.1f%%)\n", stubs, pctStub)

	// Per-file breakdown
	fileCounts := make(map[string]int)
	err = filepath.Walk(bridgeDir, func(path string, _ os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "stubs_generated.go") {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		count := 0
		for _, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//export ") {
				count++
			}
		}
		if count > 0 {
			fileCounts[filepath.Base(path)] = count
		}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintf(w, "  Error scanning files: %v\n", err)
		return
	}

	if len(fileCounts) > 0 {
		_, _ = fmt.Fprintf(w, "\n  By file:\n")
		var files []string
		for f := range fileCounts {
			files = append(files, f)
		}
		sort.Strings(files)
		for _, f := range files {
			_, _ = fmt.Fprintf(w, "    %-20s %d functions\n", f+":", fileCounts[f])
		}
	}
}

// validateSignatures checks that hand-written //export functions have the
// correct number of parameters compared to their C prototypes in nvml.h.
// Returns a list of mismatch descriptions and any walk error.
//
//nolint:cyclop // existing complexity; refactor deferred
func validateSignatures(bridgeDir string, prototypes map[string]FuncProto) ([]string, error) {
	var mismatches []string

	err := filepath.Walk(bridgeDir, func(path string, _ os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "stubs_generated.go") {
			return err
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		lines := strings.Split(string(content), "\n")
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "//export ") {
				continue
			}
			funcName := strings.TrimSpace(strings.TrimPrefix(trimmed, "//export "))

			// Find the func line (should be next non-empty line)
			goParamCount := 0
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				funcLine := strings.TrimSpace(lines[j])
				if strings.HasPrefix(funcLine, "func ") {
					parenOpen := strings.Index(funcLine, "(")
					parenClose := strings.Index(funcLine, ")")
					if parenOpen >= 0 && parenClose > parenOpen {
						paramStr := strings.TrimSpace(funcLine[parenOpen+1 : parenClose])
						if paramStr == "" {
							goParamCount = 0
						} else {
							goParamCount = strings.Count(paramStr, ",") + 1
						}
					}
					break
				}
			}

			// Look up C prototype
			proto, ok := lookupProto(funcName, prototypes)
			if !ok {
				continue
			}

			if goParamCount != len(proto.Params) {
				mismatches = append(mismatches, fmt.Sprintf(
					"%s:%d: %s has %d Go params but nvml.h prototype has %d C params",
					filepath.Base(path), i+1, funcName, goParamCount, len(proto.Params),
				))
			}
		}
		return nil
	})

	return mismatches, err
}

// runSymbols compares the symbols a real libnvidia-ml.so exports with the
// bridge, so the gap to a real driver is measured against the driver, not only
// against go-nvml's list.
func runSymbols(w io.Writer, symbolsFile, mockFile, bridgeDir string) error {
	realSyms, err := readSymbolFile(symbolsFile)
	if err != nil {
		return err
	}
	var built map[string]bool
	if mockFile != "" {
		names, err := readSymbolFile(mockFile)
		if err != nil {
			return err
		}
		built = make(map[string]bool, len(names))
		for _, n := range names {
			built[n] = true
		}
	}
	handWritten, err := scanBridgeExports(bridgeDir)
	if err != nil {
		return err
	}
	stubs, err := scanStubExports(bridgeDir)
	if err != nil {
		return err
	}
	printSymbolReport(w, realSyms, handWritten, stubs, built)
	return nil
}

func readSymbolFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseSymbolList(f)
}

// parseSymbolList reads `nm -D --defined-only` output ("addr T name") or one
// name per line, and keeps the nvml* names. Version suffixes (nvmlInit@@v1) are
// dropped.
func parseSymbolList(r io.Reader) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		name, _, _ := strings.Cut(fields[len(fields)-1], "@")
		if !strings.HasPrefix(name, "nvml") || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out, sc.Err()
}

// scanStubExports returns the functions exported by the generated stubs file.
func scanStubExports(bridgeDir string) (map[string]bool, error) {
	exports := map[string]bool{}
	content, err := os.ReadFile(filepath.Join(bridgeDir, "stubs_generated.go"))
	if os.IsNotExist(err) {
		return exports, nil
	}
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(content), "\n")
	for i, line := range lines {
		var next string
		if i+1 < len(lines) {
			next = strings.TrimSpace(lines[i+1])
		}
		if name := exportedFuncName(strings.TrimSpace(line), next); name != "" {
			exports[name] = true
		}
	}
	return exports, nil
}

// symbolClasses is how the bridge answers each symbol of the real library.
type symbolClasses struct {
	implemented, stubbed, builtOnly, absent, extra []string
}

// classifySymbols sorts the real library's symbols by how the bridge answers
// them. With built, the symbols of the compiled mock library, a name the
// library exports without a //export in the bridge sources counts as exported
// rather than missing; such a name means the sources and the build disagree.
func classifySymbols(realSyms []string, handWritten, stubs, built map[string]bool) symbolClasses {
	var c symbolClasses
	realSet := make(map[string]bool, len(realSyms))
	for _, name := range realSyms {
		realSet[name] = true
		switch {
		case handWritten[name]:
			c.implemented = append(c.implemented, name)
		case stubs[name]:
			c.stubbed = append(c.stubbed, name)
		case built[name]:
			c.builtOnly = append(c.builtOnly, name)
		default:
			c.absent = append(c.absent, name)
		}
	}
	for _, set := range []map[string]bool{handWritten, stubs, built} {
		for name := range set {
			if !realSet[name] && !contains(c.extra, name) {
				c.extra = append(c.extra, name)
			}
		}
	}
	sort.Strings(c.extra)
	return c
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

func printSymbolReport(w io.Writer, realSyms []string, handWritten, stubs, built map[string]bool) {
	c := classifySymbols(realSyms, handWritten, stubs, built)
	total := len(realSyms)
	pct := func(n int) float64 {
		if total == 0 {
			return 0
		}
		return float64(n) / float64(total) * 100
	}
	_, _ = fmt.Fprintf(w, "Symbols exported by the real library: %d\n", total)
	_, _ = fmt.Fprintf(w, "  Implemented by the bridge:      %d (%.1f%%)\n", len(c.implemented), pct(len(c.implemented)))
	_, _ = fmt.Fprintf(w, "  Generated stubs (NOT_SUPPORTED): %d (%.1f%%)\n", len(c.stubbed), pct(len(c.stubbed)))
	if built != nil {
		_, _ = fmt.Fprintf(w, "  Exported by the built library:  %d (%.1f%%)\n", len(c.builtOnly), pct(len(c.builtOnly)))
	}
	_, _ = fmt.Fprintf(w, "  Not exported by the bridge:     %d (%.1f%%)\n", len(c.absent), pct(len(c.absent)))
	_, _ = fmt.Fprintf(w, "  Exported by the bridge only:    %d\n", len(c.extra))
	if built == nil && len(c.absent) > 0 {
		_, _ = fmt.Fprintln(w, "  Note: the bridge sources were scanned, not the built library; pass -mock-symbols\n  (nm -D of the built mock library) to check what it actually exports.")
	}
	listSymbols(w, "Not exported by the bridge (a program linked against the library fails to load; go-nvml fails per call)", c.absent)
	listSymbols(w, "Exported by the bridge but not by the real library", c.extra)
	listSymbols(w, "Stubs: the real library answers these, the mock answers NOT_SUPPORTED", c.stubbed)
}

func listSymbols(w io.Writer, title string, names []string) {
	if len(names) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\n%s (%d):\n", title, len(names))
	for _, n := range names {
		_, _ = fmt.Fprintf(w, "  %s\n", n)
	}
}
