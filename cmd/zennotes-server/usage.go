package main

import (
	"fmt"

	"github.com/ZenNotes/znserver"
)

// infoText is what a first argument asks to be told, or "" when it asks for
// nothing and the server starts. Without this, asking for help started a server
// on the vault in the environment.
func infoText(arg string) string {
	switch arg {
	case "help", "--help", "-help", "-h":
		return usage
	case "version", "--version", "-version", "-v":
		return fmt.Sprintf("ZenNotes Server v%s\n", znserver.Version())
	}
	return ""
}

const usage = `Usage: zennotes-server [command]

With no command, starts the server.

Commands:
  healthcheck  Ask the server running here whether it is healthy
  help         Show this help
  version      Show the version

The server is set up with environment variables. The ones most setups need:
  ZENNOTES_DEFAULT_VAULT_PATH  The folder with your notes
  ZENNOTES_BIND                The address to listen on
  ZENNOTES_AUTH_TOKEN          The token a client signs in with
  ZENNOTES_AUTH_TOKEN_FILE     A file to read that token from
  ZENNOTES_BEHIND_TLS=1        A TLS proxy is in front

All of them: https://github.com/ZenNotes/znserver#readme
`
