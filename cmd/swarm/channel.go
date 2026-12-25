package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/store"
)

type channelPost struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
	Text string `json:"text"`
}

type channelDelivery struct {
	channelPost
	ID     string `json:"id"`
	Window int    `json:"window"`
}

type channelBatch struct {
	Window *int          `json:"window"`
	Posts  []channelPost `json:"posts"`
}

type channelResult struct {
	Run      model.RunID       `json:"run"`
	Window   int               `json:"window"`
	Messages []channelDelivery `json:"messages"`
	Board    []channelDelivery `json:"board"`
}

// A trusted external coordinator supplies a complete batch after its cutoff.
// The server authorizes and addresses each post. Only committed events enter
// the projection, with the coordinator's clock attached to each publication.
type channel struct {
	engine  *server.Engine
	run     model.RunID
	callers map[string]server.Caller
	view    model.Run
	active  map[string]string
	windows map[string]int
	last    *int
}

func newChannel(ctx context.Context, members []string) (*channel, error) {
	c := &channel{callers: map[string]server.Caller{}, active: map[string]string{}, windows: map[string]int{}}
	for _, id := range members {
		if !model.ValidName(id) || c.callers[id].Member != "" {
			return nil, fmt.Errorf("channel requires distinct member names, got %q", id)
		}
		c.callers[id] = server.Caller{Member: id, ClientID: "channel-" + id}
	}
	cfg, err := config.Load(config.Options{})
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "swarm-channel-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	st, err := repo.Open(ctx, filepath.Join(dir, "empty.git"))
	if err != nil {
		return nil, err
	}
	snap, err := st.EmptySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	c.engine, err = server.New(store.NewMemory(), server.Config{}, time.Now)
	if err != nil {
		return nil, err
	}
	c.run, err = c.engine.CreateRun(api.CreateRunRequest{Spec: cfg.ScratchSpec(), Base: model.Base{Tree: snap.Tree, Commit: snap.Commit}})
	if err != nil {
		c.engine.Shutdown()
		return nil, err
	}
	for i, id := range members {
		_, err = c.engine.JoinMember(c.run, server.Caller{}, api.JoinMemberRequest{
			ID: id, ClientID: c.callers[id].ClientID, Primary: i == 0,
		})
		if err != nil {
			c.engine.Shutdown()
			return nil, err
		}
	}
	return c, nil
}

func (c *channel) post(index int, p channelPost) error {
	actor, ok := c.callers[p.From]
	if !ok || strings.TrimSpace(p.Text) == "" {
		return fmt.Errorf("channel expects a known sender and non-empty text")
	}
	req := api.MessageRequest{To: model.AddrBoard, Kind: model.MsgFinding, Body: p.Text}
	if p.To != "" {
		if _, ok := c.callers[p.To]; !ok {
			return fmt.Errorf("unknown channel recipient %q", p.To)
		}
		req.To, req.Kind = model.ActorMember(p.To), model.MsgNote
	} else {
		req.Supersedes = c.active[p.From]
		if p.Text == "-" {
			if req.Supersedes == "" {
				return nil
			}
			req.Kind, req.Body = model.MsgRetraction, ""
		} else if req.Supersedes == "" {
			// New chains need distinct scope after retraction, otherwise
			// board deduplication could resurrect an old receipt.
			req.Track = fmt.Sprintf("note-%d-%d", c.view.Seq, index)
		}
	}
	res, err := c.engine.Post(c.run, actor, req)
	if err != nil {
		return err
	}
	if req.Kind == model.MsgRetraction {
		delete(c.active, p.From)
	} else if req.To == model.AddrBoard {
		c.active[p.From] = res.ID
	}
	return nil
}

func (c *channel) commit(ctx context.Context, b channelBatch) (channelResult, error) {
	result := channelResult{Run: c.run, Messages: []channelDelivery{}, Board: []channelDelivery{}}
	if b.Window == nil || c.last != nil && *b.Window <= *c.last {
		return result, fmt.Errorf("expected a strictly increasing integer window")
	}
	window := *b.Window
	c.last = &window
	result.Window = window
	for i, p := range b.Posts {
		if err := c.post(i, p); err != nil {
			return result, err
		}
	}
	recent, err := c.engine.Events(ctx, c.run, c.view.Seq, 0)
	if err != nil {
		return result, err
	}
	for _, ev := range recent.Events {
		if err := c.view.Apply(ev); err != nil {
			return result, err
		}
		m, ok := ev.Body.(*model.MessagePosted)
		if !ok {
			continue
		}
		if m.To == model.AddrBoard {
			delete(c.windows, m.Supersedes)
			if m.Kind != model.MsgRetraction {
				c.windows[m.ID] = result.Window
			}
			continue
		}
		from, _ := model.MemberFromAddr(m.From)
		for _, addr := range m.Recipients {
			to, _ := model.MemberFromAddr(addr)
			result.Messages = append(result.Messages, channelDelivery{channelPost{from, to, m.Body}, m.ID, result.Window})
		}
	}
	for _, entry := range c.view.BoardEntries() {
		if entry.Active() {
			from, _ := model.MemberFromAddr(entry.From)
			result.Board = append(result.Board, channelDelivery{channelPost{From: from, Text: entry.Body}, entry.ID, c.windows[entry.ID]})
		}
	}
	return result, nil
}

func runChannel(c *cli, args []string) int {
	fs := c.flags("channel")
	members := fs.String("members", "", "comma-separated member names")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	ctx := context.Background()
	room, err := newChannel(ctx, strings.Split(*members, ","))
	if err != nil {
		return c.fail(err)
	}
	defer room.engine.Shutdown()
	s := bufio.NewScanner(c.in())
	s.Buffer(nil, 1<<20)
	enc := json.NewEncoder(c.stdout)
	for s.Scan() {
		var b channelBatch
		if err := json.Unmarshal(s.Bytes(), &b); err != nil {
			return c.fail(err)
		}
		res, err := room.commit(ctx, b)
		if err != nil {
			return c.fail(err)
		}
		if err := enc.Encode(res); err != nil {
			return c.fail(err)
		}
	}
	if err := s.Err(); err != nil {
		return c.fail(err)
	}
	return exitOK
}
