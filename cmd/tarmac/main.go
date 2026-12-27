package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gkgy/tarmac/internal/cli"
	"github.com/gkgy/tarmac/internal/mcp"
)

func main() {
	entry := os.Getenv("TARMAC_ENTRYPOINT")
	if entry == "" {
		entry = filepath.Base(os.Args[0])
	}
	switch entry {
	case "tarmacd", "legiond":
		os.Exit(cli.RunDaemon())
	case "tarmac-mcp", "legion-mcp":
		direct := false
		for _, a := range os.Args[1:] {
			if a == "--direct" {
				direct = true
			}
		}
		if err := mcp.RunStdio(direct); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		os.Exit(cli.Run(os.Args[1:]))
	}
}
