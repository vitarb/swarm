package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// runUI prints the dashboard's address and opens it in a browser. A local
// server is started first if it is not running, exactly as every Lead verb
// does; a server on another machine gets the token in the address, which the
// server turns into a cookie and drops from the URL.
func runUI(c *cli, args []string) int {
	fs := c.flags("ui")
	noOpen := fs.Bool("no-open", false, "only print the address; do not open a browser")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	if cfg.Client.TokenFile == "" && exists(nodeTokenFile(cfg, c.env)) {
		return c.fail(fmt.Errorf("this machine is enrolled as a worker for %s (using %s) and does not hold the server's operator token; open the dashboard from the server machine or copy its operator token and set [client] token_file",
			cfg.Client.Server, nodeTokenFile(cfg, c.env)))
	}
	if data, err := os.ReadFile(cfg.TokenFile()); err == nil {
		if strings.HasPrefix(strings.TrimSpace(string(data)), "swn_") {
			return c.fail(fmt.Errorf("token file %s holds a scoped worker token, not the server's operator token; open the dashboard from the server machine or copy its operator token", cfg.TokenFile()))
		}
	}
	// Opening a session is what finds the server, starts a local one and
	// explains what to do when a remote one does not answer.
	_, _, done, err := c.lead(&leadFlags{})
	if err != nil {
		return c.fail(err)
	}
	done()
	token := ""
	if !loopbackURL(cfg.Client.Server) || cfg.Server.RequireAuth {
		data, err := os.ReadFile(cfg.TokenFile())
		if err != nil {
			return c.fail(fmt.Errorf("the dashboard needs the server's operator token: %w", err))
		}
		token = strings.TrimSpace(string(data))
		if strings.HasPrefix(token, "swn_") {
			return c.fail(fmt.Errorf("token file %s holds a scoped worker token, not the server's operator token; open the dashboard from the server machine or copy its operator token", cfg.TokenFile()))
		}
	}
	addr := dashboardURL(cfg.Client.Server, token)
	fmt.Fprintln(c.stdout, addr)
	if !*noOpen && (c.env("DISPLAY") != "" || c.env("WAYLAND_DISPLAY") != "") {
		if err := openBrowser(addr); err != nil {
			fmt.Fprintln(c.stderr, "swarm: could not open a browser:", err)
		}
	}
	return exitOK
}

// dashboardURL is the server's root page, with the token when there is one.
func dashboardURL(server, token string) string {
	u := strings.TrimSuffix(server, "/") + "/"
	if token != "" {
		u += "?token=" + url.QueryEscape(token)
	}
	return u
}

func loopbackURL(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "localhost") {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

// openBrowser hands the address to the desktop and does not wait for it.
func openBrowser(addr string) error {
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, addr)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
