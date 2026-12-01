package api

import (
	"sync"
	"testing"

	"github.com/giantswarm/mcp-toolkit/tooldesc"

	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/giantswarm/mcp-toolkit/tooldesc/tooldesctest"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

// docsServer registers every tool; none depends on the mode or the GitHub
// App.
var docsServer = sync.OnceValue(func() *mcpserver.MCPServer { return buildServer(true) })

// TestToolsDocIsCurrent keeps docs/tools.md — every tool's description and
// input schema as a model reads them — equal to the registered tools.
// TOOLS_DOC_UPDATE=1 rewrites the file (`make tools-doc`).
func TestToolsDocIsCurrent(t *testing.T) {
	page, err := tooldescmcpgo.RenderServerDoc(docsServer(), "# The tools\n\nGenerated from the registered tools (`make tools-doc`); through muster every tool is `x_cluster-manager_<name>`. "+
		"Every tool is registered in every mode; mode `commit` needs the server registered with its GitHub App (`get_info` `modes.commit`).")
	require.NoError(t, err)
	tooldesctest.AssertDocFile(t, "../../docs/tools.md", page)
}

// TestToolDescriptionBudgets holds the registered descriptions to the
// budget of giantswarm/giantswarm#38592.
func TestToolDescriptionBudgets(t *testing.T) {
	require.NoError(t, tooldescmcpgo.CheckServer(docsServer(), tooldesc.DefaultBudget))
}

// TestReadOnlyToolsAreNotDestructive: a read-only tool says so in full, or
// mcp-go's defaults report it destructive and not idempotent.
func TestReadOnlyToolsAreNotDestructive(t *testing.T) {
	for _, st := range docsServer().ListTools() {
		a := st.Tool.Annotations
		if a.ReadOnlyHint == nil || !*a.ReadOnlyHint {
			continue
		}
		require.Equal(t, mcp.ToBoolPtr(false), a.DestructiveHint, "%s is read-only but reported destructive", st.Tool.Name)
		require.Equal(t, mcp.ToBoolPtr(true), a.IdempotentHint, "%s is read-only but not reported idempotent", st.Tool.Name)
	}
}
