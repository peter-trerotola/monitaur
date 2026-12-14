// Command mcpfake is a scripted MCP server over stdio, for tests that need a
// real server in a real process.
//
// The in-process fakes in internal/testkit cover the source's own tests. This
// binary exists for the cookbook suite, which runs each documented recipe
// verbatim as a shell command line: a recipe says `--server-cmd 'npx -y
// slack-mcp-server'` and the fixture rewrites that one target to this program,
// so the command the documentation shows is the command the test runs.
//
// The script is a JSON [testkit.MCPScript] read from the file named by
// -script, or from the MONTITAUR_MCP_STUB environment variable.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/peter-trerotola/montitaur/internal/testkit"
)

func main() {
	script := flag.String("script", "", "path to a JSON script describing the server's behaviour")
	flag.Parse()

	var s testkit.MCPScript
	raw, err := load(*script)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcpfake:", err)
		os.Exit(2)
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			fmt.Fprintln(os.Stderr, "mcpfake: bad script:", err)
			os.Exit(2)
		}
	}

	if err := testkit.NewMCPServer(s).Run(context.Background(), &mcpsdk.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "mcpfake:", err)
		os.Exit(1)
	}
}

// load reads the script from a file when one is named, and from the
// environment otherwise. No script at all is legal: the default server offers
// one tool that returns nothing, which is enough to prove a connection.
func load(path string) ([]byte, error) {
	if path != "" {
		raw, err := os.ReadFile(path) //nolint:gosec // reading the script the test wrote is the point
		if err != nil {
			return nil, fmt.Errorf("read script: %w", err)
		}
		return raw, nil
	}
	if env, ok := os.LookupEnv(testkit.MCPStubEnv); ok {
		return []byte(env), nil
	}
	return nil, nil
}
