package install

import (
	"encoding/json"
	"testing"
)

// Adding our server and taking it away again gives back the input byte for
// byte, whatever else the file holds.
func TestServerRoundTrip(t *testing.T) {
	entry := piEntry{Command: "/b", Args: []string{"mcp"}, Exposure: "direct"}
	docs := []string{
		"{}",
		"{\n  \"theme\": \"dark\"\n}\n",
		"{\"a\":1,\"mcpServers\":{\"x\":{\"command\":\"y\"}}}",
		"{\n\t\"mcpServers\": {\n\t\t\"x\": {\"command\": \"}{\\\"]\"}\n\t},\n\t\"z\": [1, {\"k\": null}]\n}\n",
		"{\n  \"mcpServers\": {\n    \"other\": {\"command\": \"old\"}\n  },\n  \"after\": true\n}",
		"  {\"before\": 1.5e3, \"mcpServers\": {}}  ",
	}
	for _, doc := range docs {
		added, unchanged, err := setServer([]byte(doc), "swarm", entry)
		if err != nil || unchanged {
			t.Fatalf("set(%q) = %v, %v", doc, unchanged, err)
		}
		var parsed struct {
			MCPServers map[string]piEntry `json:"mcpServers"`
		}
		if err := json.Unmarshal(added, &parsed); err != nil {
			t.Fatalf("set(%q) gave invalid JSON %q: %v", doc, added, err)
		}
		if got := parsed.MCPServers["swarm"]; got.Command != "/b" {
			t.Errorf("set(%q) = %q", doc, added)
		}
		if again, unchanged, _ := setServer(added, "swarm", entry); !unchanged || string(again) != string(added) {
			t.Errorf("second set of %q changed it", doc)
		}
		removed, _, err := removeServer(added, "swarm")
		if err != nil {
			t.Fatal(err)
		}
		want := doc
		if doc == "  {\"before\": 1.5e3, \"mcpServers\": {}}  " {
			want = "  {\"before\": 1.5e3}  " // an empty mcpServers goes too
		}
		if string(removed) != want {
			t.Errorf("round trip of %q gave %q", doc, removed)
		}
	}
}

func TestServerReplacesInPlace(t *testing.T) {
	doc := "{\n  \"mcpServers\": {\n    \"swarm\": {\"command\": \"/old\"},\n    \"z\": {}\n  }\n}\n"
	got, _, err := setServer([]byte(doc), "swarm", piEntry{Command: "/new", Args: []string{"mcp"}, Exposure: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"mcpServers\": {\n    \"swarm\": {\n      \"command\": \"/new\",\n      \"args\": [\n        \"mcp\"\n      ],\n" +
		"      \"exposure\": \"direct\"\n    },\n    \"z\": {}\n  }\n}\n"
	if string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestNestedServerRoundTrip(t *testing.T) {
	entry := opencodeEntry{Type: "local", Command: []string{"/b", "mcp"}, Timeout: &opencodeTimeout{Execution: 3600000}}
	keys := []string{"mcp", "servers"}
	docs := []string{
		"{}",
		"{\n  \"model\": \"local/demo-model\"\n}\n",
		"{\n  \"providers\": {\"local\": {}},\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\"type\": \"local\", \"command\": [\"/x\"]}\n    }\n  }\n}\n",
		"{\n  \"mcp\": {\n    \"otherKey\": true\n  }\n}\n",
	}
	for _, doc := range docs {
		added, unchanged, err := setServerAt([]byte(doc), keys, "swarm", entry)
		if err != nil || unchanged {
			t.Fatalf("set(%q) = %v, %v", doc, unchanged, err)
		}
		var parsed struct {
			MCP struct {
				Servers map[string]opencodeEntry `json:"servers"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(added, &parsed); err != nil {
			t.Fatalf("set(%q) gave invalid JSON %q: %v", doc, added, err)
		}
		got := parsed.MCP.Servers["swarm"]
		if got.Type != "local" || len(got.Command) != 2 || got.Command[0] != "/b" || got.Timeout == nil || got.Timeout.Execution != 3600000 {
			t.Errorf("set(%q) = %q", doc, added)
		}
		if again, unchanged, _ := setServerAt(added, keys, "swarm", entry); !unchanged || string(again) != string(added) {
			t.Errorf("second set of %q changed it", doc)
		}
		removed, _, err := removeServerAt(added, keys, "swarm")
		if err != nil {
			t.Fatal(err)
		}
		if string(removed) != doc {
			t.Errorf("round trip of %q gave %q", doc, removed)
		}
	}
}
