package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/cedar2025/xboard-node/scripts/internal/sources"
)

func main() {
	generate := flag.Bool("print-lock", false, "rebuild from pinned Git commits and print a candidate lock")
	tags := flag.String("packages", "", "also verify selected package directories using these build tags")
	goos := flag.String("os", "", "cross-build OS")
	arch := flag.String("arch", "", "cross-build architecture")
	flag.Parse()
	run := sources.Verify
	if *generate {
		run = sources.PrintLock
	} else if *tags != "" {
		run = func() error {
			if err := sources.Verify(); err != nil {
				return err
			}
			return sources.CheckPackages(*tags, *goos, *arch)
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "prepared sources:", err)
		fmt.Fprintln(os.Stderr, "Use a fresh checkout with make prepare or unpack the matching source archive in an empty directory.")
		os.Exit(1)
	}
}
