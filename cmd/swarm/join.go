package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/install"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

// Adding a machine uses one canonical pull enrollment primitive (short-lived
// join tickets exchanged on POST /v1/join for a scoped per-node token) with
// two ergonomic entrypoints:
//   - `swarm nodes add`: prints a ticket-based pull command for NAT/cloud-init/no-SSH
//   - `swarm nodes add [USER@]HOST`: pushes the matching binary over SSH and pipes
//     a single-use ticket over stdin into `swarm node join --ticket-stdin`.

const joinTicketPrefix = "swj_"

// The process-level pieces of joining, which tests replace.
var (
	// outboundIP is the address this machine's default route leaves from.
	// Connecting a UDP socket picks the route and sends nothing.
	outboundIP = func() (net.IP, error) {
		c, err := net.Dial("udp", "192.0.2.1:9") // TEST-NET-1: never answered, never sent to
		if err != nil {
			return nil, err
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).IP, nil
	}
	// detectVPN returns a private overlay VPN IP (Tailscale or WireGuard) and
	// optional MagicDNS hostname for this machine, or ("", "") if none is active.
	detectVPN = defaultDetectVPN
	// sshExec invokes ssh against target with stdin/stdout/stderr attached.
	// -T disables pseudo-terminal allocation: an ssh config with
	// `RequestTTY force` would otherwise corrupt binary stdin and echo the
	// join ticket back through the tty.
	sshExec = func(ctx context.Context, target, remoteCmd string, stdin io.Reader, stdout, stderr io.Writer) error {
		if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\r\n\x00") {
			return fmt.Errorf("invalid SSH target %q", target)
		}
		cmd := exec.CommandContext(ctx, "ssh", "-T", "--", target, remoteCmd)
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	}
	lingerOff       = runtime.LingerOff
	checkHost       = runtime.CheckHost
	stopLocalServer = client.StopServer
	// previousServerProbe queries an existing server before re-enrollment.
	// Tests guard it against dialing the developer's default local server.
	previousServerProbe = defaultPreviousServerProbe
	// joinWait is how long `node join` waits for the node to report.
	joinWait = 15 * time.Second
)

func runNodesAdd(c *cli, args []string) int {
	fs := c.flags("nodes add")
	listen := fs.String("listen", "", "let other machines reach this server: listen on `ADDR` (your VPN IP, or 0.0.0.0; the port stays)")
	publicURL := fs.String("url", "", "advertised server `URL` (e.g. https://swarm.example.com behind Caddy/Tailscale Serve)")
	ttl := fs.Duration("ttl", 10*time.Minute, "join ticket lifetime (pull mode, e.g. 10m, 1h)")
	uses := fs.Int("uses", 1, "how many machines may enroll with this ticket (pull mode)")
	nodeName := fs.String("name", "", "node id to assign on the remote host (SSH mode)")
	maxTasks := fs.Int("max-tasks", 0, "override [node] max_tasks on the remote host (SSH mode)")
	priority := fs.Int("priority", 0, "override [node] priority on the remote host (SSH mode; higher preferred)")
	replace := fs.Bool("replace", false, "allow replacing an existing node id's credentials")
	pos, set, code, ok := c.parseMixedSet(fs, args, 0, 1)
	if !ok {
		return code
	}
	if *ttl < time.Second {
		return c.fail(errors.New("--ttl must be at least 1s"))
	}
	if *ttl > 24*time.Hour {
		return c.fail(errors.New("--ttl must be at most 24h"))
	}
	if *ttl%time.Second != 0 {
		return c.fail(errors.New("--ttl must be a whole number of seconds"))
	}
	if *uses < 1 {
		return c.fail(errors.New("--uses must be at least 1"))
	}
	if *nodeName != "" && !model.ValidName(*nodeName) {
		return c.fail(fmt.Errorf("--name %q is not a valid node name", *nodeName))
	}
	if *maxTasks < 0 {
		return c.fail(errors.New("--max-tasks must not be negative"))
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	server, guess := cfg.Client.Server, ""
	local := loopbackURL(server)
	if *listen != "" {
		if !local {
			return c.fail(fmt.Errorf("[client] server is %s, on another machine: run `%s nodes add --listen` there", server, config.AppName))
		}
		if cfg, err = c.setListen(cfg, *listen); err != nil {
			return c.fail(err)
		}
	}
	if *publicURL != "" {
		u, err := parseServerURL(*publicURL)
		if err != nil {
			return c.fail(err)
		}
		server = strings.TrimSuffix(u.String(), "/")
	} else if local {
		host, port, _ := net.SplitHostPort(cfg.Server.Listen) // checked by Load
		ip := net.ParseIP(host)
		switch {
		case host == "localhost" || ip != nil && ip.IsLoopback():
			vpnIP, _ := detectVPN()
			if vpnIP != "" {
				fmt.Fprintf(c.stdout, "Other machines cannot reach this server: it listens on %s only. Run `%s nodes add --listen %s`\n"+
					"(your VPN address; there is no TLS), or pass `--url https://...` if behind a reverse proxy.\n",
					cfg.Server.Listen, config.AppName, vpnIP)
			} else {
				fmt.Fprintf(c.stdout, "Other machines cannot reach this server: it listens on %s only. Run `%s nodes add --listen <vpn-or-lan-ip>`\n"+
					"(or `--listen 0.0.0.0` on a private LAN; there is no TLS), or pass `--url https://...` behind a reverse proxy.\n",
					cfg.Server.Listen, config.AppName)
			}
			return exitError
		case host == "" || ip != nil && ip.IsUnspecified():
			if vpnIP, magicDNS := detectVPN(); magicDNS != "" {
				host, guess = magicDNS, magicDNS
			} else if vpnIP != "" {
				host, guess = vpnIP, vpnIP
			} else {
				ip, err := outboundIP()
				if err != nil {
					return c.fail(fmt.Errorf("cannot tell this machine's address (%v): set one in [server] listen in %s", err, config.MachineFile(c.env)))
				}
				host, guess = ip.String(), ip.String()
			}
		}
		server = "http://" + net.JoinHostPort(host, port)
	}

	// Opening a session starts this machine's server if it is not running,
	// and checks a server on another machine.
	ctx, s, done, err := c.lead(&leadFlags{})
	if err != nil {
		return c.fail(err)
	}
	defer done()
	if local && *publicURL == "" {
		probe, err := api.New(server, "", api.WithTimeout(5*time.Second))
		if err == nil {
			_, err = probe.Health(ctx)
		}
		if err != nil {
			return c.fail(fmt.Errorf("the running server is not listening on %s yet: run `%s server stop`; the next call starts it with the new address",
				strings.TrimPrefix(server, "http://"), config.AppName))
		}
	}

	if len(pos) == 1 {
		var prio *int
		if set["priority"] {
			v := *priority
			prio = &v
		}
		return c.pushNodeSSH(ctx, s.API(), pos[0], server, *nodeName, *maxTasks, prio, *replace)
	}

	ticket, err := s.API().CreateJoinTicket(ctx, api.JoinTicketRequest{
		TTLSeconds: int(ttl.Seconds()),
		MaxUses:    *uses,
		Replace:    *replace,
	})
	if err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.stdout, "Run this on the other machine (Linux):\n\n  %s\n\n", joinTicketLine(server, ticket.Ticket))
	remaining := time.Until(ticket.ExpiresAt).Round(time.Second)
	if remaining < time.Second {
		remaining = time.Second
	}
	fmt.Fprintf(c.stdout, "Short-lived join ticket expires in %s (at %s, %s). It never exposes the cluster admin token.\n",
		remaining, ticket.ExpiresAt.Local().Format(time.RFC3339), plural(ticket.MaxUses, "use"))
	if guess != "" {
		fmt.Fprintf(c.stdout, "%s is a guess at this machine's address; if the other machine cannot reach it, pass `--url` or set [server] listen.\n", guess)
	}
	fmt.Fprintln(c.stdout, "It needs systemd, bubblewrap and passt, and the agent CLIs you want it to run, logged in.")
	if local && !exists(install.UnitFile(c.env, c.env("HOME"), config.AppName+".service")) {
		fmt.Fprintf(c.stdout, "`%s install --service` keeps this server running across reboots.\n", config.AppName)
	}
	return exitOK
}

// pushNodeSSH enrolls a remote Linux host in one command over SSH: probes its
// OS/arch, mints a single-use 2-minute join ticket before mutating the remote
// machine, streams the SHA-verified binary to an attempt-specific staging file
// ~/.local/bin/swarm.new.<random hex> (never overwriting an existing
// installation before commit, and never sharing the staging file with a
// concurrent enrollment), verifies version and protocol remotely, and runs
// `<stage> node join --ticket-stdin`, which atomically commits the executable
// only after enrollment succeeds.
func (c *cli) pushNodeSSH(ctx context.Context, cl *api.Client, target, serverURL, name string, maxTasks int, priority *int, replace bool) int {
	var probeOut bytes.Buffer
	if err := sshExec(ctx, target, "uname -s -m", nil, &probeOut, c.stderr); err != nil {
		return c.fail(fmt.Errorf("ssh probe %s: %w", target, err))
	}
	remoteOS, remoteArch, err := parseUname(probeOut.String())
	if err != nil {
		return c.fail(fmt.Errorf("remote host %s: %w", target, err))
	}
	if remoteOS != "linux" {
		return c.fail(fmt.Errorf("remote host %s is %s/%s: swarm nodes require Linux", target, remoteOS, remoteArch))
	}
	h, err := cl.Health(ctx)
	if err != nil {
		return c.fail(fmt.Errorf("querying server health: %w", err))
	}
	ticket, err := cl.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1, Replace: replace})
	if err != nil {
		return c.fail(err)
	}
	binReader, closeBin, err := openBinaryForPlatform(ctx, cl, h, remoteOS, remoteArch)
	if err != nil {
		return c.fail(fmt.Errorf("preparing %s/%s binary for %s: %w", remoteOS, remoteArch, target, err))
	}
	defer closeBin()

	fmt.Fprintf(c.stdout, "pushing %s (%s/%s) to %s...\n", config.AppName, remoteOS, remoteArch, target)
	stage, err := stagedBinPath("~/.local/bin/" + config.AppName)
	if err != nil {
		return c.fail(err)
	}
	pushCmd, joinCmd := sshPushScripts(stage, h.Version, serverURL, name, maxTasks, priority)
	// ssh hands the command line to the remote user's LOGIN shell, which may be
	// fish, tcsh or csh rather than POSIX sh: nested quoting breaks fish, and
	// tcsh history-expands a literal '!' even noninteractively. The scripts are
	// therefore base64-encoded into a fixed /bin/sh bootstrap whose outer form
	// contains only characters every common shell passes through untouched.
	if err := sshExec(ctx, target, sshBootstrap(pushCmd), binReader, io.Discard, c.stderr); err != nil {
		return c.fail(fmt.Errorf("push binary to %s: %w", target, err))
	}
	if err := sshExec(ctx, target, sshBootstrap(joinCmd), strings.NewReader(ticket.Ticket+"\n"), c.stdout, c.stderr); err != nil {
		// The remote script may never have started (transport failure), leaving
		// the staged binary behind. Clean up best-effort, targeting THIS attempt's
		// staging file only: if the join actually committed, the stage was already
		// renamed to swarm, so this rm is a no-op and no other attempt's staged
		// binary or the committed binary is ever deleted.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = sshExec(cleanupCtx, target, "rm -f "+stage, nil, io.Discard, io.Discard)
		return c.fail(fmt.Errorf("remote join on %s: %w", target, err))
	}
	return exitOK
}

// stagedBinPath derives an attempt-specific remote staging path: bin + ".new."
// + 8 random bytes in hex. Concurrent enrollments share one fixed swarm.new
// otherwise: one attempt's failure cleanup (or its next push) can overwrite or
// delete another attempt's staged binary mid-flight.
func stagedBinPath(bin string) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	return bin + ".new." + hex.EncodeToString(rnd[:]), nil
}

// sshPushScripts builds the two remote scripts pushNodeSSH sends over ssh:
// the staging script (binary in on stdin, verified before it is kept) and the
// join script (ticket in on stdin). stage is the attempt-specific staging
// path (~/.local/bin/swarm.new.<hex>), so concurrent enrollments never share a
// staged file. The staged binary is guarded by an EXIT cleanup trap that is
// cleared only once version verification succeeds; the join script's trap
// removes exactly that stage on failure and is a no-op after the commit
// renamed it. Extracted so tests execute the exact emitted command string
// under several login shells.
func sshPushScripts(stage, version, serverURL, name string, maxTasks int, priority *int) (pushCmd, joinCmd string) {
	// Stage ONLY into the attempt-specific file and verify it starts with the
	// expected release version (if released); existing ~/.local/bin/swarm stays
	// untouched until `<stage> node join` reaches its commit point.
	checkCmd := fmt.Sprintf("%s version >/dev/null", stage)
	if isRelease(version) {
		checkCmd = fmt.Sprintf("v=$(%s version) && test \"$v\" = %s", stage, shellQuote("swarm "+version))
	}
	pushCmd = fmt.Sprintf("trap 'rm -f %s' EXIT && mkdir -p ~/.local/bin && cat > %s && chmod 0755 %s && (%s) && trap - EXIT",
		stage, stage, stage, checkCmd)
	joinArgs := fmt.Sprintf("%s node join %s --ticket-stdin", stage, shellQuote(serverURL))
	if name != "" {
		joinArgs += " --name " + shellQuote(name)
	}
	if maxTasks > 0 {
		joinArgs += " --max-tasks " + strconv.Itoa(maxTasks)
	}
	if priority != nil {
		joinArgs += " --priority " + strconv.Itoa(*priority)
	}
	// If node join fails before commit, the EXIT trap removes this attempt's
	// stage (a no-op once the commit renamed it to swarm), so an existing
	// ~/.local/bin/swarm and any other attempt's stage are never touched.
	joinCmd = fmt.Sprintf("trap 'rm -f %s' EXIT && %s && trap - EXIT", stage, joinArgs)
	return pushCmd, joinCmd
}

// sshBootstrap wraps a remote script as a base64 argument of a fixed POSIX
// `sh -c` command. ssh runs the command line through the remote user's LOGIN
// shell before sh sees it, and that shell may be fish (rejects nested quoting
// around URL paths containing apostrophes) or tcsh (history-expands a literal
// '!' even noninteractively). The bootstrap string below contains no single
// quotes, no '!' and no script content, so every common login shell passes it
// through untouched; sh decodes and evals it with stdin (the pushed binary or
// the join ticket) straight through. A decoding failure exits non-zero
// because the exit status of the assignment is base64's.
func sshBootstrap(script string) string {
	return "sh -c 's=$(printf %s " + base64.StdEncoding.EncodeToString([]byte(script)) + " | base64 -d) && eval \"$s\"'"
}

func openBinaryForPlatform(ctx context.Context, cl *api.Client, h *api.Health, goos, goarch string) (io.Reader, func(), error) {
	if goos == goruntime.GOOS && goarch == goruntime.GOARCH &&
		h != nil && h.OS == goos && h.Arch == goarch && h.BinarySHA != "" {
		if exe, err := updateSelf(); err == nil {
			if sha, err := localFileSHA256(exe); err == nil && strings.EqualFold(sha, h.BinarySHA) {
				if f, err := os.Open(exe); err == nil {
					return f, func() { f.Close() }, nil
				}
			}
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	expectedSHA := ""
	if h != nil && h.OS == goos && h.Arch == goarch {
		expectedSHA = h.BinarySHA
	}
	tmp, _, err := fetchBinary(dctx, cl, os.TempDir(), goos, goarch, expectedSHA)
	if err != nil {
		return nil, func() {}, fmt.Errorf("%w (place a %s/%s binary at <state>/server/binaries/%s-%s-%s on the server)",
			err, goos, goarch, config.AppName, goos, goarch)
	}
	f, err := os.Open(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, func() {}, err
	}
	return f, func() { f.Close(); os.Remove(tmp) }, nil
}

func localFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func parseUname(out string) (goos, goarch string, err error) {
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return "", "", fmt.Errorf("unexpected uname output %q", strings.TrimSpace(out))
	}
	switch strings.ToLower(fields[0]) {
	case "linux":
		goos = "linux"
	case "darwin":
		goos = "darwin"
	default:
		goos = strings.ToLower(fields[0])
	}
	switch fields[1] {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	default:
		goarch = fields[1]
	}
	return goos, goarch, nil
}

// defaultDetectVPN looks for an active Tailscale or WireGuard interface on this
// host, preferring Tailscale (with optional MagicDNS hostname) over WireGuard.
func defaultDetectVPN() (ipStr, dnsName string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", ""
	}
	var wgIP, tsIP string
	var cgnatAddrs []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		name := strings.ToLower(iface.Name)
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !addr.Is4() {
				continue
			}
			switch {
			case strings.HasPrefix(name, "tailscale"):
				if tsIP == "" {
					tsIP = addr.String()
				}
			case strings.HasPrefix(name, "wg"):
				if wgIP == "" {
					wgIP = addr.String()
				}
			case tailscalePrefix.Contains(addr):
				cgnatAddrs = append(cgnatAddrs, addr.String())
			}
		}
	}
	if tsIP != "" || len(cgnatAddrs) > 0 {
		tsIPs, dns := tailscaleStatus()
		if tsIP != "" {
			return tsIP, dns
		}
		for _, cand := range cgnatAddrs {
			if slices.Contains(tsIPs, cand) {
				return cand, dns
			}
		}
	}
	return wgIP, ""
}

var tailscalePrefix = netip.MustParsePrefix("100.64.0.0/10")

func tailscaleStatus() (ips []string, dnsName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return nil, ""
	}
	var st struct {
		Self struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if json.Unmarshal(out, &st) != nil {
		return nil, ""
	}
	return st.Self.TailscaleIPs, strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), ".")
}

// setListen sets [server] listen to addr, with the current port unless addr
// names one, and stops this machine's server so that the next call starts
// it on the new address. It returns the configuration as it is now.
func (c *cli) setListen(cfg *config.Config, addr string) (*config.Config, error) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		_, port, _ := net.SplitHostPort(cfg.Server.Listen)
		addr = net.JoinHostPort(strings.Trim(addr, "[]"), port)
	}
	file := config.MachineFile(c.env)
	if err := editMachineFile(c.env, func(b []byte) []byte { return config.SetString(b, "server", "listen", addr) }); err != nil {
		return nil, fmt.Errorf("could not set [server] listen = %q in %s: %w", addr, file, err)
	}
	fmt.Fprintf(c.stdout, "set [server] listen = %q in %s\n", addr, file)
	switch stopped, err := stopLocalServer(context.Background(), cfg, c.env); {
	case err != nil:
		fmt.Fprintf(c.stdout, "could not stop the running server (%v), so it keeps its old address until it restarts\n", err)
	case stopped:
		fmt.Fprintln(c.stdout, "stopped the server; it starts again on the new address")
	}
	return config.Load(config.Options{Env: c.env})
}

// joinTicketLine downloads the platform-matched binary to ~/.local/bin/swarm.new
// using the short-lived join ticket and invokes `swarm.new node join`, which
// atomically commits swarm.new -> swarm only after enrollment succeeds. The
// user pastes this into their own shell, so it sticks to syntax every common
// Linux shell accepts (POSIX sh, bash, fish 3+, and so on): only `&&`, `$(...)`,
// single quotes and tilde-prefixed words, which fish expands the same way.
// It is NOT run through ssh (see pushNodeSSH), so it needs no `sh -c` wrapper.
func joinTicketLine(server, ticket string) string {
	bin := "~/.local/bin/" + config.AppName
	archExpr := "$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
	return fmt.Sprintf("mkdir -p ~/.local/bin && curl -fsS -H %s %s -o %s.new && chmod +x %s.new && %s.new node join %s --ticket %s",
		shellQuote("Authorization: Bearer "+ticket), shellQuote(server+api.RouteBinary.Path+"?os=linux&arch=")+archExpr,
		bin, bin, bin, shellQuote(server), shellQuote(ticket))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func parseServerURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q is not a server address: give it as http://HOST:PORT or https://HOST", raw)
	}
	return u, nil
}

func runNodeJoin(c *cli, args []string) int {
	fs := c.flags("node join")
	noService := fs.Bool("no-service", false, "do not install the systemd user service that keeps the node running")
	ticketFlag := fs.String("ticket", "", "short-lived join ticket from `swarm nodes add` (also read from SWARM_JOIN_TICKET)")
	ticketStdin := fs.Bool("ticket-stdin", false, "read the join ticket from stdin")
	tokenStdin := fs.Bool("token-stdin", false, "read a bearer token directly from stdin")
	tokenFileFlag := fs.String("token-file", "", "read a bearer token directly from `PATH`")
	nodeName := fs.String("name", "", "set [node] name in the machine config before joining")
	maxTasks := fs.Int("max-tasks", 0, "set [node] max_tasks in the machine config before joining")
	priority := fs.Int("priority", 0, "set [node] priority in the machine config before joining (higher preferred)")
	pos, set, code, ok := c.parseMixedSet(fs, args, 1, 2)
	if !ok {
		return code
	}
	if *nodeName != "" && !model.ValidName(*nodeName) {
		return c.fail(fmt.Errorf("--name %q is not a valid node name", *nodeName))
	}
	if *maxTasks < 0 {
		return c.fail(errors.New("--max-tasks must not be negative"))
	}

	server := strings.TrimSuffix(pos[0], "/")
	if _, err := parseServerURL(server); err != nil {
		return c.fail(err)
	}

	ticket, directToken, err := resolveJoinAuth(c, pos, *ticketFlag, *ticketStdin, *tokenStdin, *tokenFileFlag)
	if err != nil {
		return c.fail(err)
	}

	since := time.Now()
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	file := config.MachineFile(c.env)
	isScoped := ticket != "" || strings.HasPrefix(directToken, "swn_")
	tokenFile := cfg.TokenFile()
	if isScoped {
		tokenFile = nodeTokenFile(cfg, c.env)
	}
	if file == "" || tokenFile == "" {
		return c.fail(errors.New("no home directory: set HOME"))
	}
	oldID, _ := config.NodeID(cfg.Node.Name)
	effectiveName := cfg.Node.Name
	if *nodeName != "" {
		effectiveName = *nodeName
	}
	id, err := config.NodeID(effectiveName)
	if err != nil {
		return c.fail(err)
	}

	// Detect staged invocation (`~/.local/bin/swarm.new[.<hex>] node join ...`)
	// so we preflight the target path before ticket redemption and only commit
	// the executable rename once enrollment files are safely written.
	binPath, binErr := installBinary()
	stageTarget, staged := stageTargetOf(binPath)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	say := func(format string, a ...any) { fmt.Fprintf(c.stdout, format+"\n", a...) }

	// Refuse changing destination server or node identity (including from this
	// machine's default embedded node) while local attempt spools exist.
	// Remote drain on the previous server happens only AFTER destination health
	// and preflight checks pass so invalid invocations never drain live work.
	oldData, _ := os.ReadFile(file)
	_, hadServer := config.Unset(oldData, "client", "server")
	hadUnit := exists(install.UnitFile(c.env, c.env("HOME"), install.NodeUnitName()))
	switchingServer := cfg.Client.Server != server
	switchingID := oldID != "" && oldID != id
	if switchingServer || switchingID {
		if err := checkLocalAttempts(config.StateDir(c.env)); err != nil {
			return c.fail(fmt.Errorf("cannot re-enroll node %s: %w. Run `%s drain %s` and `%s node leave` first so active work is not lost",
				id, err, config.AppName, oldID, config.AppName))
		}
	}

	machineEdit := func(b []byte) []byte {
		b = config.SetString(b, "client", "server", server)
		if *nodeName != "" {
			b = config.SetString(b, "node", "name", *nodeName)
		}
		if *maxTasks > 0 {
			b = config.SetInt(b, "node", "max_tasks", *maxTasks)
		}
		if set["priority"] {
			b = config.SetInt(b, "node", "priority", *priority)
		}
		return b
	}

	preflightDestinations := func() error {
		if err := preflightWritablePath(tokenFile, 0o700); err != nil {
			return fmt.Errorf("token destination %s is not writable: %w", tokenFile, err)
		}
		if staged {
			if err := preflightWritablePath(stageTarget, 0o755); err != nil {
				return fmt.Errorf("binary destination %s is not writable: %w", stageTarget, err)
			}
		}
		if err := preflightMachineEdit(c.env, machineEdit); err != nil {
			return fmt.Errorf("could not set the server in %s (%v); add these two lines to it by hand:\n\n  [client]\n  server = %q", file, err, server)
		}
		return nil
	}

	// Verify server reachability & preflight destinations BEFORE draining or
	// stopping any previous worker or consuming a ticket.
	if ticket != "" {
		h, err := checkServerHealth(ctx, server, ticket)
		if err != nil {
			return c.fail(err)
		}
		say("the server at %s answers (version %s)", server, h.Version)
	} else {
		h, err := checkServer(ctx, server, directToken)
		if err != nil {
			return c.fail(err)
		}
		say("the server at %s answers (version %s)", server, h.Version)
	}
	if err := preflightDestinations(); err != nil {
		return c.fail(err)
	}
	if err := preflightHost(ctx, c.stdout); err != nil {
		return c.fail(err)
	}
	if exists(install.UnitFile(c.env, c.env("HOME"), config.AppName+".service")) {
		return c.fail(fmt.Errorf("this machine has a local %s user service installed; run `%s uninstall --service` first so it cannot restart at login and share %s with the joined node",
			config.AppName+".service", config.AppName, filepath.Join(config.StateDir(c.env), "node")))
	}

	// Drain previous registration (if reachable), stop any running local server
	// or previous standalone node BEFORE redeeming a ticket or committing
	// credentials, hold agent.lock to prove no node agent is active, and
	// re-verify zero local attempt spools. Track recovery actions so a failed
	// ticket redemption (e.g. expired ticket or node-id collision) restores the
	// previous worker cleanly and reports any recovery failure explicitly.
	var unlockNode func()
	var restorePrevious func() error
	failWithRestore := func(err error) int {
		if restorePrevious != nil {
			if rerr := restorePrevious(); rerr != nil {
				return c.fail(fmt.Errorf("%w (also failed to restore previous worker: %v)", err, rerr))
			}
		}
		return c.fail(err)
	}
	if switchingServer || switchingID {
		var undrainOld func() error
		if oldID != "" {
			var err error
			undrainOld, err = previousServerProbe(ctx, cfg, c.env, oldID, hadServer)
			if err != nil {
				return c.fail(fmt.Errorf("cannot re-enroll node %s: %w", id, err))
			}
		}
		stoppedUnit := false
		restorePrevious = func() error {
			var errs []error
			if unlockNode != nil {
				unlockNode()
				unlockNode = nil
			}
			if undrainOld != nil {
				if err := undrainOld(); err != nil {
					errs = append(errs, fmt.Errorf("undrain %s: %w", oldID, err))
				}
			}
			if stoppedUnit {
				if out, err := installRun(ctx, install.Cmd{Path: "systemctl", Args: []string{"--user", "start", install.NodeUnitName()}}); err != nil {
					errs = append(errs, fmt.Errorf("restart %s: %v: %s", install.NodeUnitName(), err, strings.TrimSpace(string(out))))
				}
			}
			return errors.Join(errs...)
		}
		if isOwnServer(cfg.Client.Server, cfg.Server.Listen) && cfg.Client.Server != server && !exists(nodeTokenFile(cfg, c.env)) {
			stopped, err := stopLocalServer(ctx, cfg, c.env)
			if err != nil {
				return failWithRestore(fmt.Errorf("could not stop this machine's own server (%w); stop it with `%s server stop` before joining another server", err, config.AppName))
			}
			if stopped {
				say("stopped this machine's own server; it is not used any more")
			}
		}
		if hadUnit {
			if out, err := installRun(ctx, install.Cmd{Path: "systemctl", Args: []string{"--user", "stop", install.NodeUnitName()}}); err != nil {
				return failWithRestore(fmt.Errorf("could not stop existing %s (%v: %s); stop it before re-enrolling", install.NodeUnitName(), err, strings.TrimSpace(string(out))))
			}
			stoppedUnit = true
		}
		unlock, err := lockNodeDir(config.StateDir(c.env))
		if err != nil {
			return failWithRestore(fmt.Errorf("cannot re-enroll node %s while another node agent is running (%w); stop it first so active work is not lost", id, err))
		}
		unlockNode = unlock
		defer func() {
			if unlockNode != nil {
				unlockNode()
			}
		}()
		if err := checkLocalAttempts(config.StateDir(c.env)); err != nil {
			return failWithRestore(fmt.Errorf("cannot re-enroll node %s: %w appeared before switching; finish or clear it before re-enrolling", id, err))
		}
	}

	var token string
	if ticket != "" {
		tcl, err := api.New(server, ticket, api.WithTimeout(15*time.Second))
		if err != nil {
			return failWithRestore(err)
		}
		jresp, err := tcl.Join(ctx, api.JoinRequest{NodeID: id})
		if err != nil {
			if hasAPICode(err, api.CodeUnauthorized) {
				return failWithRestore(fmt.Errorf("the server at %s refused the join ticket (expired or already used): run `%s nodes add` on its machine for a fresh one", server, config.AppName))
			}
			return failWithRestore(err)
		}
		token = jresp.Token
		say("exchanged join ticket for scoped token for node %s", id)
	} else {
		token = directToken
	}

	// If converting THIS machine's own scoped worker credential on the SAME
	// server & node id back to a direct shared token (including when an
	// explicit [client] token_file was used), authenticate with the PREVIOUS
	// scoped credential to verify idle state and call LeaveIdle: the server
	// checks tokenStillValid under nodeLifecycleMu AND atomically retires via
	// ForgetIdle under e.mu, so a stale local swn_ token can never revoke a
	// newer replacement or retire active work.
	nf := nodeTokenFile(cfg, c.env)
	prevWorkerTok, _ := readNodeToken(cfg, c.env)
	// Decide BEFORE writing the new token whether this worker was already using
	// the scoped node-token file: the migration notice below is about WHERE the
	// previous credential lived, not about the token's contents (a shared
	// credential already sitting in node-token is not a legacy migration).
	wasUsingNodeToken := nf != "" && nf != cfg.TokenFile() && exists(nf)
	convertingOwnScoped := !isScoped && strings.HasPrefix(prevWorkerTok, "swn_") && cfg.Client.Server == server && oldID == id
	if convertingOwnScoped {
		prevCl, err := api.New(server, prevWorkerTok, api.WithTimeout(10*time.Second))
		if err != nil {
			return c.fail(err)
		}
		didDrainConv, perr := prepareLeave(ctx, prevCl, id, config.StateDir(c.env))
		if perr != nil {
			if didDrainConv {
				if uerr := prevCl.Drain(ctx, id, api.DrainRequest{Drain: false}); uerr != nil {
					return c.fail(fmt.Errorf("cannot convert node %s to shared token (%v), and restoring drain state also failed (%v)", id, perr, uerr))
				}
			}
			if hasAuthoritativeAPICode(perr, api.CodeUnauthorized) {
				return c.fail(fmt.Errorf("this machine's previous worker token for %s is no longer active on %s (it may have been revoked or replaced); run `%s nodes revoke %s` on the server if you intentionally want to replace it",
					id, server, config.AppName, id))
			}
			return c.fail(fmt.Errorf("cannot convert node %s to shared token while busy: %w", id, perr))
		}
		if lerr := prevCl.LeaveIdle(ctx, id); lerr != nil && !hasAuthoritativeAPICode(lerr, api.CodeNotFound) {
			if didDrainConv {
				if uerr := prevCl.Drain(ctx, id, api.DrainRequest{Drain: false}); uerr != nil {
					return c.fail(fmt.Errorf("releasing previous scoped token for %s on %s failed (%v), and restoring drain state also failed (%v)", id, server, lerr, uerr))
				}
			}
			return c.fail(fmt.Errorf("releasing previous scoped token for %s on %s: %w", id, server, lerr))
		}
	}
	clearStaleNodeTok := !isScoped && nf != "" && nf != tokenFile && exists(nf)
	var staleNodeTok []byte
	if clearStaleNodeTok {
		staleNodeTok, _ = os.ReadFile(nf)
	}

	prevTok, prevErr := os.ReadFile(tokenFile)
	hadPrevTok := prevErr == nil
	restoreDirectToken := func(origErr error) error {
		var rbErrs []error
		if hadPrevTok {
			if rerr := writeFileAtomic(tokenFile, prevTok, 0o600); rerr != nil {
				rbErrs = append(rbErrs, fmt.Errorf("restore %s: %w", tokenFile, rerr))
			}
		} else if rerr := os.Remove(tokenFile); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			rbErrs = append(rbErrs, fmt.Errorf("remove %s: %w", tokenFile, rerr))
		}
		if clearStaleNodeTok {
			if rerr := writeFileAtomic(nf, staleNodeTok, 0o600); rerr != nil {
				rbErrs = append(rbErrs, fmt.Errorf("restore %s: %w", nf, rerr))
			}
		}
		if len(rbErrs) > 0 {
			return fmt.Errorf("%w (rollback also failed: %v)", origErr, errors.Join(rbErrs...))
		}
		return origErr
	}
	if err := writeFileAtomic(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		if ticket == "" {
			return c.fail(restoreDirectToken(err))
		}
		return c.fail(err)
	}
	if clearStaleNodeTok {
		if err := os.Remove(nf); err != nil && !errors.Is(err, os.ErrNotExist) {
			return c.fail(restoreDirectToken(fmt.Errorf("could not remove superseded worker token %s: %w", nf, err)))
		}
	}
	say("wrote the token to %s", tokenFile)
	// Migrating a worker that already belonged to ANOTHER machine's server from
	// the legacy shared token file to the scoped node-token: point out the
	// leftover operator credential once. A first join, a re-joining machine
	// whose own local server is configured, and a worker that ALREADY used the
	// scoped node-token (whatever its contents) all say nothing. The notice is
	// emitted only after the configuration update below succeeds.
	noteLegacy := isScoped && tokenFile != cfg.TokenFile() && hadServer &&
		!isOwnServer(cfg.Client.Server, cfg.Server.Listen) && exists(cfg.TokenFile()) &&
		!wasUsingNodeToken

	if err := editMachineFile(c.env, machineEdit); err != nil {
		// If a join ticket already minted (or --replaced) the server's credential,
		// keep the newly written valid tokenFile instead of discarding it!
		if ticket != "" {
			return c.fail(fmt.Errorf("wrote the new scoped token to %s, but could not update %s (%v); keep %s and add these two lines to %s by hand:\n\n  [client]\n  server = %q",
				tokenFile, file, err, tokenFile, file, server))
		}
		baseErr := fmt.Errorf("could not set the server in %s (%v); add these two lines to it by hand:\n\n  [client]\n  server = %q", file, err, server)
		return c.fail(restoreDirectToken(baseErr))
	}
	say("set [client] server = %q in %s", server, file)
	if noteLegacy {
		say("note: legacy %s is still on disk; remove it if this machine no longer needs operator access", cfg.TokenFile())
	}

	// Commit point for staged executable (`swarm.new` -> `swarm`): token and
	// config are already durable, so swapping the binary now ensures even a
	// post-commit registration timeout leaves a working binary for the service.
	installBin := binPath
	if staged {
		if err := os.Rename(binPath, stageTarget); err != nil {
			return c.fail(fmt.Errorf("installing %s: %w", stageTarget, err))
		}
		if err := syncDir(filepath.Dir(stageTarget)); err != nil {
			return c.fail(fmt.Errorf("syncing %s: %w", filepath.Dir(stageTarget), err))
		}
		installBin = stageTarget
	}

	if *noService {
		say("run `%s node` to start the node", config.AppName)
		return exitOK
	}
	if binErr != nil {
		return c.fail(fmt.Errorf("cannot find this binary: %w", binErr))
	}
	// Release agent.lock right before starting the new systemd node service.
	if unlockNode != nil {
		unlockNode()
		unlockNode = nil
	}
	if !install.NodeService(ctx, c.installOptions(installBin), false) {
		return exitError
	}
	if err := awaitNode(ctx, c, server, token, effectiveName, since); err != nil {
		return c.fail(err)
	}
	if lingerOff(ctx) {
		say("run `loginctl enable-linger` so the node keeps running after you log out")
	}
	return exitOK
}

// preflightHost runs doctor-style host sandbox and prerequisite checks before
// ticket redemption, config writes, or systemd installation so a machine
// missing bwrap, pasta, git >= 2.40, cgroup-v2 delegation, or systemd --user
// fails fast without spending a single-use join ticket.
func preflightHost(ctx context.Context, out io.Writer) error {
	findings := checkHost(ctx)
	var fails []string
	for _, f := range findings {
		switch f.Level {
		case runtime.LevelFail:
			fails = append(fails, fmt.Sprintf("  %s: %s", f.Name, f.Detail))
		case runtime.LevelWarn:
			if f.Name == "linger" {
				// Linger guidance is printed concisely after service installation.
				continue
			}
			fmt.Fprintf(out, "warning: %s: %s\n", f.Name, f.Detail)
		}
	}
	if len(fails) > 0 {
		return fmt.Errorf("this machine failed required host checks (fix these before joining; join ticket was not used):\n%s", strings.Join(fails, "\n"))
	}
	return nil
}

// lockNodeDir acquires the same non-blocking exclusive flock as node.Run so
// re-enrollment can verify no embedded or standalone worker holds the spool.
func lockNodeDir(state string) (func(), error) {
	if state == "" {
		return nil, errors.New("no state directory")
	}
	dir := filepath.Join(state, "node")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "agent.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another node agent is using %s", dir)
	}
	return func() { f.Close() }, nil
}

// defaultPreviousServerProbe verifies that the node's previous server has no
// active attempts on oldID, drains it, and rechecks after drain (mirroring
// prepareLeave) so no assignment races with switching servers or identity.
// It returns an undrain callback if it transitioned oldID into drain.
func defaultPreviousServerProbe(ctx context.Context, cfg *config.Config, env func(string) string, oldID model.NodeID, hadExplicitServer bool) (func() error, error) {
	tok, _ := readNodeToken(cfg, env)
	cl, err := api.New(cfg.Client.Server, tok, api.WithTimeout(3*time.Second))
	if err != nil {
		return nil, nil
	}
	var undrain func() error
	for drained := false; ; drained = true {
		nodes, err := cl.Nodes(ctx)
		if err != nil {
			var offline net.Error
			if !drained && (errors.As(err, &offline) || errors.Is(err, syscall.ECONNREFUSED) ||
				hasAuthoritativeAPICode(err, api.CodeUnauthorized) || hasAuthoritativeAPICode(err, api.CodeNotFound)) {
				return nil, nil
			}
			if undrain != nil {
				if uerr := undrain(); uerr != nil {
					return nil, fmt.Errorf("checking previous server %s: %w (and restoring drain state failed: %v)", cfg.Client.Server, err, uerr)
				}
			}
			if hadExplicitServer || drained {
				return nil, fmt.Errorf("checking previous server %s: %w (run `%s node leave` first)", cfg.Client.Server, err, config.AppName)
			}
			return nil, nil
		}
		i := slices.IndexFunc(nodes, func(n api.NodeView) bool { return n.ID == oldID })
		if i < 0 {
			break
		}
		n := nodes[i]
		if n.Attempts > 0 {
			if undrain != nil {
				if uerr := undrain(); uerr != nil {
					return nil, fmt.Errorf("%s still has %s on %s (and restoring drain state failed: %v)", oldID, plural(n.Attempts, "attempt"), cfg.Client.Server, uerr)
				}
			}
			return nil, fmt.Errorf("%s still has %s on %s; run `%s drain %s` and `%s node leave` first",
				oldID, plural(n.Attempts, "attempt"), cfg.Client.Server, config.AppName, oldID, config.AppName)
		}
		if n.State == api.NodeDraining || n.State == api.NodeOffline {
			break
		}
		if drained {
			return nil, errors.New("the node stopped draining on the previous server")
		}
		if err := cl.Drain(ctx, oldID, api.DrainRequest{Drain: true}); err != nil {
			if hasAuthoritativeAPICode(err, api.CodeNotFound) {
				break
			}
			return nil, fmt.Errorf("draining %s on %s before re-enrollment: %w", oldID, cfg.Client.Server, err)
		}
		undrain = func() error {
			return cl.Drain(ctx, oldID, api.DrainRequest{Drain: false})
		}
	}
	if err := checkLocalAttempts(config.StateDir(env)); err != nil {
		if undrain != nil {
			if uerr := undrain(); uerr != nil {
				return nil, fmt.Errorf("%w (and restoring drain state failed: %v)", err, uerr)
			}
		}
		return nil, err
	}
	return undrain, nil
}

func resolveJoinAuth(c *cli, pos []string, ticketFlag string, ticketStdin, tokenStdin bool, tokenFile string) (ticket, token string, err error) {
	sources := 0
	if len(pos) == 2 {
		sources++
	}
	if ticketFlag != "" {
		sources++
	}
	if ticketStdin {
		sources++
	}
	if tokenStdin {
		sources++
	}
	if tokenFile != "" {
		sources++
	}
	if sources > 1 {
		return "", "", errors.New("specify only one of TOKEN, --ticket, --ticket-stdin, --token-stdin, or --token-file")
	}
	switch {
	case ticketFlag != "":
		return strings.TrimSpace(ticketFlag), "", nil
	case ticketStdin:
		b, err := io.ReadAll(io.LimitReader(c.in(), 4096))
		if err != nil {
			return "", "", err
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", "", errors.New("no join ticket on stdin")
		}
		return v, "", nil
	case tokenStdin:
		b, err := io.ReadAll(io.LimitReader(c.in(), 4096))
		if err != nil {
			return "", "", err
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", "", errors.New("no token on stdin")
		}
		return "", v, nil
	case tokenFile != "":
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", "", err
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", "", fmt.Errorf("token file %s is empty", tokenFile)
		}
		return "", v, nil
	case len(pos) == 2:
		v := strings.TrimSpace(pos[1])
		if strings.HasPrefix(v, joinTicketPrefix) {
			return v, "", nil
		}
		return "", v, nil
	default:
		if envTicket := strings.TrimSpace(c.env("SWARM_JOIN_TICKET")); envTicket != "" {
			return envTicket, "", nil
		}
		return "", "", fmt.Errorf("missing credentials: pass --ticket, --ticket-stdin, TOKEN, or set SWARM_JOIN_TICKET (run `%s nodes add` on the server)", config.AppName)
	}
}

func (c *cli) installOptions(bin string) install.Options {
	return install.Options{Getenv: c.env, Home: c.env("HOME"), LookPath: install.PathLookup(c.env),
		Run: installRun, Binary: bin, Out: c.stdout}
}

func checkServerHealth(ctx context.Context, server, auth string) (*api.Health, error) {
	if _, err := parseServerURL(server); err != nil {
		return nil, err
	}
	cl, err := api.New(server, auth, api.WithTimeout(10*time.Second))
	if err != nil {
		return nil, err
	}
	h, err := cl.Health(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the server at %s (%v): check the address, and that the server listens on it "+
			"(`%s nodes add` on its machine says how)", server, err, config.AppName)
	}
	if h.Protocol != api.ProtocolVersion || (isRelease(h.Version) && isRelease(version) && h.Version != version) {
		return nil, fmt.Errorf("the server at %s is version %s (protocol %d) and this binary is version %s (protocol %d); "+
			"they must match. Fetch the server's binary (`%s nodes add` on its machine prints how) and retry",
			server, h.Version, h.Protocol, version, api.ProtocolVersion, config.AppName)
	}
	return h, nil
}

// checkServer makes sure the server answers, speaks this build's protocol
// and takes the token.
func checkServer(ctx context.Context, server, token string) (*api.Health, error) {
	h, err := checkServerHealth(ctx, server, token)
	if err != nil {
		return nil, err
	}
	cl, err := api.New(server, token, api.WithTimeout(10*time.Second))
	if err != nil {
		return nil, err
	}
	if _, err := cl.Nodes(ctx); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeUnauthorized {
			return nil, fmt.Errorf("the server at %s refused the token: run `%s nodes add` on its machine and use the line it prints", server, config.AppName)
		}
		return nil, err
	}
	return h, nil
}

// isRelease tells a released build from a development one: development
// builds all say "dev" and are told apart by protocol only.
func isRelease(v string) bool { return v != "" && v != "dev" }

// awaitNode confirms registration. The service keeps trying after a timeout.
func awaitNode(ctx context.Context, c *cli, server, token, name string, since time.Time) error {
	id, err := config.NodeID(name)
	cl, cerr := api.New(server, token, api.WithTimeout(10*time.Second))
	if err != nil || cerr != nil {
		return errors.Join(err, cerr)
	}
	ctx, cancel := context.WithTimeout(ctx, joinWait)
	defer cancel()
	for {
		nodes, _ := cl.Nodes(ctx)
		for _, n := range nodes {
			// The epoch is the time the node agent started, on this machine's clock.
			if n.ID == id && n.State != api.NodeOffline && n.Info.Epoch >= uint64(since.Unix()) {
				for _, l := range nodeReport(n) {
					fmt.Fprintln(c.stdout, l)
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node %s has not reported to the server yet. The service keeps trying. "+
				"Check `%s nodes` and `journalctl --user -u %s`", id, config.AppName, install.NodeUnitName())
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// nodeReport is the outcome of joining: the node's state, what it can run,
// and what to do about the rest.
func nodeReport(n api.NodeView) []string {
	var usable, fixes []string
	for _, h := range slices.Sorted(maps.Keys(n.Info.Harnesses)) {
		switch st := n.Info.Harnesses[h]; {
		case st.Ready:
			usable = append(usable, h)
		case st.Installed:
			fixes = append(fixes, "  "+h+": "+st.Detail)
		}
	}
	line := fmt.Sprintf("node %s is %s", n.ID, n.State)
	switch {
	case len(n.Info.Problems) > 0:
		line = fmt.Sprintf("node %s registered but cannot run work until the host problems below are fixed", n.ID)
	case n.State == api.NodeDraining:
		line += " and will take no new work"
	case len(usable) > 0:
		line += "; agents can run here with " + strings.Join(usable, ", ")
	default:
		// The node probes its harnesses again every five minutes (node.reprobe).
		line += "; no agent CLI is usable here yet: install and log in to claude, codex, agy or pi, " +
			"and the node picks it up within five minutes"
	}
	out := append([]string{line}, fixes...)
	for _, p := range n.Info.Problems {
		out = append(out, "  problem: "+p)
	}
	return out
}

func runNodeLeave(c *cli, args []string) int {
	flags := c.flags("node leave")
	force := flags.Bool("force", false, "leave even if attempts or their results may be lost")
	if code, ok := c.parse(flags, args); !ok {
		return code
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	say := func(format string, a ...any) { fmt.Fprintf(c.stdout, format+"\n", a...) }

	unit := install.UnitFile(c.env, c.env("HOME"), install.NodeUnitName())
	hadUnit := exists(unit)
	bin, err := installBinary()
	if err != nil {
		return c.fail(fmt.Errorf("cannot find this binary: %w", err))
	}
	file := config.MachineFile(c.env)
	data, _ := os.ReadFile(file)
	_, joined := config.Unset(data, "client", "server")
	id, err := config.NodeID(cfg.Node.Name)
	if err != nil {
		return c.fail(err)
	}
	var cl *api.Client
	if joined {
		token, _ := readNodeToken(cfg, c.env) // a server on this machine needs none
		cl, err = api.New(cfg.Client.Server, token, api.WithTimeout(10*time.Second))
		if err != nil {
			return c.fail(err)
		}
	}
	didDrain := false
	if !*force && (joined || hadUnit) {
		var err error
		didDrain, err = prepareLeave(ctx, cl, id, config.StateDir(c.env))
		if err != nil {
			return c.fail(fmt.Errorf("cannot leave node %s: %w. Run `%s drain %s`, wait for attempts and uploads to finish, "+
				"then retry. `%s node leave --force` may lose results", id, err, config.AppName, id, config.AppName))
		}
	}
	if !install.NodeService(ctx, c.installOptions(bin), true) {
		if joined && !*force {
			say("if the node is draining, `%s drain %s --off` lets it take work again", config.AppName, id)
		}
		return exitError
	}
	if !hadUnit {
		say("stop any `%s node` you started by hand", config.AppName)
	}

	if cl == nil {
		say("%s sets no [client] server: this machine was not joined to another server", file)
		return exitOK
	}
	// Tell the server to forget this node and revoke its scoped token. Offline
	// detachment succeeds when the server is unreachable; an explicit server or
	// proxy HTTP error aborts unless --force is passed so an intermediary 401/404
	// or server persistence failure is never mistaken for successful revocation.
	var leaveErr error
	if *force {
		leaveErr = cl.Leave(ctx, id)
	} else {
		leaveErr = cl.LeaveIdle(ctx, id)
	}
	if leaveErr != nil && !hasAuthoritativeAPICode(leaveErr, api.CodeNotFound) && !hasAuthoritativeAPICode(leaveErr, api.CodeUnauthorized) {
		var ae *api.Error
		if errors.As(leaveErr, &ae) && !*force {
			if didDrain {
				// Restore the drain flag we just set (e.g. if a stale shared-token
				// caller ran leave against a scoped replacement node).
				if uerr := cl.Drain(ctx, id, api.DrainRequest{Drain: false}); uerr != nil {
					return c.fail(fmt.Errorf("the server at %s failed to revoke node %s (%v), and restoring its drain state also failed (%v); run `%s drain %s --off` on the server",
						cfg.Client.Server, id, leaveErr, uerr, config.AppName, id))
				}
			}
			return c.fail(fmt.Errorf("the server at %s failed to revoke node %s (%v); retry `%s node leave`, revoke it on the server with `%s nodes revoke %s`, or pass `--force` to detach locally",
				cfg.Client.Server, id, leaveErr, config.AppName, config.AppName, id))
		}
		say("could not tell the server at %s (%v); it lists this node as offline until it forgets it", cfg.Client.Server, leaveErr)
	} else {
		say("the server at %s no longer lists this node", cfg.Client.Server)
	}
	err = editMachineFile(c.env, func(b []byte) []byte {
		b, _ = config.Unset(b, "client", "server")
		return b
	})
	if err != nil {
		return c.fail(fmt.Errorf("could not remove the server from %s (%v); delete the `server = ` line of its [client] table by hand", file, err))
	}
	say("removed [client] server from %s; this machine uses its own server again", file)
	// Remove the worker's scoped token file when present; fall back to
	// removing cfg.TokenFile() only for legacy shared-token joins against
	// another machine's server.
	nf := nodeTokenFile(cfg, c.env)
	removedNodeTok := false
	if nf != "" && nf != cfg.TokenFile() && exists(nf) {
		if err := os.Remove(nf); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return c.fail(err)
		}
		say("removed the token %s", nf)
		removedNodeTok = true
	}
	if !removedNodeTok && !isOwnServer(cfg.Client.Server, cfg.Server.Listen) {
		path := cfg.TokenFile()
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return c.fail(err)
		}
		say("removed the token %s", path)
	}
	return exitOK
}

// isOwnServer reports whether clientURL addresses this machine's own server
// (listening on listenAddr, which always also accepts loopback on the same
// port). Host matching is case-insensitive: an old client URL of
// http://LOCALHOST:PORT is the same local server as a listener on
// 127.0.0.1:PORT.
func isOwnServer(clientURL, listenAddr string) bool {
	u, err := url.Parse(clientURL)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Host == listenAddr {
		return true
	}
	cHost, cPort, err1 := net.SplitHostPort(u.Host)
	lHost, lPort, err2 := net.SplitHostPort(listenAddr)
	if err1 != nil || err2 != nil || cPort != lPort {
		return false
	}
	return strings.EqualFold(cHost, lHost) || loopbackURL(clientURL)
}

// A finished attempt keeps its directory until the server acknowledges
// the result. Even an offline node must be able to resume that upload.
func checkLocalAttempts(state string) error {
	if state == "" {
		return errors.New("no state directory to check")
	}
	entries, err := os.ReadDir(filepath.Join(state, "node", "attempts"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			return fmt.Errorf("local attempt %s is still present", e.Name())
		}
	}
	return nil
}

// prepareLeave checks both sides. A placement may not have reached this
// machine yet, and a new local attempt may appear during a network timeout.
// It reports whether it transitioned the node into draining.
func prepareLeave(ctx context.Context, cl *api.Client, id model.NodeID, state string) (bool, error) {
	if err := checkLocalAttempts(state); err != nil || cl == nil {
		return false, err
	}
	didDrain := false
	for drained := false; ; drained = true {
		nodes, err := cl.Nodes(ctx)
		if err != nil {
			// A locally idle node can leave an unreachable server.
			var offline net.Error
			if !drained && ctx.Err() == nil && errors.As(err, &offline) {
				break
			}
			return didDrain, err
		}
		i := slices.IndexFunc(nodes, func(n api.NodeView) bool { return n.ID == id })
		if i < 0 {
			break
		}
		n := nodes[i]
		if n.Attempts > 0 {
			return didDrain, fmt.Errorf("the server still has %s on this node", plural(n.Attempts, "attempt"))
		}
		if n.State == api.NodeDraining || n.State == api.NodeOffline {
			break
		}
		if drained {
			return didDrain, errors.New("the node stopped draining")
		}
		// Stop new placements, then check for one that raced with the drain.
		if err := cl.Drain(ctx, id, api.DrainRequest{Drain: true}); err != nil {
			return didDrain, err
		}
		didDrain = true
	}
	return didDrain, checkLocalAttempts(state)
}

func hasAPICode(err error, code string) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Code == code
}

func hasAuthoritativeAPICode(err error, code string) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Authoritative && ae.Code == code
}

// stageTargetOf resolves a staged invocation's final destination: pull-mode
// join stages into <path>.new (see joinTicketLine) and SSH push stages into
// <path>.new.<random hex> (see stagedBinPath), so both forms resolve cleanly
// to <path>. It returns the destination and whether binPath is a staged file
// at all; only a hex attempt suffix counts as one, so an installed binary
// whose path merely mentions ".new" is never mistaken for a staging file.
func stageTargetOf(p string) (string, bool) {
	if base, ok := strings.CutSuffix(p, ".new"); ok && base != "" {
		return base, true
	}
	const marker = ".new."
	if i := strings.LastIndex(p, marker); i > 0 {
		suffix := p[i+len(marker):]
		if len(suffix) == 16 && isHexDigits(suffix) {
			return p[:i], true
		}
	}
	return p, false
}

func isHexDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// resolveTarget follows an existing symlink so atomic renames replace the
// symlink's target rather than clobbering the symlink itself.
func resolveTarget(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	// Broken symlink: resolve one link relative to its parent directory.
	link, rerr := os.Readlink(path)
	if rerr != nil {
		return "", rerr
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(filepath.Dir(path), link)
	}
	return filepath.Clean(link), nil
}

func syncDir(dir string) error {
	df, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer df.Close()
	if err := df.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// preflightWritablePath verifies path is not a directory and its resolved
// destination directory accepts atomic temp-file creation.
func preflightWritablePath(path string, dirPerm os.FileMode) error {
	target, err := resolveTarget(path)
	if err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return fmt.Errorf("%s is a directory", target)
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".swarm-preflight-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	f.Close()
	os.Remove(tmp)
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	target, err := resolveTarget(path)
	if err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return fmt.Errorf("%s is a directory", target)
	}
	dir := filepath.Dir(target)
	dirPerm := os.FileMode(0o755)
	if perm&0o077 == 0 {
		dirPerm = 0o700
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".swarm-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return cleanup(err)
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

// preflightMachineEdit validates edit against a temporary copy in the machine
// file's actual destination directory without mutating the real file or
// consuming credentials.
func preflightMachineEdit(env func(string) string, edit func([]byte) []byte) error {
	path := config.MachineFile(env)
	target, err := resolveTarget(path)
	if err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return fmt.Errorf("%s is a directory", target)
	}
	old, err := os.ReadFile(target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".swarm-cfg-check-*.toml")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(edit(old)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	checkEnv := func(k string) string {
		if k == "SWARM_CONFIG" {
			return tmp
		}
		return env(k)
	}
	_, err = config.Load(config.Options{Env: checkEnv})
	return err
}

// editMachineFile changes the machine file with edit (preserving existing
// permissions and symlink targets) and makes sure the result still loads; if
// it does not, the old bytes are put back.
func editMachineFile(env func(string) string, edit func([]byte) []byte) error {
	path := config.MachineFile(env)
	target, err := resolveTarget(path)
	if err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if info, serr := os.Stat(target); serr == nil {
		if info.IsDir() {
			return fmt.Errorf("%s is a directory", target)
		}
		perm = info.Mode().Perm()
	}
	old, err := os.ReadFile(target)
	existed := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rollback := func(origErr error) error {
		if existed {
			if rerr := writeFileAtomic(target, old, perm); rerr != nil {
				return fmt.Errorf("%w (rollback failed: %v)", origErr, rerr)
			}
		} else if rerr := os.Remove(target); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return fmt.Errorf("%w (rollback failed: %v)", origErr, rerr)
		}
		return origErr
	}
	if err := writeFileAtomic(target, edit(old), perm); err != nil {
		return rollback(err)
	}
	if _, err := config.Load(config.Options{Env: env}); err != nil {
		return rollback(err)
	}
	return nil
}
