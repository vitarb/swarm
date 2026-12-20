package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/server/httpapi"
	"github.com/vitarb/swarm/internal/ui"
)

func runServer(c *cli, args []string) int {
	flags := c.flags("server")
	listen := flags.String("listen", "", "address to listen on (default: [server] listen)")
	noNode := flags.Bool("no-node", false, "serve only; do not run this machine's node")
	if code, ok := c.parse(flags, args); !ok {
		return code
	}
	log := slog.New(slog.NewTextHandler(c.stderr, nil))
	if err := serve(c, log, *listen, *noNode); err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	return exitOK
}

func serve(c *cli, log *slog.Logger, listen string, noNode bool) error {
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return err
	}
	state := config.StateDir(c.env)
	if state == "" {
		return errors.New("no state directory: set HOME, XDG_STATE_HOME or SWARM_STATE_DIR")
	}
	if listen == "" {
		listen = cfg.Server.Listen
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	token, err := ensureToken(cfg.TokenFile())
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// `swarm server stop` ends the server the way SIGTERM does.
	ctx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	objects, err := repo.Open(ctx, filepath.Join(state, "objects.git"))
	if err != nil {
		return err
	}
	engine := server.Config{
		Retention:     time.Duration(cfg.Server.RetentionHours) * time.Hour,
		MaxConcurrent: map[string]int{},
		Models:        configServerModels(cfg),
		Scheduler:     configSchedulerPolicy(cfg),
		ReloadPolicy: func() (server.PolicySnapshot, error) {
			fresh, err := config.Load(config.Options{Env: c.env})
			if err != nil {
				return server.PolicySnapshot{}, err
			}
			return server.PolicySnapshot{
				Models:    configServerModels(fresh),
				Scheduler: configSchedulerPolicy(fresh),
			}, nil
		},
	}
	for h, lim := range cfg.Server.Harness.All() {
		if lim.MaxConcurrent > 0 {
			engine.MaxConcurrent[h] = lim.MaxConcurrent
		}
	}
	srv, err := httpapi.Open(ctx, httpapi.Options{
		Dir: filepath.Join(state, "server"), Objects: objects, Token: token,
		RequireAuth: cfg.Server.RequireAuth,
		Engine:      engine, Version: version, Shutdown: shutdown, Log: log,
	})
	if err != nil {
		return err
	}
	// Reload machine-only [server.models] and [server.scheduler] on SIGHUP.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				res, rerr := srv.ReloadPolicy()
				if rerr != nil {
					log.Error("SIGHUP config reload failed (retaining previous policy)", "err", rerr)
				} else {
					log.Info("SIGHUP config reloaded", "policy_rev", res.PolicyRev, "models", res.ModelsCount, "scheduler_mode", res.Scheduler.Mode)
				}
			}
		}
	}()
	ls, local, err := listenAll(listen)
	if err != nil {
		srv.Close()
		return err
	}
	// The dashboard reads the API like any other client, over loopback.
	dash, err := api.New(local, token)
	if err != nil {
		for _, l := range ls {
			l.Close()
		}
		srv.Close()
		return err
	}
	srv.SetUI(ui.Handler(dash, ui.Options{Version: version}))
	if cfg.Server.Node && !noNode {
		// This machine's node, in-process: it shares the object store and
		// talks to the server over loopback HTTP like any other node.
		nctx, cancel := context.WithCancel(ctx)
		wait := startNode(nctx, log, node.Options{
			Server: local, Token: token, Dir: filepath.Join(state, "node"),
			Objects: objects, Config: cfg.NodeConfig(), Getenv: c.env, Version: version, Log: log,
		})
		defer wait()
		defer cancel()
	}
	log.Info("swarm server listening", "url", "http://"+ls[0].Addr().String(), "local", local, "state", state, "version", version)
	return srv.Serve(ctx, ls...)
}

func configServerModels(cfg *config.Config) map[string]api.ModelProfile {
	if cfg == nil || len(cfg.Server.Models) == 0 {
		return nil
	}
	out := make(map[string]api.ModelProfile, len(cfg.Server.Models))
	for k, v := range cfg.Server.Models {
		out[k] = api.ModelProfile{
			QualityTier: v.QualityTier,
			SpeedTier:   v.SpeedTier,
			Billing:     v.Billing,
			CostTier:    v.CostTier,
			FreshInput:  v.FreshInput,
			CacheRead:   v.CacheRead,
			CacheWrite:  v.CacheWrite,
			Output:      v.Output,
			Source:      v.Source,
			AsOf:        v.AsOf,
		}
	}
	return out
}

func configSchedulerPolicy(cfg *config.Config) api.SchedulerPolicy {
	if cfg == nil {
		return api.SchedulerPolicy{Mode: "shadow", MaxWaitSeconds: 45, ETAMargin: 1.25}
	}
	return api.SchedulerPolicy{
		Mode:           cfg.Server.Scheduler.Mode,
		MaxWaitSeconds: cfg.Server.Scheduler.MaxWaitSeconds,
		ETAMargin:      cfg.Server.Scheduler.ETAMargin,
	}
}

// listenAll listens on addr and, when that is one specific address other
// than loopback, on 127.0.0.1 at the same port too: this machine's own
// clients dial loopback whatever [server] listen says. local is the URL
// those clients, the dashboard and the embedded node use.
func listenAll(addr string) (ls []net.Listener, local string, err error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", err
	}
	at := l.Addr().(*net.TCPAddr)
	port := strconv.Itoa(at.Port)
	switch {
	case at.IP.IsLoopback():
		return []net.Listener{l}, "http://" + l.Addr().String(), nil
	case at.IP.IsUnspecified():
		return []net.Listener{l}, "http://" + net.JoinHostPort("127.0.0.1", port), nil
	}
	lo, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		l.Close()
		return nil, "", fmt.Errorf("listening on 127.0.0.1:%s for this machine's own calls besides %s: %w; "+
			"free that port or pick another one in [server] listen", port, addr, err)
	}
	return []net.Listener{l, lo}, "http://" + lo.Addr().String(), nil
}

// runServerStop stops this machine's server. Agents keep running in their
// units; the next server picks them up again.
func runServerStop(c *cli, args []string) int {
	if code, ok := c.parse(c.flags("server stop"), args); !ok {
		return code
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	stopped, err := client.StopServer(ctx, cfg, c.env)
	switch {
	case err != nil:
		return c.fail(err)
	case !stopped:
		fmt.Fprintln(c.stdout, "no server is running")
	default:
		fmt.Fprintf(c.stdout, "stopped the server at %s; agents keep running, and the next call starts it again\n", cfg.Client.Server)
	}
	return exitOK
}

// ensureToken reads the shared API token, creating the file with a random
// token on first start.
func ensureToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if t := strings.TrimSpace(string(data)); t != "" {
			return t, nil
		}
		return "", fmt.Errorf("token file %s is empty", path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var b [32]byte
	rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return ensureToken(path) // another process made it first
	}
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(token + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return token, err
}
