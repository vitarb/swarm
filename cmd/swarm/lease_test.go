package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
)

func TestCLILeaseLifecycleAndPreRunBind(t *testing.T) {
	e := newLeadEnv(t)
	write(t, filepath.Join(e.repo, "swarm.toml"), `[workspace]
deps = "none"
[defaults]
memory_mib = 256
`)

	// Wait briefly for the embedded test server + node to finish initial registration.
	var nodeID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var st client.StatusResult
		if err := json.Unmarshal([]byte(e.must("status", "--json")), &st); err != nil {
			t.Fatalf("status json: %v", err)
		}
		if len(st.Fleet) > 0 && st.Fleet[0].State == "ready" {
			nodeID = st.Fleet[0].ID
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if nodeID == "" {
		t.Fatalf("expected at least 1 ready fleet node")
	}

	// Acquire an exclusive-node lease on the idle node, list it, renew it, release it.
	var ex api.Lease
	if err := json.Unmarshal([]byte(e.must("lease", "acquire", "--node", nodeID, "--exclusive-node", "--ttl", "120s", "--holder", "test-cli", "--json")), &ex); err != nil {
		t.Fatalf("acquire exclusive lease: %v", err)
	}
	if !ex.ExclusiveNode || string(ex.Node) != nodeID {
		t.Fatalf("unexpected exclusive lease: %+v", ex)
	}
	var listed []api.Lease
	if err := json.Unmarshal([]byte(e.must("lease", "list", "--json")), &listed); err != nil || len(listed) != 1 || listed[0].ID != ex.ID {
		t.Fatalf("lease list = %+v (%v)", listed, err)
	}
	// Status JSON also exposes active leases.
	var st2 client.StatusResult
	if err := json.Unmarshal([]byte(e.must("status", "--json")), &st2); err != nil || len(st2.Leases) != 1 {
		t.Fatalf("status leases = %+v (%v)", st2.Leases, err)
	}
	e.must("lease", "renew", ex.ID, "--ttl", "180s", "--json")
	e.must("lease", "release", ex.ID)

	var empty []api.Lease
	if err := json.Unmarshal([]byte(e.must("lease", "list", "--json")), &empty); err != nil || len(empty) != 0 {
		t.Fatalf("expected 0 leases after release, got %+v (%v)", empty, err)
	}
}
