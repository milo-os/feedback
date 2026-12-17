package mcpserver

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The assistant offers only the tools the agent configuration names, so a
// tool added or renamed here without it there never reaches anyone, and one
// named there that isn't served fails every call.
func TestTheAgentConfigurationOffersExactlyTheToolsServed(t *testing.T) {
	data, err := os.ReadFile("../../config/milo/assistant-capability/service-agent-configuration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Spec struct {
			Tools struct {
				MCPServers []struct {
					Name         string `json:"name"`
					Endpoint     string `json:"endpoint"`
					ToolSelector struct {
						Include []string `json:"include"`
					} `json:"toolSelector"`
					Mutating []string `json:"mutating"`
				} `json:"mcpServers"`
			} `json:"tools"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	const host = "https://feedback-mcp.feedback-system.svc.cluster.local:8080"
	want := map[string]struct {
		endpoint        string
		tools, mutating []string
	}{
		"feedback": {host + MCPPath, FeedbackTools, []string{ToolVote, ToolUnvote, ToolSubmit}},
		"security": {host + SecurityMCPPath, SecurityTools, []string{ToolSecurityReport}},
	}
	if len(cfg.Spec.Tools.MCPServers) != len(want) {
		t.Fatalf("the configuration names %d servers, want %d", len(cfg.Spec.Tools.MCPServers), len(want))
	}
	for _, server := range cfg.Spec.Tools.MCPServers {
		w, ok := want[server.Name]
		if !ok {
			t.Errorf("unexpected server %q", server.Name)
			continue
		}
		if server.Endpoint != w.endpoint {
			t.Errorf("%s: endpoint %s, want %s", server.Name, server.Endpoint, w.endpoint)
		}
		if got := fmt.Sprint(sorted(server.ToolSelector.Include)); got != fmt.Sprint(sorted(w.tools)) {
			t.Errorf("%s: offers %s, serves %v", server.Name, got, sorted(w.tools))
		}
		// Every tool that isn't read-only is declared as changing something.
		if got := fmt.Sprint(sorted(server.Mutating)); got != fmt.Sprint(sorted(w.mutating)) {
			t.Errorf("%s: mutating %s, want %v", server.Name, got, sorted(w.mutating))
		}
	}
}

// The deployment's certificate and the configuration's endpoint must name
// the same host, or the assistant refuses the connection.
func TestTheDeploymentServesTheHostTheConfigurationNames(t *testing.T) {
	data, err := os.ReadFile("../../config/components/patch-tools/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "feedback-mcp.feedback-system.svc.cluster.local") {
		t.Error("the serving certificate doesn't name feedback-mcp.feedback-system.svc.cluster.local")
	}
}
