package config

import (
	"fmt"
	"os"

	"github.com/vitarb/swarm/internal/model"
)

// NodeID is this machine's node id: the configured [node] name, else the
// host name made a valid name. The node and the Lead's client both ask here,
// so a run pinned to where it started (deps = "bind") names the node that
// runs on that machine.
func NodeID(name string) (model.NodeID, error) {
	if name == "" {
		host, err := os.Hostname()
		if err != nil {
			return "", fmt.Errorf("no [node] name is configured and the machine has no host name: %w", err)
		}
		if name = model.NameFrom(host); name == "" {
			name = "node"
		}
	}
	if !model.ValidName(name) {
		return "", fmt.Errorf("%q is not a valid node name (lowercase letters, digits, '.', '_' and '-')", name)
	}
	return model.NodeID(name), nil
}
