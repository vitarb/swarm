// Package runtime launches attempts: a transient systemd user unit under
// resource caps, a bubblewrap + pasta sandbox inside it, host prerequisite
// checks, cgroup sampling and exit classification. A fake runtime runs the
// same contract as plain child processes for tests.
//
// The sandbox is resource isolation and tidiness (caps, a private workspace,
// a private network namespace so parallel workers never collide on ports),
// not a security boundary. Where reliability on real distros and hardening
// pull apart, reliability wins.
package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// Unit is one attempt's transient service.
type Unit struct {
	Name      string          // e.g. swarm-<tag>-<attempt>.service
	Argv      []string        // main process
	StopPost  []string        // ExecStopPost command; runs exactly once after the main process and its tree are gone
	Env       []string        // KEY=VALUE, visible to Argv and StopPost
	Resources model.Resources // CPUQuota, MemoryMax (+MemorySwapMax=0), TasksMax, RuntimeMaxSec
}

// Runtime starts, stops and lists units.
type Runtime interface {
	// Launch returns once the main process has been exec'd.
	Launch(ctx context.Context, u Unit) error
	// Stop terminates the unit's whole process tree and returns after
	// StopPost has finished. Stopping a unit that is not running is not an error.
	Stop(ctx context.Context, name string) error
	// Active lists the units with this name prefix that are still alive,
	// including ones whose StopPost is running. It fails rather than report
	// nothing when it cannot tell.
	Active(ctx context.Context, prefix string) ([]string, error)
}

const unitSuffix = ".service"

// UnitPrefix is what every unit name of a node with this tag starts with.
func UnitPrefix(tag string) string { return "swarm-" + tag + "-" }

// UnitName is the unit of one attempt on a node with this tag.
func UnitName(tag, attempt string) string { return UnitPrefix(tag) + attempt + unitSuffix }

// checkUnit rejects what systemd would reject anyway, with a clearer message.
func checkUnit(u Unit) error {
	name, ok := strings.CutSuffix(u.Name, unitSuffix)
	if !ok || name == "" {
		return fmt.Errorf("unit name %q must end in %s", u.Name, unitSuffix)
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(":-_.", c)) {
			return fmt.Errorf("unit name %q contains %q", u.Name, c)
		}
	}
	if len(u.Argv) == 0 {
		return fmt.Errorf("unit %s: empty command", u.Name)
	}
	for _, kv := range u.Env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
			return fmt.Errorf("unit %s: environment entry %q is not KEY=VALUE", u.Name, kv)
		}
	}
	return nil
}
