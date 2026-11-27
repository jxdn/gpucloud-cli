// Command hubctl is the command-line client for NUS-IT GPU Cloud.
package main

import (
	"os"

	"github.com/jxdn/gpucloud-cli/internal/cli"
)

func main() {
	if err := cli.NewRootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}
