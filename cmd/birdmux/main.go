// Command birdmux runs several NetBird profiles at once.
package main

import (
	"os"

	"github.com/nnnc-org/birdmux/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
