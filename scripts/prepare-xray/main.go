// Prepare the pinned upstream xray-core source and apply the reviewed node patch.
// Run from the repository root: go run ./scripts/prepare-xray
package main

import (
	"fmt"
	"os"

	"github.com/cedar2025/xboard-node/scripts/internal/sources"
)

func main() {
	kernel := sources.Xray
	if err := kernel.Prepare(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("xray-core v26.11.9 + Xboard compatibility patch ready")
}
