// Command arbordb signs in to the ArborDB console, creates keys and runs read-only queries.
package main

import (
	"os"

	"github.com/arbordb-io/cli/internal/cmd"
)

func main() { os.Exit(cmd.Main()) }
