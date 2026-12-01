package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The command palette's side of Recap, on Rex: the Lua module asks for the
// agents as rows of a rex.ui.pick list (items), then goes to the one chosen
// (go) or sends it what was typed (reply). No popup: Rex draws the list.

// paletteItem is one row of rex.ui.pick's list. Stage, Since and Host
// order the rows of every host together, and say where one runs; the Lua
// module leaves them out of what it gives rex.ui.pick.
type paletteItem struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Icon     string `json:"icon,omitempty"`
	Stage    stage  `json:"stage"`
	Since    int64  `json:"since,omitempty"` // unix seconds it's been in its state since
	Host     string `json:"host,omitempty"`
	// HostID is the host's own ID: each app has its own name for a server,
	// so the Lua module finds the app's by this.
	HostID string `json:"host_id,omitempty"`
	// Where the agent is, for the Lua module to go to it or write to it
	// itself: its session, window (tab) and block (pane) on Host.
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
	Block   string `json:"block,omitempty"`
}

// hostSep joins an agent on another host to its block in an item's ID:
// "macbook-pro|block:…". An agent here has its block alone.
const hostSep = "|"

func splitID(id string) (host, block string) {
	if h, b, ok := strings.Cut(id, hostSep); ok {
		return h, b
	}
	return "", id
}

// hostLookup is how long another host has to answer, all of them together.
const hostLookup = 4 * time.Second

// paletteLookup is how long the conversations are looked up for, all
// together: the palette is waiting, so an agent not found by then is listed
// without its recap.
const paletteLookup = 3 * time.Second

// paletteSubtitle is how much of a recap or question the row shows.
const paletteSubtitle = 160

func runItems(ctx context.Context, cfg config, args []string) error {
	fs := flag.NewFlagSet("items", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	waiting := fs.Bool("waiting", false, "")
	local := fs.Bool("local", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	now := time.Now()
	items, err := paletteItems(ctx, liveSource{cfg}, *waiting, now)
	if err != nil {
		return err
	}
	if !*local && onRex() {
		items = mergeItems(append(items, hostsItems(rexHostLabels(), *waiting, now)...))
	}
	return json.NewEncoder(os.Stdout).Encode(items)
}

// mergeItems orders every host's rows as one list: by stage, then what has
// waited longest. Each host's own order breaks ties.
func mergeItems(items []paletteItem) []paletteItem {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Stage != b.Stage {
			return a.Stage < b.Stage
		}
		if (a.Since == 0) != (b.Since == 0) {
			return a.Since != 0
		}
		return a.Since < b.Since
	})
	return items
}

// rexHostLabels is every host in rex hosts but this machine.
func rexHostLabels() []string {
	out, err := rexRunOn("", hostLookup, "", "hosts", "--json")
	if err != nil {
		return nil
	}
	var res struct {
		Hosts []struct {
			Host struct {
				Label string `json:"label"`
			} `json:"host"`
		} `json:"hosts"`
	}
	if json.Unmarshal(out, &res) != nil {
		return nil
	}
	var labels []string
	for _, h := range res.Hosts {
		if h.Host.Label != "" {
			labels = append(labels, h.Host.Label)
		}
	}
	return labels
}

// hostsItems asks every host for its agents at once. A host that doesn't
// answer in time is left out, and said so on stderr.
func hostsItems(hosts []string, waiting bool, now time.Time) []paletteItem {
	cache := loadHostCache()
	defer cache.save()
	lists := make([][]paletteItem, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := cache.items(h, waiting, now)
			if err != nil {
				fmt.Fprintf(os.Stderr, "herdr-recap: %s: %v\n", h, err)
				return
			}
			id := cache.hostID(h)
			for k := range items {
				items[k].ID = h + hostSep + items[k].ID
				items[k].Host = h
				items[k].HostID = id
				items[k].Detail = h + " · " + items[k].Detail
			}
			lists[i] = items
		}()
	}
	wg.Wait()
	var all []paletteItem
	for _, l := range lists {
		all = append(all, l...)
	}
	return all
}

// hostCache is what's known of each host between runs, in hosts.json in
// the state folder: whether it runs rex-recap, so the call that finds out
// isn't made every time, and when it last couldn't be reached, so a host
// that's away (a laptop asleep) doesn't hold up every list. What its agents
// are doing isn't kept: the palette can't refresh a list once it's shown.
type hostCache struct {
	mu    sync.Mutex
	Hosts map[string]*hostState `json:"hosts"`
	dirty bool
}

type hostState struct {
	// Recap: the host's rex-recap answers recap_items. Known only once
	// Checked is set.
	Recap   bool      `json:"recap"`
	Checked time.Time `json:"checked,omitzero"`
	// Down: when it last couldn't be reached.
	Down time.Time `json:"down,omitzero"`
	// ID is the host's own ID (rex whoami's host_id), which doesn't change.
	ID string `json:"id,omitempty"`
}

// hostID is a host's own ID, asked of it once and kept.
func (c *hostCache) hostID(host string) string {
	if id := c.state(host).ID; id != "" {
		return id
	}
	out, err := rexRunOn(host, hostLookup, "", "whoami", "--json")
	if err != nil {
		return ""
	}
	var res struct {
		HostID string `json:"host_id"`
	}
	if json.Unmarshal(out, &res) != nil || res.HostID == "" {
		return ""
	}
	c.update(host, func(st *hostState) { st.ID = res.HostID })
	return res.HostID
}

// hostRecheck is how long whether a host runs rex-recap is trusted for:
// installing it there shows up within this. hostRetry is how long a host
// that couldn't be reached is left out for.
const hostRecheck, hostRetry = time.Hour, time.Minute

func hostCachePath() string { return filepath.Join(stateDir(), "hosts.json") }

func loadHostCache() *hostCache {
	c := &hostCache{}
	if b, err := os.ReadFile(hostCachePath()); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if c.Hosts == nil {
		c.Hosts = map[string]*hostState{}
	}
	return c
}

func (c *hostCache) save() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty {
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	_ = os.MkdirAll(stateDir(), 0o700)
	tmp := hostCachePath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, hostCachePath())
	}
}

func (c *hostCache) state(host string) hostState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.Hosts[host]; st != nil {
		return *st
	}
	return hostState{}
}

func (c *hostCache) update(host string, f func(*hostState)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.Hosts[host]
	if st == nil {
		st = &hostState{}
		c.Hosts[host] = st
	}
	f(st)
	c.dirty = true
}

// items is hostItems, minding what's known of the host.
func (c *hostCache) items(host string, waiting bool, now time.Time) ([]paletteItem, error) {
	st := c.state(host)
	if !st.Down.IsZero() && now.Sub(st.Down) < hostRetry {
		return nil, fmt.Errorf("left out: couldn't be reached %s", ago(now, st.Down))
	}
	known := !st.Checked.IsZero() && now.Sub(st.Checked) < hostRecheck
	try := !known || st.Recap
	items, recap, sure, err := hostFetch(host, waiting, now, try)
	c.update(host, func(st *hostState) {
		switch {
		case unreachable(err):
			st.Down = now
		case err == nil:
			st.Down = time.Time{}
			if try && sure {
				st.Recap, st.Checked = recap, now
			}
		}
	})
	return items, err
}

// hostFetch is hostItems; tests stand in for the hosts.
var hostFetch = hostItems

// unreachable: rex couldn't connect to the host at all.
func unreachable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "could not be reached") || strings.Contains(msg, "connecting to Rex server")
}

// hostItems is one host's agents: from its own rex-recap, with their recaps,
// when it has one and tryRecap (the recap_items action), else from its
// sessions, with what Rex knows of each but no recap. recap says which
// answered, and sure whether that says if the host runs rex-recap: its
// rex-recap failing, or timing out, doesn't.
func hostItems(host string, waiting bool, now time.Time, tryRecap bool) (items []paletteItem, recap, sure bool, err error) {
	if tryRecap {
		out, err := rexRunOn(host, hostLookup, "", "do", "recap_items", fmt.Sprintf("waiting=%v", waiting))
		if unreachable(err) {
			return nil, false, false, err
		}
		if err == nil {
			var res struct {
				JSON string `json:"json"`
			}
			if json.Unmarshal(out, &res) == nil && json.Unmarshal([]byte(res.JSON), &items) == nil {
				return items, true, true, nil
			}
		} else {
			sure = strings.Contains(err.Error(), `no action named "recap_items"`)
		}
	}
	items, err = hostSnapshotItems(host, waiting, now)
	return items, false, sure, err
}

func hostSnapshotItems(host string, waiting bool, now time.Time) ([]paletteItem, error) {
	out, err := rexRunOn(host, hostLookup, rexSnapshotLua, "do", "-")
	if err != nil {
		return nil, err
	}
	var snap rexSnapshot
	if err := json.Unmarshal(out, &snap); err != nil {
		return nil, err
	}
	var items []paletteItem
	for _, a := range rexAgents(snap, now) {
		e := &entry{agent: a}
		if st := stageOf(e); waiting && st != stageNeedsYou && st != stageDone {
			continue
		}
		items = append(items, paletteRow(e, now))
	}
	return items, nil
}

// paletteItems is every agent as a palette row, in the popup's order:
// whose move it is, yours first, and within that what has waited longest.
// waiting keeps only the ones waiting on you: needing you, or done.
func paletteItems(ctx context.Context, src source, waiting bool, now time.Time) ([]paletteItem, error) {
	agents, _, err := src.agents()
	if err != nil {
		return nil, err
	}
	entries := make([]*entry, len(agents))
	ctx, cancel := context.WithTimeout(ctx, paletteLookup)
	defer cancel()
	var wg sync.WaitGroup
	for i, a := range agents {
		e := &entry{agent: a}
		entries[i] = e
		if !src.capable(a) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := src.session(ctx, e.agent)
			if err != nil {
				return
			}
			e.session = &s
			e.recap, e.current = src.cached(s)
			// Only a merged or closed PR's stage turns on the worktree.
			switch e.agent.Tokens["pr_state"] {
			case "merged", "closed":
				e.changes = src.changes(e.agent.Cwd)
			}
		}()
	}
	wg.Wait()

	if waiting {
		kept := entries[:0]
		for _, e := range entries {
			if s := stageOf(e); s == stageNeedsYou || s == stageDone {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if a, b := stageOf(entries[i]), stageOf(entries[j]); a != b {
			return a < b
		}
		a, b := stateSince(entries[i]), stateSince(entries[j])
		if a.IsZero() != b.IsZero() {
			return !a.IsZero()
		}
		return a.Before(b)
	})

	items := make([]paletteItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, paletteRow(e, now))
	}
	return items, nil
}

func paletteRow(e *entry, now time.Time) paletteItem {
	st := stageOf(e)
	detail := st.label()
	if st == stageSnoozed {
		detail = "Snoozed " + wakeText(e.agent)
	} else if since := stateSince(e); !since.IsZero() {
		detail += " · " + duration(now.Sub(since))
	}
	var sub string
	switch {
	case e.agent.Status == "blocked" && e.session != nil && e.session.Meta.Pending != "":
		sub = "? " + e.session.Meta.Pending
	case e.recap != nil && e.recap.Text != "":
		sub = e.recap.Text
	case e.agent.Cwd != "":
		sub = e.agent.Cwd
	}
	since := stateSince(e)
	icon := "terminal"
	if st == stageNeedsYou {
		icon = "person"
	}
	return paletteItem{
		ID:       e.agent.PaneID,
		Title:    title(e.agent),
		Subtitle: shorten(strings.Join(strings.Fields(sub), " "), paletteSubtitle),
		Detail:   detail,
		Icon:     icon,
		Stage:    st,
		Since:    unixOrZero(since),
		Session:  e.agent.WorkspaceID,
		Window:   e.agent.TabID,
		Block:    e.agent.PaneID,
	}
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// rexGoLua goes to an agent whose session, tab and pane are known, in one
// script on its server: focus the pane, then ask the app (by its label,
// since each server has its own ID for it) to show the tab. The ask comes
// from the session's own server, the only one an app takes it from.
const rexGoLua = `
local d = rex.args.data
rex.call("session.attach", { session_id = d.session })
local ok, err = rex.call("session.focus_block", { session_id = d.session, block_id = d.block })
if ok == nil then error(err) end
if d.client == "" then return {} end
local id
for _, c in ipairs((rex.call("client.list", { kinds = { "app" } }) or {}).clients or {}) do
  if c.info and c.info.label == d.client then id = c.client_id end
end
if id == nil then error(d.client .. " isn't connected to this host") end
ok, err = rex.call("client.perform", { client_id = id, action = "session.select",
  args = { session_id = d.session, window_id = d.window } })
if ok == nil then error(err) end
return {}
`

// runGo is `go ID [SESSION WINDOW]`: show the agent, as enter does in the
// popup. With its session and tab, it's one script on its host instead of
// a search of every session there.
func runGo(args []string) error {
	if len(args) == 3 && onRex() {
		host, block := splitID(args[0])
		client := os.Getenv(rexClientEnv)
		if host != "" && client != "" {
			label, err := rexClientLabel(client)
			if err != nil {
				return err
			}
			client = label
		}
		rexServer = host
		return rexScript(rexGoLua, map[string]string{
			"session": args[1], "window": args[2], "block": block, "client": client,
		}, nil)
	}
	if len(args) != 1 {
		return errors.New("go needs one agent")
	}
	if !onRex() {
		return focusAgent(args[0])
	}
	if err := toHost(args[0]); err != nil {
		return err
	}
	// No popup of ours to wait for: the palette has closed.
	_, block := splitID(args[0])
	return rexFocusNow(block)
}

// runReply is `reply ID TEXT`: type TEXT into the agent and send it.
func runReply(args []string) error {
	if len(args) != 2 {
		return errors.New("reply needs an agent and the text")
	}
	if strings.TrimSpace(args[1]) == "" {
		return errors.New("nothing to send")
	}
	if !onRex() {
		return promptAgent(args[0], args[1])
	}
	if err := toHost(args[0]); err != nil {
		return err
	}
	_, block := splitID(args[0])
	return rexPrompt(block, args[1])
}

// toHost sends what follows to the host an agent's ID names, if another.
// The app is asked to show it by that host: an app only goes to a session
// on the server that asks. Each server knows the app by its own client ID,
// so the app is named by its label there.
func toHost(id string) error {
	host, _ := splitID(id)
	if host == "" {
		return nil
	}
	if client := os.Getenv(rexClientEnv); client != "" {
		label, err := rexClientLabel(client)
		if err != nil {
			return err
		}
		os.Setenv(rexClientEnv, label)
	}
	rexServer = host
	return nil
}

// rexClientLabel is a client's label, which it has on every server.
func rexClientLabel(client string) (string, error) {
	out, err := rexRunOn("", 5*time.Second, "", "client", "inspect", client, "--json")
	if err != nil {
		return "", err
	}
	var res struct {
		Client struct {
			Info struct {
				Label string `json:"label"`
			} `json:"info"`
		} `json:"client"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", err
	}
	if res.Client.Info.Label == "" {
		return "", errors.New("the app has no label to find it by on another host: give it one in its settings")
	}
	return res.Client.Info.Label, nil
}
