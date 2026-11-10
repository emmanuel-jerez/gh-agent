// Command gh-agent is a deliberately narrow GitHub CLI for AI agents.
package main

import (
	"os"

	"gh-agent/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
