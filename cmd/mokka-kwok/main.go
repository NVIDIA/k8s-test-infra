// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Command mokka-kwok runs the rack-scoped KWOK data plane.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/NVIDIA/k8s-test-infra/internal/kwok"
)

func main() {
	if err := kwok.NewCommand().Run(context.Background(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "mokka-kwok: %v\n", err)
		os.Exit(1)
	}
}
