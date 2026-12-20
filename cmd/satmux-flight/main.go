// Command satmux-flight runs a throwaway satmux relay and routes your Mac through it. See README.md.
package main

import (
	"os"

	"github.com/alexg0/satmux-flight/internal/cli"
)

// Set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

func main() {
	os.Exit(cli.Run(version, os.Args[1:], os.Stdout, os.Stderr))
}
