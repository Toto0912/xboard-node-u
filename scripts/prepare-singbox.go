// Prepare the pinned upstream sing-box source and apply the reviewed node patch.
// Run from the repository root: go run ./scripts/prepare-singbox.go
package main

import (
	"fmt"
	"os"

	"github.com/cedar2025/xboard-node/scripts/internal/sources"
)

func main() {
	kernel := sources.SingBox
	if err := kernel.Prepare(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("sing-box v1.14.9 + Xboard compatibility patch ready")
}
