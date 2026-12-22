package supervisor

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/node/spool"
)

const interruptPollEvery = 100 * time.Millisecond

// watchInterrupts polls dir.Interrupt() while an agent command runs and sends
// SIGINT to active child tool subprocesses without signalling the harness
// process itself.
func (r *run) watchInterrupts(rootPID int, done <-chan struct{}) {
	var lastSeq uint64
	// Ignore any stale interrupt file that predates this command launch.
	var initSig spool.InterruptSignal
	if spool.ReadJSON(r.dir.Interrupt(), &initSig) == nil {
		lastSeq = initSig.Seq
	}
	t := time.NewTicker(interruptPollEvery)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			var sig spool.InterruptSignal
			if spool.ReadJSON(r.dir.Interrupt(), &sig) != nil || sig.Seq <= lastSeq {
				continue
			}
			lastSeq = sig.Seq
			interruptChildTools(rootPID)
		}
	}
}

type procNode struct {
	pid      int
	ppid     int
	name     string
	children []int
}

// interruptChildTools delivers SIGINT to all descendant processes strictly
// below the harness root process (unwrapping transparent sandbox layers such
// as pasta and bwrap). Processes are signalled deepest-first so leaf commands
// see SIGINT before their wrapper shells.
func interruptChildTools(rootPID int) int {
	if rootPID <= 0 {
		return 0
	}
	procs := scanProcTree()
	if len(procs) == 0 {
		return 0
	}
	harnessRoots := unwrapSandboxWrappers(procs, rootPID)
	var targets []int
	for _, hr := range harnessRoots {
		collectDescendantsPostOrder(procs, hr, &targets)
	}
	sent := 0
	for _, pid := range targets {
		if err := syscall.Kill(pid, syscall.SIGINT); err == nil {
			sent++
		}
	}
	return sent
}

func scanProcTree() map[int]*procNode {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	procs := make(map[int]*procNode, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		name, ppid, ok := readProcStatus(filepath.Join("/proc", e.Name(), "status"))
		if !ok {
			continue
		}
		procs[pid] = &procNode{pid: pid, ppid: ppid, name: name}
	}
	for _, p := range procs {
		if parent, ok := procs[p.ppid]; ok && p.ppid != p.pid {
			parent.children = append(parent.children, p.pid)
		}
	}
	return procs
}

func readProcStatus(path string) (name string, ppid int, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var hasName, hasPPid bool
	for sc.Scan() {
		line := sc.Text()
		if v, found := strings.CutPrefix(line, "Name:"); found {
			name = strings.TrimSpace(v)
			hasName = true
		} else if v, found := strings.CutPrefix(line, "PPid:"); found {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				ppid = n
				hasPPid = true
			}
		}
		if hasName && hasPPid {
			return name, ppid, true
		}
	}
	return "", 0, false
}

func isSandboxWrapper(name string) bool {
	return name == "pasta" || name == "bwrap"
}

func unwrapSandboxWrappers(procs map[int]*procNode, rootPID int) []int {
	p, ok := procs[rootPID]
	if !ok {
		return nil
	}
	if !isSandboxWrapper(p.name) {
		return []int{rootPID}
	}
	var out []int
	for _, child := range p.children {
		out = append(out, unwrapSandboxWrappers(procs, child)...)
	}
	return out
}

func collectDescendantsPostOrder(procs map[int]*procNode, pid int, out *[]int) {
	p, ok := procs[pid]
	if !ok {
		return
	}
	for _, child := range p.children {
		collectDescendantsPostOrder(procs, child, out)
		*out = append(*out, child)
	}
}
