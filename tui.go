package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// ── messages ──────────────────────────────────────────────────────────────────

type agentsMsg struct {
	agents     []agentInfo
	workspaces []workspaceInfo
	err        error
}

// pollMsg re-reads the agents, so statuses stay live while the popup is open.
type pollMsg struct{}

// sessionMsg is a pane's agent session, found for the status change seq.
type sessionMsg struct {
	pane    string
	seq     int64
	session claudeSession
	cached  *recap
	current bool
	err     error
}

type recapMsg struct {
	pane    string
	session string
	recap   recap
	err     error
}

type focusedMsg struct{ err error }

// seekMsg is the filter left alone for a moment with no row matching it,
// and foundMsg the agents whose conversations have it.
type seekMsg struct {
	seq    int
	filter string
}
type foundMsg struct {
	filter string
	found  map[string]string
	scores map[string]float64
}

// seekDelay is how long the filter is left alone before the conversations
// are searched for it. A variable so tests needn't wait.
var seekDelay = 250 * time.Millisecond

// pluginsMsg is the other plugins installed, and openedMsg that this popup
// is to close for one of theirs.
type pluginsMsg map[string]popupRef
type openedMsg struct{ err error }

// changesMsg is git's answer about an agent's worktree, read at `at`.
type changesMsg struct {
	pane, at string
	changes  gitChanges
}

// repliedMsg is how sending a reply went.
type repliedMsg struct {
	pane, title string
	err         error
}

// renamedMsg is how a rename went: noted as wanted, or (sent) typed into
// the agent.
type renamedMsg struct {
	pane, title string
	sent        bool
	err         error
}

// spaceRenamedMsg is how renaming an agent's space along with it went.
type spaceRenamedMsg struct {
	workspace, label string
	err              error
}

// titledMsg is a title asked for (^r), in the session's recap.
type titledMsg struct {
	pane, session string
	recap         recap
	err           error
}

// pollEvery is how often the open popup re-reads herdr's agents.
const pollEvery = time.Second

// A session lookup that fails is tried again, waiting longer each time up to
// resolveRetryMax, so a Memex that isn't answering isn't asked every second
// and a row that failed once isn't stuck until the agent's status changes.
const (
	resolveRetryBase = 2 * time.Second
	resolveRetryMax  = 30 * time.Second
)

// memexRefreshEvery is how often a Memex-backed session is looked up again
// while its status is unchanged: its row (and so its recap's stamp) moves as
// Memex indexes more of the conversation, with no status change to notice.
const memexRefreshEvery = 15 * time.Second

// maxReplyLines is as tall as the reply box grows before it scrolls.
const maxReplyLines = 6

// maxRecapping bounds how many recaps run at once: each is a claude process.
const maxRecapping = 6

// renameWait is how long a rename typed into an agent is waited on to show
// in its title, before the row stops saying it's being renamed.
const renameWait = 15 * time.Second

// The buttons after a suggested title: take it, or don't be offered it again.
const renameLabel, ignoreLabel = "Rename", "Ignore"

// recapLines is the most lines a recap is given; Claude keeps them under 40
// words, which is two or three lines in a popup.
const recapLines = 3

// ── model ─────────────────────────────────────────────────────────────────────

// entry is one agent's row.
type entry struct {
	agent       agentInfo
	session     *claudeSession
	recap       *recap
	current     bool   // the recap describes the conversation as it is now
	resolvedSeq int64  // the status change the session was last looked up at
	resolving   bool   // looking up the session
	recapping   bool   // a recap is being written
	triedRecap  bool   // one has been asked for since the popup opened
	again       bool   // the conversation moved on during a recap: write another after it
	note        string // why there's no recap: not Claude, nothing said yet, an error
	branch      string // the git branch in the agent's folder
	branchAt    string // the folder and status change branch was read at
	changes     gitChanges
	// renaming is the title it's being given (^r): typed into it as /rename
	// once it's free to take it (renameSent), and there until its title says so.
	renaming    string
	renameNoted bool // it's kept with the recap: given even with the popup closed
	renameSent  time.Time
	titling     bool // a title is being asked for (^r, with none suggested)
	triedTitle  bool // don't retry a failed automatic title on every poll
	// settled: its suggested title was taken or turned down here. A recap
	// read or written before that was noted with it doesn't say so, and
	// mustn't bring the suggestion back.
	settled         bool
	resolvedAt      time.Time // when the session was last found
	retryAt         time.Time // not before this, after a failed lookup
	resolveFailures uint      // failed lookups in a row, for the backoff
}

type model struct {
	ctx        context.Context
	src        source
	tokens     []string // config.json's tokens: which to show, in order
	width      int
	height     int
	entries    map[string]*entry
	show       stage    // the tab: one stage's agents, or stageAll
	order      []string // pane IDs, as listed: the ones the filter matches
	filter     textinput.Model
	workspaces []workspaceInfo
	cursor     int
	offset     int // first entry shown
	loaded     bool
	spin       spinner.Model
	err        string
	flash      string
	sem        chan struct{} // bounds the recaps running at once
	now        func() time.Time

	mouseX, mouseY int // last pointer position; -1 until the mouse moves

	// picked: you've chosen a row (moved to it, pointed at it, acted on it).
	// Until then the selection is the top row, whoever that becomes as the
	// agents' statuses come in and the list is sorted again; after, it stays
	// on the agent you chose.
	picked bool

	// found: no row matched the filter, so the conversations were searched
	// for it (search.go). The agents whose conversation has it, each with
	// some of what was said; foundFor is the filter they were found for,
	// and seeking that a search is on its way.
	// scores: how well each of them matches, by Memex's reckoning when
	// it's installed. They're listed best first then, not by stage.
	found    map[string]string
	scores   map[string]float64
	foundFor string
	seeking  bool
	seekSeq  int

	links   map[string]popupRef // the other plugins a row can link to
	startOn string              // the pane to open on: where another plugin's popup was opened from

	// A reply being typed to the selected agent (r), sent with agent.prompt.
	replying  bool
	replyTo   string // its pane
	replyText textarea.Model

	// The machine, from herdr-vitals: its CPU since the popup opened, and
	// its memory now. Empty without herdr-vitals.
	cpu      []float64
	mem      float64
	vitalsCh <-chan vitalsReading // the stream, to wait on for the next
}

func newModel(ctx context.Context, src source) model {
	sp := spinner.New()
	// A pie filling and emptying: in progress, and unlike braille or ◐◓◑◒
	// it's in common monospace fonts such as JetBrains Mono (a glyph from a
	// fallback font can come out the wrong width). ● stays done's.
	sp.Spinner = spinner.Spinner{Frames: []string{"◔", "◕"}, FPS: time.Second / 3}
	sp.Style = lipgloss.NewStyle()
	ti := textarea.New()
	// A chevron to type after on the first line; the rest line up with it.
	ti.SetPromptFunc(4, func(line int) string {
		if line == 0 {
			return " ›  "
		}
		return "    "
	})
	ti.Placeholder = "yes, go ahead"
	ti.ShowLineNumbers = false
	ti.CharLimit = 8000
	ti.MaxHeight = maxReplyLines
	// Enter sends; these start a new line. (Shift+Enter looks like Enter
	// in most terminals.)
	ti.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	ti.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ti.SetHeight(1)
	// Typing filters the list. Its text lines up with the titles.
	fi := textinput.New()
	fi.Prompt = " › "
	fi.Placeholder = "Type to filter… ← → to change tabs"
	fi.PromptStyle, fi.PlaceholderStyle = styleDim, styleDim
	fi.Focus()
	return model{
		ctx: ctx, src: src, entries: map[string]*entry{}, spin: sp, filter: fi,
		sem: make(chan struct{}, maxRecapping), now: time.Now, mouseX: -1, mouseY: -1, replyText: ti,
		show: stageAll,
	}
}

func (m model) Init() tea.Cmd {
	src := m.src
	return tea.Batch(m.spin.Tick, m.loadAgents(), func() tea.Msg { return pluginsMsg(src.plugins()) }, m.startVitals())
}

func (m model) loadAgents() tea.Cmd {
	src := m.src
	return func() tea.Msg {
		agents, workspaces, err := src.agents()
		return agentsMsg{agents, workspaces, err}
	}
}

func (m model) resolve(a agentInfo) tea.Cmd {
	src, ctx := m.src, m.ctx
	return func() tea.Msg {
		s, err := src.session(ctx, a)
		msg := sessionMsg{pane: a.PaneID, seq: a.StateChangeSeq, session: s, err: err}
		if err == nil {
			msg.cached, msg.current = src.cached(s)
		}
		return msg
	}
}

func (m model) recapCmd(pane string, s claudeSession, title string, force bool) tea.Cmd {
	src, ctx, sem := m.src, m.ctx, m.sem
	return func() tea.Msg {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return recapMsg{pane: pane, session: s.ID, err: ctx.Err()}
		}
		defer func() { <-sem }()
		r, err := src.recap(ctx, s, title, force)
		return recapMsg{pane: pane, session: s.ID, recap: r, err: err}
	}
}

// ── update ────────────────────────────────────────────────────────────────────

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.filter.Width = max(10, msg.Width-6)
		m.fitReply()
		m.scrollTo()
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case pollMsg:
		return m, m.loadAgents()

	case agentsMsg:
		next := tea.Tick(pollEvery, func(time.Time) tea.Msg { return pollMsg{} })
		if msg.err != nil {
			m.err = "Couldn't list herdr's agents: " + msg.err.Error()
			return m, next
		}
		if strings.HasPrefix(m.err, "Couldn't list herdr's agents") {
			m.err = ""
		}
		return m, tea.Batch(next, m.updateAgents(msg.agents, msg.workspaces))

	case sessionMsg:
		e := m.entries[msg.pane]
		if e == nil {
			return m, nil
		}
		e.resolving = false
		if msg.err != nil {
			e.session, e.note = nil, sessionNote(msg.err)
			e.resolveFailures++
			delay := resolveRetryBase << min(e.resolveFailures-1, 4)
			if delay > resolveRetryMax {
				delay = resolveRetryMax
			}
			e.retryAt = m.now().Add(delay)
			if msg.seq != e.agent.StateChangeSeq {
				// It changed while being looked up: look again.
				return m, m.startResolve(e)
			}
			return m, nil
		}
		if e.session == nil || e.session.ID != msg.session.ID {
			e.recap = nil // a different conversation now: the old recap isn't its
			e.settled = false
			e.triedTitle = false
		}
		s := msg.session
		// A Memex-backed session is looked up again every so often. One
		// whose recap failed and that hasn't moved since isn't tried again
		// (a summarizer that isn't there won't be there in 15 seconds), and
		// goes on saying why.
		if e.session != nil && e.session.ID == s.ID && e.session.Stamp == s.Stamp && s.Stamp != "" &&
			strings.HasPrefix(e.note, "Couldn't recap") {
			e.session, e.resolvedAt = &s, m.now()
			return m, nil
		}
		e.session, e.note = &s, ""
		e.resolvedAt, e.retryAt, e.resolveFailures = m.now(), time.Time{}, 0
		if msg.cached != nil {
			e.recap = msg.cached
			e.recap.Settled = e.recap.Settled || e.settled
			// A rename asked for before the popup was last closed, still to
			// be given: the row goes on saying so.
			if e.renaming == "" && msg.cached.Renaming {
				e.renaming, e.renameNoted = suggestion(e), true
			}
		}
		e.current = msg.current
		if s.Transcript == "" {
			e.note = "Nothing to recap yet."
			return m, nil
		}
		// An out-of-date recap is rewritten, but only once for an agent
		// that's working: it'd be out of date again straight away. One
		// already running describes the conversation as it was: another
		// follows it.
		if !e.current && (e.agent.Status != "working" || !e.triedRecap) {
			if e.recapping {
				e.again = true
				return m, nil
			}
			return m, m.startRecap(e, false)
		}
		// A title can have been asked for in another language without changing
		// the recap. Refresh only that suggestion; the recap is still current.
		if e.current && !e.titling && !e.triedTitle && e.recap != nil && e.recap.TitleLanguage != e.recap.Language &&
			wantsTitle(s, e.recap, sessionTitle(e.agent), e.agent.Cwd, e.recap.Language) {
			e.triedTitle = true
			return m, m.startRecap(e, false)
		}
		return m, nil

	case recapMsg:
		e := m.entries[msg.pane]
		if e == nil {
			return m, nil
		}
		e.recapping = false
		again := e.again
		e.again = false
		if e.session != nil && e.session.ID == msg.session {
			switch {
			case errors.Is(msg.err, errNothingYet):
				e.note = "Nothing to recap yet."
			case errors.Is(msg.err, context.Canceled):
			case msg.err != nil:
				e.note = "Couldn't recap: " + msg.err.Error()
			default:
				r := msg.recap
				r.Settled = r.Settled || e.settled
				// Current only if the conversation didn't move on meanwhile.
				e.recap, e.current, e.note = &r, !again, ""
			}
		}
		if again && e.session != nil && e.session.Transcript != "" {
			return m, m.startRecap(e, false)
		}
		return m, nil

	case changesMsg:
		if e := m.entries[msg.pane]; e != nil && e.branchAt == msg.at {
			was := stageOf(e)
			e.changes = msg.changes
			// New work in a merged PR's worktree makes it idle, not merged.
			if stageOf(e) != was {
				m.resort(m.selectedPane())
			}
		}
		return m, nil

	case repliedMsg:
		switch {
		case isHerdrCode(msg.err, "agent_blocked"):
			m.err = shorten(msg.title, 40) + " is waiting on a question or approval: go to it (enter) to answer."
		case msg.err != nil:
			m.err = "Couldn't send the reply: " + msg.err.Error()
		default:
			m.flash = "Sent to " + shorten(msg.title, 60) + "."
		}
		return m, nil

	case titledMsg:
		e := m.entries[msg.pane]
		if e == nil {
			return m, nil
		}
		e.titling = false
		switch {
		case e.session == nil || e.session.ID != msg.session, errors.Is(msg.err, context.Canceled):
		case msg.err != nil:
			m.err = "Couldn't suggest a title: " + msg.err.Error()
		default:
			e.settled = false // a new one, asked for
			if e.recap == nil {
				r := msg.recap
				e.recap = &r
			} else {
				e.recap.Title, e.recap.TitleLanguage, e.recap.Settled = msg.recap.Title, msg.recap.TitleLanguage, false
			}
			if suggestion(e) == "" {
				m.flash = shorten(title(e.agent), 40) + " would keep the title it has."
			}
		}
		m.scrollTo()
		return m, nil

	case renamedMsg:
		e := m.entries[msg.pane]
		switch {
		case e == nil || e.renaming != msg.title:
			return m, nil
		case msg.err == nil && !msg.sent:
			e.renameNoted = true
			return m, m.sendRename(e) // now typed in, if it's free
		case msg.err == nil:
			return m, nil // sent: its title says when it's taken
		}
		e.renameSent = time.Time{}
		if msg.sent && isHerdrCode(msg.err, "agent_blocked") {
			return m, nil // it's asking something: renamed once it's free
		}
		e.renaming, e.renameNoted = "", false
		m.err = "Couldn't rename " + shorten(title(e.agent), 40) + ": " + msg.err.Error()
		return m, nil

	case spaceRenamedMsg:
		if msg.err != nil {
			m.err = "Couldn't rename the space: " + msg.err.Error()
			return m, nil
		}
		// Named so on the row now, not at the next look.
		for i, w := range m.workspaces {
			if w.WorkspaceID == msg.workspace {
				m.workspaces[i].Label = msg.label
			}
		}
		return m, nil

	case pluginsMsg:
		m.links = msg
		return m, nil

	case vitalsStartMsg:
		m.vitalsCh = msg.ch
		return m, nextVitals(msg.ch)

	case vitalsMsg:
		m.cpu = append(m.cpu, msg.CPU)
		if len(m.cpu) > vitalsKept {
			m.cpu = m.cpu[len(m.cpu)-vitalsKept:]
		}
		m.mem = msg.Mem
		// And wait for the next: a reading a second, for as long as it's open.
		return m, nextVitals(m.vitalsCh)

	case seekMsg:
		if msg.seq != m.seekSeq || msg.filter != m.filter.Value() || len(m.order) > 0 {
			return m, nil
		}
		m.seeking = true
		return m, m.search(msg.filter)

	case foundMsg:
		if msg.filter != m.filter.Value() {
			return m, nil // the filter has moved on, and another search with it
		}
		m.seeking = false
		m.found, m.scores, m.foundFor = msg.found, msg.scores, msg.filter
		m.sortEntries()
		m.cursor, m.offset, m.picked = 0, 0, false
		m.scrollTo()
		return m, nil

	case wokeMsg:
		if msg.err != nil {
			m.err = "Couldn't wake it: " + msg.err.Error()
			return m, nil
		}
		m.flash = "Woke " + msg.title
		return m, m.loadAgents()

	case openedMsg:
		if errors.Is(msg.err, errDemo) {
			m.flash = "In the demo that's as far as it goes: the pull requests are made up."
			return m, nil
		}
		if msg.err != nil {
			m.err = "Couldn't open it: " + msg.err.Error()
			return m, nil
		}
		return m, tea.Quit

	case focusedMsg:
		if errors.Is(msg.err, errDemo) {
			m.flash = "In the demo that's as far as it goes: the agents are made up."
			return m, nil
		}
		if msg.err != nil {
			m.err = "Couldn't go to that agent: " + msg.err.Error()
			return m, nil
		}
		return m, tea.Quit

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)
	}
	return m, nil
}

// updateAgents takes a fresh agent list: new agents get a row, gone ones lose
// theirs, and an agent whose status changed has its session looked up
// again (it may be a new conversation, and its recap out of date).
func (m *model) updateAgents(agents []agentInfo, workspaces []workspaceInfo) tea.Cmd {
	selected := m.selectedPane()
	if !m.loaded && m.startOn != "" {
		selected, m.picked = m.startOn, true
	}
	m.loaded, m.workspaces = true, workspaces
	var cmds []tea.Cmd
	seen := map[string]bool{}
	for _, a := range agents {
		seen[a.PaneID] = true
		e := m.entries[a.PaneID]
		if e == nil {
			e = &entry{resolvedSeq: -1}
			m.entries[a.PaneID] = e
		}
		kindChanged := e.agent.Agent != a.Agent
		e.agent = a
		if e.renaming != "" {
			// Its title says the rename was taken. One sent a while ago that
			// doesn't show was taken too, as far as can be told.
			if sessionTitle(a) == e.renaming || (!e.renameSent.IsZero() && m.now().Sub(e.renameSent) > renameWait) {
				cmds = append(cmds, m.endRename(e))
			} else {
				cmds = append(cmds, m.sendRename(e))
			}
		}
		// The branch can change with the folder or on any turn: read it again
		// then (a few small files), not every second.
		if at := a.Cwd + "\x00" + strconv.FormatInt(a.StateChangeSeq, 10); a.Cwd != "" && e.branchAt != at {
			e.branch, e.branchAt = gitBranch(a.Cwd), at
			src, pane, cwd := m.src, a.PaneID, a.Cwd
			cmds = append(cmds, func() tea.Msg { return changesMsg{pane, at, src.changes(cwd)} })
		}
		if !m.src.capable(a) {
			e.session, e.recap, e.note = nil, nil, "Recaps aren't available for this agent."
			continue
		}
		if kindChanged && e.note == "Recaps aren't available for this agent." {
			e.note = ""
		}
		if cmd := m.maybeResolve(e); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	for pane := range m.entries {
		if !seen[pane] {
			delete(m.entries, pane)
		}
	}
	m.resort(selected)
	return tea.Batch(cmds...)
}

// resort orders the list again, keeping the selection on the agent it was on.
func (m *model) resort(selected string) {
	m.sortEntries()
	m.cursor = 0
	for i, p := range m.order {
		if p == selected && m.picked {
			m.cursor = i
		}
	}
	if !m.picked {
		m.offset = 0
	}
	m.scrollTo()
}

func (m *model) startResolve(e *entry) tea.Cmd {
	e.resolving, e.resolvedSeq = true, e.agent.StateChangeSeq
	return m.resolve(e.agent)
}

// maybeResolve looks an agent's session up again when it's worth it: its
// status changed, a failed lookup's backoff has run out, or a Memex-backed
// session is old enough that the index may have moved on (the transcript is
// read from Memex, so its row goes stale without any status change).
func (m *model) maybeResolve(e *entry) tea.Cmd {
	if e.resolving {
		return nil
	}
	now := m.now()
	switch {
	case e.resolvedSeq != e.agent.StateChangeSeq:
		// A new status: look now, whatever the backoff said.
		e.retryAt, e.resolveFailures = time.Time{}, 0
	case e.session == nil:
		if e.retryAt.IsZero() || now.Before(e.retryAt) {
			return nil
		}
	case !claudes(*e.session) && !e.session.Native && !e.resolvedAt.IsZero():
		if now.Before(e.resolvedAt.Add(memexRefreshEvery)) {
			return nil
		}
	default:
		return nil
	}
	return m.startResolve(e)
}

func (m *model) startRecap(e *entry, force bool) tea.Cmd {
	e.recapping, e.triedRecap = true, true
	if e.note != "" && strings.HasPrefix(e.note, "Couldn't recap") {
		e.note = ""
	}
	return m.recapCmd(e.agent.PaneID, *e.session, sessionTitle(e.agent), force)
}

// sessionNote says why an agent's session couldn't be found.
func sessionNote(err error) string {
	switch {
	case errors.Is(err, errNotClaude):
		return "Claude isn't running in this pane any more."
	case errors.Is(err, errSessionNotIndexed):
		return "Memex hasn't indexed its conversation yet."
	}
	return "Couldn't find its conversation: " + err.Error()
}

func (m *model) sortEntries() {
	wsIndex := map[string]int{}
	for i, w := range m.workspaces {
		wsIndex[w.WorkspaceID] = i
	}
	m.order = m.order[:0]
	for p, e := range m.entries {
		staged := inTab(e, m.show) || (m.replying && p == m.replyTo)
		if staged && m.matches(e) {
			m.order = append(m.order, p)
		}
	}
	ranked := m.ranked()
	sort.Slice(m.order, func(i, j int) bool {
		a, b := m.entries[m.order[i]].agent, m.entries[m.order[j]].agent
		// Found in the conversations, and scored: the best match first.
		if sa, sb := m.scores[a.PaneID], m.scores[b.PaneID]; ranked && sa != sb {
			return sa > sb
		}
		if ra, rb := stageOf(m.entries[m.order[i]]), stageOf(m.entries[m.order[j]]); ra != rb {
			return ra < rb
		}
		// Within a stage, what has waited longest first.
		sa, sb := m.inStateSince(m.entries[m.order[i]]), m.inStateSince(m.entries[m.order[j]])
		if !sa.Equal(sb) && !sa.IsZero() && !sb.IsZero() {
			return sa.Before(sb)
		}
		if sa.IsZero() != sb.IsZero() {
			return !sa.IsZero()
		}
		wa, oka := wsIndex[a.WorkspaceID]
		wb, okb := wsIndex[b.WorkspaceID]
		if oka != okb {
			return oka
		}
		if wa != wb {
			return wa < wb
		}
		return paneLess(a.PaneID, b.PaneID)
	})
}

// matches says whether every word of the filter is somewhere in what the
// agent's row shows: its title, status, stage, space, branch, what it's
// waiting for, its recap or its tokens. The agent being replied to stays listed
// whatever the filter says.
func (m model) matches(e *entry) bool {
	words := strings.Fields(strings.ToLower(m.filter.Value()))
	if len(words) == 0 || (m.replying && e.agent.PaneID == m.replyTo) {
		return true
	}
	if _, ok := m.foundIn(e); ok {
		return true
	}
	hay := []string{title(e.agent), e.agent.Agent, stageOf(e).label(), e.branch}
	// Idle is a stage too: the word finds that stage's agents, not every
	// agent that's idle with a PR in review or merged.
	if e.agent.Status != "idle" {
		hay = append(hay, e.agent.Status)
	}
	if e.agent.Status == "blocked" {
		// As the header and the row put it.
		hay = append(hay, "needs you", "waiting")
	}
	for _, ws := range m.workspaces {
		if ws.WorkspaceID == e.agent.WorkspaceID {
			hay = append(hay, ws.Label)
		}
	}
	if e.session != nil {
		hay = append(hay, e.session.Meta.Branch)
		if e.agent.Status == "blocked" {
			hay = append(hay, e.session.Meta.Pending)
		}
	}
	if e.recap != nil {
		hay = append(hay, e.recap.Text, suggestion(e))
	}
	// Its merged and closed PRs find it too, though the row doesn't show them.
	hay = append(hay, tokenValues(e.agent.Tokens, m.tokens)...)
	hay = append(hay, e.agent.Tokens[pastPRs])
	all := strings.ToLower(strings.Join(hay, " "))
	for _, w := range words {
		if !strings.Contains(all, w) {
			return false
		}
	}
	return true
}

// refilter lists what a changed filter matches, from the top.
func (m *model) refilter() {
	if m.filter.Value() != m.foundFor {
		m.found, m.scores, m.foundFor = nil, nil, ""
	}
	m.seeking = false
	m.sortEntries()
	m.cursor, m.offset, m.picked = 0, 0, false
	m.scrollTo()
}

// seek has the conversations searched for the filter when no row matches
// it, once it's been left alone for a moment.
func (m *model) seek() tea.Cmd {
	filter := m.filter.Value()
	m.seekSeq++
	if len(m.order) > 0 || filter == m.foundFor || searchWords(filter) == nil {
		return nil
	}
	m.seeking = true
	seq := m.seekSeq
	return tea.Tick(seekDelay, func(time.Time) tea.Msg { return seekMsg{seq, filter} })
}

// search looks through every agent's conversation for the filter, a few at
// a time.
func (m model) search(filter string) tea.Cmd {
	words := searchWords(filter)
	sessions := map[string]claudeSession{}
	for pane, e := range m.entries {
		if e.session != nil {
			sessions[pane] = *e.session
		}
	}
	ctx, src := m.ctx, m.src
	return func() tea.Msg {
		var mu sync.Mutex
		var wg sync.WaitGroup
		found := map[string]string{}
		room := make(chan struct{}, 4)
		for pane, s := range sessions {
			wg.Add(1)
			go func() {
				defer wg.Done()
				room <- struct{}{}
				defer func() { <-room }()
				if text := src.search(ctx, s, words); text != "" {
					mu.Lock()
					found[pane] = text
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		// More than one: which is the likeliest, if there's a Memex to say.
		var scores map[string]float64
		if len(found) > 1 {
			var ids []string
			for pane := range found {
				ids = append(ids, sessions[pane].ID)
			}
			byID := src.rank(ctx, filter, ids)
			scores = map[string]float64{}
			for pane := range found {
				if score, ok := byID[sessions[pane].ID]; ok {
					scores[pane] = score
				}
			}
		}
		return foundMsg{filter, found, scores}
	}
}

// ranked is whether what's listed was found in the conversations and is in
// order of how well it matches, rather than by stage.
func (m model) ranked() bool {
	return len(m.scores) > 0 && m.foundFor != "" && m.foundFor == m.filter.Value()
}

// foundIn is what an agent's conversation says of the filter, when it was
// found by that rather than by its row.
func (m model) foundIn(e *entry) (string, bool) {
	if m.foundFor == "" || m.foundFor != m.filter.Value() {
		return "", false
	}
	text, ok := m.found[e.agent.PaneID]
	return text, ok
}

// paneLess orders pane IDs by their numbers, so w1:p2 comes before w1:p10.
func paneLess(a, b string) bool {
	na, nb := paneNumber(a), paneNumber(b)
	if na != nb {
		return na < nb
	}
	return a < b
}

func paneNumber(id string) int {
	_, p, _ := strings.Cut(id, ":p")
	n, err := strconv.Atoi(p)
	if err != nil {
		return 1 << 30
	}
	return n
}

func (m model) selectedPane() string {
	if m.cursor >= 0 && m.cursor < len(m.order) {
		return m.order[m.cursor]
	}
	return ""
}

func (m model) selected() *entry {
	return m.entries[m.selectedPane()]
}

func (m model) handleKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.replying {
		return m.handleReplyKey(k)
	}
	m.flash = ""
	switch k.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if m.filter.Value() != "" {
			m.filter.SetValue("")
			m.refilter()
			return m, nil
		}
		if m.show != stageAll {
			m.showStage(stageAll)
			return m, nil
		}
		// Opened from another plugin's popup: back to it.
		if back, ok := cameFrom(); ok && m.startOn == "" {
			src := m.src
			return m, func() tea.Msg { return openedMsg{src.open(back)} }
		}
		return m, tea.Quit
	case "tab":
		m.picked = true
		return m.startReply()
	case "left":
		m.stepStage(-1)
		return m, nil
	case "right":
		m.stepStage(1)
		return m, nil
	case "up", "ctrl+p", "ctrl+k":
		m.move(-1)
		return m, nil
	case "down", "ctrl+n", "ctrl+j":
		m.move(1)
		return m, nil
	case "pgup":
		m.move(-max(1, m.visibleEntries()))
		return m, nil
	case "pgdown":
		m.move(max(1, m.visibleEntries()))
		return m, nil
	case "home":
		m.move(-len(m.order))
		return m, nil
	case "end":
		m.move(len(m.order))
		return m, nil
	case "enter":
		return m.activate()
	case "ctrl+r":
		m.picked = true
		return m.rename()
	case "ctrl+x":
		m.picked = true
		return m.ignore()
	case "ctrl+g":
		return m.openLink(githubPlugin)
	case "ctrl+l":
		return m.openLink(linearPlugin)
	case "ctrl+s":
		return m.openSnooze()
	case "ctrl+w":
		// Wake, on a snoozed agent with herdr-snooze there to do it.
		// Anywhere else it's the filter's: delete a word.
		if e := m.selected(); e != nil && snoozed(e.agent) && m.hasSnooze() {
			return m.wake(e)
		}
	}

	// Anything else edits the filter.
	prev := m.filter.Value()
	var cmd tea.Cmd
	m.filter, cmd = m.filter.Update(k)
	if m.filter.Value() != prev {
		m.refilter()
		cmd = tea.Batch(cmd, m.seek())
	}
	return m, cmd
}

// startReply opens the reply line for the selected agent.
func (m model) startReply() (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil {
		return m, nil
	}
	m.replying, m.replyTo, m.err = true, e.agent.PaneID, ""
	m.filter.Blur()
	m.replyText.SetValue("")
	m.fitReply()
	return m, m.replyText.Focus()
}

// handleReplyKey is typing a reply: enter sends it, esc drops it.
func (m model) handleReplyKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.endReply()
		return m, nil
	case "enter":
		text := strings.TrimSpace(m.replyText.Value())
		m.endReply()
		e := m.entries[m.replyTo]
		if text == "" || e == nil {
			return m, nil
		}
		src, pane, name := m.src, e.agent.PaneID, title(e.agent)
		return m, func() tea.Msg { return repliedMsg{pane, name, src.prompt(pane, text)} }
	}
	var cmd tea.Cmd
	m.replyText, cmd = m.replyText.Update(k)
	m.fitReply()
	m.scrollTo()
	return m, cmd
}

// endReply closes the reply line: typing filters the list again.
func (m *model) endReply() {
	m.replying = false
	m.replyText.Blur()
	m.filter.Focus()
}

// fitReply sizes the reply box to what's typed, up to maxReplyLines.
func (m *model) fitReply() {
	m.replyText.SetWidth(max(10, m.width-4))
	m.replyText.SetHeight(min(maxReplyLines, max(1, m.replyText.LineCount())))
}

// replyLines is the room the reply takes below the list: its heading and
// its box (0 when there's no reply being typed).
func (m model) replyLines() int {
	if !m.replying {
		return 0
	}
	return 1 + m.replyText.Height()
}

// activate goes to the selected agent, closing the popup once herdr has.
func (m model) activate() (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil {
		return m, nil
	}
	src, pane := m.src, e.agent.PaneID
	return m, func() tea.Msg { return focusedMsg{src.focus(pane)} }
}

// linkToken is the token of an agent's that a plugin's popup opens on, if
// the agent has one: its pull request as herdr-github reports it, its issue
// as herdr-linear does.
func linkToken(a agentInfo, plugin string) string {
	names := []string{"prs", "pr"}
	if plugin == linearPlugin {
		names = []string{"issue"}
	}
	for _, k := range names {
		if strings.TrimSpace(a.Tokens[k]) != "" {
			return k
		}
	}
	return ""
}

// linked: the agent's pull request (or issue) can be opened, in the popup of
// the plugin that reported it.
func (m model) linked(e *entry, plugin string) bool {
	_, ok := m.links[plugin]
	return ok && e != nil && linkToken(e.agent, plugin) != ""
}

// openLink closes this popup for another plugin's, on the selected agent's
// pull request or issue. It comes back here when that one's closed.
func (m model) openLink(plugin string) (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil {
		return m, nil
	}
	what, name := "pull request", "GitHub"
	if plugin == linearPlugin {
		what, name = "Linear issue", "Linear"
	}
	to, ok := m.links[plugin]
	switch {
	case linkToken(e.agent, plugin) == "":
		m.flash = "This agent has no " + what + "."
		return m, nil
	case !ok:
		m.flash = "That opens in the " + name + " plugin (" + plugin + "), which isn't installed."
		return m, nil
	}
	src, ref := m.src, githubFor(to, e.agent)
	if plugin == linearPlugin {
		ref = linearFor(to, e.agent)
	}
	return m, func() tea.Msg { return openedMsg{src.open(ref)} }
}

// openSnooze closes this popup for herdr-snooze's, on the selected agent:
// to snooze it, or with it snoozed, to wake it or change when. It comes back
// here when that one's closed, or once it has snoozed or woken it.
func (m model) openSnooze() (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil {
		return m, nil
	}
	to, ok := m.links[snoozePlugin]
	if !ok {
		m.flash = "Snoozing is the Snooze plugin's (" + snoozePlugin + "), which isn't installed."
		return m, nil
	}
	src, ref := m.src, snoozeFor(to, e.agent)
	return m, func() tea.Msg { return openedMsg{src.open(ref)} }
}

func (m model) hasSnooze() bool {
	_, ok := m.links[snoozePlugin]
	return ok
}

// wokeMsg is a snooze ended from here: title is the agent's, to say so.
type wokeMsg struct {
	title string
	err   error
}

// wake ends the selected agent's snooze now, without a popup: it leaves the
// Snoozed tab, and the Agents panel, as soon as herdr-snooze has done it.
func (m model) wake(e *entry) (tea.Model, tea.Cmd) {
	src, pane, name := m.src, e.agent.PaneID, shorten(title(e.agent), 40)
	return m, func() tea.Msg { return wokeMsg{name, src.wake(pane)} }
}

// suggestion is the better title on offer for an agent: the one written
// with its recap, until the agent has it. "" when there's none.
func suggestion(e *entry) string {
	if e.recap == nil || e.recap.Settled || e.recap.Title == sessionTitle(e.agent) {
		return ""
	}
	return e.recap.Title
}

// spaceToRename is the space renamed along with the agent, as prefix+W
// would: one with no other agent in it, whose name is a stand-in (its
// folder's, its repo's, its branch's, or the agent's old title) rather than
// one you gave it. "" for none.
func (m model) spaceToRename(e *entry) string {
	t := suggestion(e)
	if t == "" {
		return ""
	}
	for _, o := range m.entries {
		if o != e && o.agent.WorkspaceID == e.agent.WorkspaceID {
			return ""
		}
	}
	for _, w := range m.workspaces {
		if w.WorkspaceID != e.agent.WorkspaceID || w.Label == t {
			continue
		}
		standIns := []string{sessionTitle(e.agent), e.branch, w.Worktree.RepoName}
		for _, dir := range []string{w.Worktree.CheckoutPath, e.agent.Cwd} {
			if dir != "" {
				standIns = append(standIns, filepath.Base(dir))
			}
		}
		if e.session != nil {
			standIns = append(standIns, e.session.Meta.Branch)
		}
		for _, s := range standIns {
			if sameName(w.Label, s) {
				return w.WorkspaceID
			}
		}
	}
	return ""
}

// sameName: a space's name is another name, give or take case, spacing and
// punctuation (a slug for a title), or the start of it, shortened with "…".
func sameName(label, name string) bool {
	squash := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	cut := strings.HasSuffix(label, "…")
	l, n := squash(strings.TrimSuffix(label, "…")), squash(name)
	if l == "" || n == "" {
		return false
	}
	return l == n || (cut && len(l) >= 8 && strings.HasPrefix(n, l))
}

// titled: the row has a line about a better title: one on offer, being
// asked for, or being given.
func titled(e *entry) bool {
	return e.titling || e.renaming != "" || suggestion(e) != ""
}

// rename gives the selected agent its suggested title, or with none on
// offer asks for one, which is then yours to take or not.
func (m model) rename() (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil || e.renaming != "" || e.titling {
		return m, nil
	}
	m.err = ""
	if t := suggestion(e); t != "" && e.session != nil {
		// Noted first, with its recap: it's given even if the popup closes
		// before the agent is free to take it.
		e.renaming = t
		src, pane, s := m.src, e.agent.PaneID, *e.session
		cmd := func() tea.Msg { return renamedMsg{pane, t, false, src.rename(pane, s)} }
		// Its space straight away: that doesn't wait on the agent.
		if ws := m.spaceToRename(e); ws != "" {
			return m, tea.Batch(cmd, func() tea.Msg { return spaceRenamedMsg{ws, t, src.renameSpace(ws, t)} })
		}
		return m, cmd
	}
	if e.agent.Agent != "claude" && e.agent.Agent != "codex" {
		// A title is asked of the conversation itself, in a fork, and given
		// with the agent's own /rename.
		m.flash = "Titles are suggested for Claude and Codex agents."
		return m, nil
	}
	if e.session == nil || e.session.Transcript == "" {
		m.flash = "There's nothing to go by for a title yet."
		if e.note != "" {
			m.flash = e.note
		}
		return m, nil
	}
	e.titling = true
	m.scrollTo() // the row is a line longer
	src, ctx, pane, s, t := m.src, m.ctx, e.agent.PaneID, *e.session, sessionTitle(e.agent)
	return m, func() tea.Msg {
		r, err := src.suggest(ctx, s, t)
		return titledMsg{pane, s.ID, r, err}
	}
}

// sendRename types the rename into the agent (Claude's /rename), once: when
// it's between turns. One that's working or asking something is renamed when
// it's done, the row saying so meanwhile; with the popup closed by then,
// tick does it.
func (m *model) sendRename(e *entry) tea.Cmd {
	if (e.agent.Status != "idle" && e.agent.Status != "done") || !e.renameSent.IsZero() || !e.renameNoted || e.session == nil {
		return nil
	}
	e.renameSent = m.now()
	src, pane, t, s := m.src, e.agent.PaneID, e.renaming, *e.session
	return func() tea.Msg { return renamedMsg{pane, t, true, src.give(pane, s)} }
}

// ignore turns the selected agent's suggested title down.
func (m model) ignore() (tea.Model, tea.Cmd) {
	e := m.selected()
	if e == nil || e.renaming != "" || suggestion(e) == "" {
		return m, nil
	}
	cmd := m.endRename(e)
	m.scrollTo() // the row is a line shorter
	return m, cmd
}

// endRename: the agent has its new title, or keeps the one it had. Either
// way the suggestion isn't offered again.
func (m *model) endRename(e *entry) tea.Cmd {
	e.renaming, e.renameNoted, e.renameSent = "", false, time.Time{}
	e.settled = true
	if e.recap != nil {
		e.recap.Settled = true
	}
	if e.session == nil {
		return nil
	}
	src, s := m.src, *e.session
	return func() tea.Msg {
		_ = src.settled(s)
		return nil
	}
}

func (m *model) move(delta int) {
	if len(m.order) == 0 {
		return
	}
	m.cursor, m.picked = min(max(m.cursor+delta, 0), len(m.order)-1), true
	m.scrollTo()
}

// ── layout ────────────────────────────────────────────────────────────────────

// listTop is the first list line: under the tabs, a blank, the filter and
// another blank.
const listTop = 4

func (m model) listHeight() int {
	// tabs + blank + filter + blank above; status line + footer below, the footer
	// on the popup's last line (mouse.go counts on that).
	// A reply being typed takes the status line and more.
	return max(3, m.height-listTop-2-max(0, m.replyLines()-1))
}

// recapWidth is the room a recap line has: indented under the title, and
// short of the popup's right edge by a margin that grows with the popup (3
// cells on a narrow one, 8 on a wide one), so the text doesn't run into the
// border. On a wide popup a recap is a line or two, not three, and more
// agents fit.
func (m model) recapWidth() int {
	margin := min(8, max(3, m.width/16))
	return max(10, m.width-3-margin)
}

// body is what goes under an agent's title: its recap wrapped, or why there
// isn't one.
func (m model) body(e *entry) (lines []string, dim bool) {
	w := m.recapWidth()
	if text, ok := m.foundIn(e); ok {
		// Found by its conversation: what was said there, not the recap.
		return wrap(text, w, recapLines), false
	}
	switch {
	case e.recap != nil && e.recap.Text != "":
		return wrap(e.recap.Text, w, recapLines), !e.current
	case e.recapping:
		return []string{"Recapping…"}, true
	case e.resolving && e.note == "":
		return []string{"…"}, true
	case e.note != "":
		return wrap(e.note, w, 2), true
	}
	return []string{""}, true
}

// entryHeight is an entry's lines on screen, as viewEntry draws them,
// counted without drawing: scrolling and the mouse ask for it a lot. (A
// test holds the two to each other.)
func (m model) entryHeight(i int) int {
	e := m.entries[m.order[i]]
	var meta *sessionMeta
	if e.session != nil {
		meta = &e.session.Meta
	}
	body, _ := m.body(e)
	n := 1 + len(body) + 1 // title, recap, a blank after
	if titled(e) {
		n++
	}
	if m.hasDetails(e, meta) {
		n++
	}
	if e.agent.Status == "blocked" && meta != nil && meta.Pending != "" {
		n++
	}
	return n
}

// hasDetails is whether details has anything to say, cheaply.
func (m model) hasDetails(e *entry, meta *sessionMeta) bool {
	return e.branch != "" || (meta != nil && (meta.Branch != "" || meta.TasksTotal > 0)) ||
		!e.changes.empty() || (e.agent.Agent != "claude" && e.agent.Agent != "") ||
		len(tokenValues(e.agent.Tokens, m.tokens)) > 0 ||
		(e.recap != nil && e.recap.Text != "" && (e.recapping || !e.current))
}

// unusualMode is a permission mode worth saying: anything but the default.
func unusualMode(mode string) bool { return mode != "" && mode != "default" }

// visibleEntries is how many whole entries fit from the offset.
func (m model) visibleEntries() int {
	n, used := 0, 0
	for i := m.offset; i < len(m.order); i++ {
		used += m.headingHeight(i) + m.entryHeight(i)
		if used > m.listHeight()+1 { // the last entry's trailing blank may not fit
			break
		}
		n++
	}
	return n
}

func (m *model) scrollTo() {
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	for m.offset < m.cursor {
		used := 0
		for i := m.offset; i <= m.cursor; i++ {
			used += m.headingHeight(i) + m.entryHeight(i)
		}
		if used <= m.listHeight()+1 {
			break
		}
		m.offset++
	}
	m.offset = max(0, min(m.offset, len(m.order)-1))
}

// entryAt is the entry drawn on screen line y, if any.
func (m model) entryAt(y int) (int, bool) {
	i, _, ok := m.entryLineAt(y)
	return i, ok
}

// entryLineAt is the entry drawn on screen line y, and which of its lines
// that is (0 its title).
func (m model) entryLineAt(y int) (i, row int, ok bool) {
	line := listTop
	for i := m.offset; i < len(m.order); i++ {
		line += m.headingHeight(i) // a stage's heading isn't an entry
		h := m.entryHeight(i)
		if y >= line && y < line+h-1 { // not its trailing blank
			return i, y - line, true
		}
		line += h
		if line >= listTop+m.listHeight() {
			break
		}
	}
	return 0, 0, false
}

// wrap breaks text into lines of at most w cells, at most n of them, the
// last ending in … if the text runs on.
func wrap(text string, w, n int) []string {
	words := strings.Fields(text)
	var lines []string
	cur := ""
	for i, word := range words {
		next := word
		if cur != "" {
			next = cur + " " + word
		}
		if ansi.StringWidth(next) <= w || cur == "" {
			cur = next
			continue
		}
		lines = append(lines, cur)
		cur = word
		if len(lines) == n {
			last := lines[n-1] + " " + strings.Join(words[i:], " ")
			lines[n-1] = shorten(last, w)
			return lines
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	for i, l := range lines {
		lines[i] = shorten(l, w)
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	return lines
}

func shorten(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= n {
		return s
	}
	return strings.TrimRight(ansi.Truncate(s, n-1, ""), " ") + "…"
}

// ago is how long ago t was, briefly: "just now", "4m ago", "2h ago".
func ago(now, t time.Time) string {
	if d := now.Sub(t); d >= time.Minute {
		return duration(d) + " ago"
	}
	return "just now"
}

// ── view ──────────────────────────────────────────────────────────────────────

// View is what Bubble Tea writes to the terminal. Every frame passes through
// screenSafe, whatever path its text took to get there.
func (m model) View() string {
	return screenSafe(m.view())
}

func (m model) view() string {
	if m.width == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(m.viewHeader() + "\n\n" + m.filter.View() + "\n" + m.foundLine() + "\n")
	h := m.listHeight()
	used := 0
	switch {
	case !m.loaded:
		b.WriteString("  " + m.spin.View() + " Loading…\n")
		used++
	case len(m.order) == 0 && len(m.entries) > 0 && m.show != stageAll && m.filter.Value() == "":
		b.WriteString(styleDim.Render("  No agents at this stage.") + "\n")
		used++
	case len(m.order) == 0 && len(m.entries) > 0 && m.seeking:
		b.WriteString(styleDim.Render("  Nothing matches. Searching the agents' conversations… ") + m.spin.View() + "\n")
		used++
	case len(m.order) == 0 && len(m.entries) > 0 && m.foundFor != "" && m.foundFor == m.filter.Value():
		b.WriteString(styleDim.Render("  Nothing matches, in the agents' conversations either.") + "\n")
		used++
	case len(m.order) == 0 && len(m.entries) > 0:
		b.WriteString(styleDim.Render("  Nothing matches.") + "\n")
		used++
	case len(m.order) == 0:
		b.WriteString(styleDim.Render("  No agents running.") + "\n")
		used++
	}
	for i := m.offset; i < len(m.order) && used < h; i++ {
		if m.headed(i) {
			// With the blank under it, when there's room for both.
			for _, l := range []string{m.viewHeading(m.stageAt(i)), ""}[:min(2, h-used)] {
				b.WriteString(l + "\n")
				used++
			}
		}
		for _, l := range m.viewEntry(m.entries[m.order[i]], i == m.cursor) {
			if used == h {
				break
			}
			b.WriteString(l + "\n")
			used++
		}
	}
	for ; used < h; used++ {
		b.WriteString("\n")
	}
	b.WriteString(m.statusLine())
	b.WriteString(m.renderFooter(m.footer()))
	return b.String()
}

// foundLine goes on the line between the filter and the list: that what's
// listed was found in the agents' conversations, no row matching the filter.
func (m model) foundLine() string {
	if len(m.order) == 0 || m.foundFor == "" || m.foundFor != m.filter.Value() || len(m.found) == 0 {
		return ""
	}
	if m.ranked() {
		return styleDim.Render(" No row matches: found in these conversations, the best match first")
	}
	return styleDim.Render(" No row matches: found in these conversations")
}

// markWords is a line in base, with the words in it (whatever their case)
// in hit.
func markWords(line string, words []string, base, hit lipgloss.Style) string {
	low := strings.ToLower(line)
	if len(low) != len(line) {
		return base.Render(line)
	}
	var b strings.Builder
	for len(line) > 0 {
		at, n := -1, 0
		for _, w := range words {
			if i := strings.Index(low, w); i >= 0 && (at < 0 || i < at) {
				at, n = i, len(w)
			}
		}
		if at < 0 {
			b.WriteString(base.Render(line))
			break
		}
		if at > 0 {
			b.WriteString(base.Render(line[:at]))
		}
		b.WriteString(hit.Underline(true).Render(line[at : at+n]))
		line, low = line[at+n:], low[at+n:]
	}
	return b.String()
}

// viewHeader is the stages as tabs, and how many recaps are being written.
func (m model) viewHeader() string {
	recapping := 0
	for _, e := range m.entries {
		if e.recapping {
			recapping++
		}
	}
	line, _ := m.tabBar()
	right := ""
	if recapping > 0 {
		right = m.spin.View() + styleDim.Render(fmt.Sprintf(" recapping %d ", recapping))
		if m.width-lipgloss.Width(line)-lipgloss.Width(right) <= 1 {
			right = ""
		}
	}
	// The machine at the right edge, where it stays: what's recapping comes
	// and goes to its left, without moving it.
	if strip, _ := m.headerVitals(lipgloss.Width(line), lipgloss.Width(right)); strip != "" {
		right += "  " + strip + " "
	}
	if pad := m.width - lipgloss.Width(line) - lipgloss.Width(right); right != "" && pad > 1 {
		line += strings.Repeat(" ", pad) + right
	}
	return line
}

// headerVitals is herdr-vitals' strip for the header, at its right edge,
// with tabs cells of tabs and before cells of what's recapping to its left,
// and where it starts: "" if there's no room, or nothing to draw.
func (m model) headerVitals(tabs, before int) (string, int) {
	strip := m.vitalsStrip(m.width - tabs - before - 3 - 2) // gaps, and a cell at the edge
	if strip == "" {
		return "", 0
	}
	return strip, m.width - 1 - lipgloss.Width(strip)
}

// title is what the row is called: the agent's own terminal title (Claude's
// title for the conversation), else its name, else its folder.
func title(a agentInfo) string {
	for _, t := range []string{a.Title, a.Name, filepath.Base(a.Cwd)} {
		if t = strings.TrimSpace(t); t != "" && t != "." && t != "/" && !strings.EqualFold(t, "claude code") {
			return t
		}
	}
	return a.Agent
}

func (m model) viewEntry(e *entry, selected bool) []string {
	w := m.width
	var meta *sessionMeta
	if e.session != nil {
		meta = &e.session.Meta
	}
	// Right of the title: its space, and when it last did anything.
	var right []string
	if len(m.workspaces) > 1 {
		for _, ws := range m.workspaces {
			if ws.WorkspaceID == e.agent.WorkspaceID && ws.Label != "" {
				right = append(right, shorten(ws.Label, 24))
			}
		}
	}
	// A snoozed agent says when it wakes, in snooze's colour, in place of
	// how long it's been as it is: it's not waiting on you till then.
	wake := ""
	if snoozed(e.agent) {
		wake = snoozedStyle().Render(wakeText(e.agent))
	} else {
		if s := m.inState(e); s != "" {
			right = append(right, s)
		}
		if justWoke(e.agent) {
			wake = styleOK.Render("woke " + strings.TrimSpace(e.agent.Tokens[snoozeWoke]))
		}
	}
	left := " " + agentMark(e.agent.Status, m.spin.View()) + " "
	style := styleTitle
	if e.agent.Status == "working" {
		style = styleWorking.Bold(true)
	}
	rightText := styleDim.Render(strings.Join(right, " · "))
	switch {
	case wake != "" && len(right) > 0:
		rightText += styleDim.Render(" · ") + wake
	case wake != "":
		rightText = wake
	}
	room := max(1, w-lipgloss.Width(left)-lipgloss.Width(rightText)-2)
	lines := []string{fitRow(left, style.Render(shorten(title(e.agent), room)), rightText, w)}
	// A better title than a poor one, right under it (the mouse counts on that).
	if titled(e) {
		l, _, _ := m.suggestionLine(e)
		lines = append(lines, l)
	}

	// What a blocked agent is waiting for: its pending question or request.
	if e.agent.Status == "blocked" && meta != nil && meta.Pending != "" {
		lines = append(lines, "   "+styleBlocked.Render(shorten("? "+meta.Pending, max(1, w-4))))
	}
	// The recap right under the title, where the eye lands; on the selected
	// row in the title's colour, to stand out against the highlight.
	recap := styleText
	if selected {
		recap = styleTitle.UnsetBold()
	}
	body, dim := m.body(e)
	_, found := m.foundIn(e)
	for _, l := range body {
		switch {
		case found:
			l = markWords(l, searchWords(m.filter.Value()), recap, styleTitle)
		case dim:
			l = styleDim.Render(l)
		default:
			l = recap.Render(l)
		}
		lines = append(lines, "   "+l)
	}
	if info := m.details(e, meta); len(info) > 0 {
		lines = append(lines, "   "+shorten(strings.Join(info, styleDim.Render(" · ")), max(1, w-4)))
	}
	// The selected agent's model, mode and last prompt are on the status
	// line instead (about), so selecting a row doesn't change its height.
	if selected {
		for i, l := range lines {
			lines[i] = highlight(l, w)
		}
	}
	return append(lines, "")
}

// suggestionLine is the line under a poor title: a better one, and the
// buttons that give it to the agent or turn it down, with the cells each is
// on (none while it's being renamed, which the line says instead).
func (m model) suggestionLine(e *entry) (line string, rename, ignore [2]int) {
	if e.renaming != "" || e.titling {
		// Dots that come and go: it's happening. A spinner's glyphs are
		// the agent's status, at the start of the row.
		doing := "Finding a title"
		if e.renaming != "" {
			doing = "Renaming to " + e.renaming
		}
		dots := strings.Repeat(".", 1+int(m.now().UnixMilli()/400%3))
		return "   " + styleDim.Render(shorten(doing, max(1, m.width-8))+dots), rename, ignore
	}
	// Its space is renamed too, and the line says so.
	also := ""
	if m.spaceToRename(e) != "" {
		also = " (and its space)"
	}
	t := shorten(suggestion(e), max(1, m.width-11-lipgloss.Width(renameLabel+ignoreLabel+also)))
	x := 5 + lipgloss.Width(t) + lipgloss.Width(also) + 2
	rename = [2]int{x, x + lipgloss.Width(renameLabel)}
	ignore = [2]int{rename[1] + 3, rename[1] + 3 + lipgloss.Width(ignoreLabel)}
	return "   " + styleDim.Render("→ ") + styleLead.Render(t) + styleDim.Render(also) + "  " + styleHintHot.Render(renameLabel) +
		styleDim.Render(" · ") + styleDim.Underline(true).Render(ignoreLabel), rename, ignore
}

// details is the line under a title, each piece in its own colour: branch,
// uncommitted and unpushed work, task progress, the pane's tokens, and how
// current the recap is. Model and mode are the selected row's, in about.
func (m model) details(e *entry, meta *sessionMeta) []string {
	info, _ := m.detailLine(e, meta)
	return info
}

// linkSpan is the cells of a row's line that open another plugin's popup.
type linkSpan struct {
	plugin string
	x0, x1 int
}

// detailLine is details, and the cells its pull request and its issue are
// on, where they can be opened: the pieces are joined by " · ", three cells in.
func (m model) detailLine(e *entry, meta *sessionMeta) (info []string, spans []linkSpan) {
	// The folder's branch, read at the last status change, is the live one;
	// the transcript's is what it was at its last message.
	branch := e.branch
	if branch == "" && meta != nil {
		branch = meta.Branch
	}
	if branch != "" {
		// No branch glyph: ⎇ isn't in common monospace fonts. First, in its
		// own colour, it reads as the branch anyway.
		info = append(info, styleBranch.Render(shorten(branch, 40)))
	}
	if c := changesText(e.changes); c != "" {
		info = append(info, c)
	}
	if meta != nil && meta.TasksTotal > 0 {
		info = append(info, styleTasks.Render(fmt.Sprintf("%d/%d tasks", meta.TasksDone, meta.TasksTotal)))
	}
	if e.agent.Agent != "claude" && e.agent.Agent != "" {
		info = append(info, styleModel.Render(e.agent.Agent))
	}
	for _, t := range shownTokens(e.agent.Tokens, m.tokens) {
		plugin := ""
		for _, p := range []string{githubPlugin, linearPlugin} {
			if m.linked(e, p) && linkToken(e.agent, p) == t.name {
				plugin = p
			}
		}
		text := tokenLink(t.value, plugin != "")
		if t.name == "issue" {
			text = issueText(t.value, e.agent.Tokens["issue_state"], plugin != "")
		}
		if plugin != "" {
			x0 := 3
			for _, piece := range info {
				x0 += lipgloss.Width(piece) + 3
			}
			if x1 := min(x0+lipgloss.Width(text), m.width-1); x1 > x0 {
				spans = append(spans, linkSpan{plugin, x0, x1})
			}
		}
		info = append(info, text)
	}
	switch {
	case e.recap == nil || e.recap.Text == "":
		// None yet (a recap that's only a suggested title isn't one).
	case e.recapping:
		info = append(info, styleDim.Render("recapping…"))
	case !e.current:
		info = append(info, styleDim.Render("recap from "+ago(m.now(), e.recap.At)))
	}
	return info, spans
}

// changesText is a worktree's work in progress: "4 files +120 −30 ↑1 ↓2",
// the counts in the theme's colours; "" when there's none.
func changesText(c gitChanges) string {
	var parts []string
	if c.Files > 0 {
		unit := " files"
		if c.Files == 1 {
			unit = " file"
		}
		parts = append(parts, styleMode.Render(strconv.Itoa(c.Files)+unit))
	}
	if c.Added > 0 {
		parts = append(parts, styleOK.Render("+"+strconv.Itoa(c.Added)))
	}
	if c.Deleted > 0 {
		parts = append(parts, styleErr.Render("−"+strconv.Itoa(c.Deleted)))
	}
	if c.Ahead > 0 {
		parts = append(parts, styleMode.Render("↑"+strconv.Itoa(c.Ahead)))
	}
	if c.Behind > 0 {
		parts = append(parts, styleMode.Render("↓"+strconv.Itoa(c.Behind)))
	}
	return strings.Join(parts, " ")
}

// inStateSince is when the agent entered its status, as far as its
// conversation shows: when it started waiting on you (its pending request),
// when you last prompted it (working), or its last message (done, idle).
func (m model) inStateSince(e *entry) time.Time { return stateSince(e) }

// stateSince is inStateSince, for callers without a model.
func stateSince(e *entry) time.Time {
	if e == nil || e.session == nil {
		return time.Time{}
	}
	meta := e.session.Meta
	switch e.agent.Status {
	case "blocked":
		if !meta.PendingAt.IsZero() {
			return meta.PendingAt
		}
	case "working":
		if !meta.PromptAt.IsZero() {
			return meta.PromptAt
		}
	}
	return meta.Active
}

// inState is the status and how long it's lasted: "waiting 3m", "done 25m".
// An idle agent whose PR gives it another stage (in review, merged) is just
// "for 3h": idle is the stage of the ones with no PR out.
func (m model) inState(e *entry) string {
	since := m.inStateSince(e)
	if since.IsZero() {
		return ""
	}
	label := map[string]string{"blocked": "waiting", "working": "working", "done": "done", "idle": "idle"}[e.agent.Status]
	if label == "" {
		return ""
	}
	if e.agent.Status == "idle" && stageOf(e) != stageIdle {
		label = "for"
	}
	return label + " " + duration(m.now().Sub(since))
}

// duration is a span, briefly: "<1m", "4m", "2h", "3d".
func duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// tokenValues are a pane's tokens to show, as values: the ones named in
// config.json in that order, or else all of them by name. herdr-github says
// a PR at several lengths, and the fullest there is enough: prs (the PR with
// its state and checks, and any others the agent opened) for pr and the pr_*
// details, or else pr for the details.
func tokenValues(tokens map[string]string, only []string) []string {
	var vals []string
	for _, t := range shownTokens(tokens, only) {
		vals = append(vals, t.value)
	}
	return vals
}

// pastPRs is herdr-github's token for the PRs an agent opened that are since
// merged or closed ("#1155 #1149"): to find the agent by, not to show, unless
// config.json's tokens name it.
const pastPRs = "prs_past"

// shownToken is one of them, with the name it's reported under.
type shownToken struct{ name, value string }

func shownTokens(tokens map[string]string, only []string) []shownToken {
	var names []string
	if len(only) > 0 {
		names = only
	} else {
		pr, prs, issue := tokens["pr"] != "", tokens["prs"] != "", tokens["issue"] != ""
		for k := range tokens {
			if (k == "pr" && prs) || (strings.HasPrefix(k, "pr_") && (pr || prs)) || (strings.HasPrefix(k, "issue_") && issue) ||
				k == pastPRs || k == snoozeMark || k == snoozeBadge || k == snoozeWoke || k == snoozeWokeBadge {
				continue
			}
			names = append(names, k)
		}
		sort.Strings(names)
	}
	var vals []shownToken
	seen := map[string]bool{}
	for _, k := range names {
		if v := strings.TrimSpace(tokens[k]); v != "" && !seen[v] {
			seen[v] = true
			vals = append(vals, shownToken{k, shorten(v, 30)})
		}
	}
	return vals
}

// fitRow lays out left + title + right-aligned meta in exactly w cells,
// truncating the title when space runs out.
func fitRow(left, title, right string, w int) string {
	lw, rw := lipgloss.Width(left), lipgloss.Width(right)
	room := w - lw - rw - 2
	if room < 8 {
		right, rw = "", 0
		room = w - lw - 1
	}
	title = shorten(title, max(1, room))
	pad := max(1, w-lw-lipgloss.Width(title)-rw-1)
	return left + title + strings.Repeat(" ", pad) + right
}

// highlight gives a whole line the selection background, w cells wide. The
// line's own coloured pieces each end in a style reset, which would also end
// the background, so it's switched back on after every one.
func highlight(line string, w int) string {
	on := styleSelected.Render("x")
	on = on[:strings.Index(on, "x")] // the escape that turns the background on
	if on != "" {
		line = strings.ReplaceAll(line, "\x1b[0m", "\x1b[0m"+on)
	}
	return styleSelected.Width(w).Render(line)
}

// statusLine is the one line above the footer: the last error, or a note.
func (m model) statusLine() string {
	if m.replying {
		name := "agent"
		if e := m.entries[m.replyTo]; e != nil {
			name = shorten(title(e.agent), 30)
		}
		return " " + styleTabOn.Render("Reply to "+name+":") + styleDim.Render("  alt+enter new line") + "\n" +
			m.replyText.View() + "\n"
	}
	switch {
	case m.err != "":
		return " " + styleErr.Render(shorten(clean(m.err, false), max(10, m.width-2))) + "\n"
	case m.flash != "":
		return " " + styleDim.Render(shorten(clean(m.flash, false), max(10, m.width-2))) + "\n"
	}
	return m.about() + "\n"
}

// about is the selected agent's last prompt, with its model and (an
// unusual) mode on the right, for the status line.
func (m model) about() string {
	if m.cursor >= len(m.order) {
		return ""
	}
	e := m.entries[m.order[m.cursor]]
	if e == nil || e.session == nil {
		return ""
	}
	meta := e.session.Meta
	var right []string
	if meta.Model != "" {
		right = append(right, styleModel.Render(shortModel(meta.Model)))
	}
	if unusualMode(meta.Mode) {
		right = append(right, styleMode.Render(meta.Mode))
	}
	rightText := strings.Join(right, styleDim.Render(" · "))
	if meta.LastPrompt == "" {
		if rightText == "" {
			return ""
		}
		return strings.Repeat(" ", max(1, m.width-lipgloss.Width(rightText)-1)) + rightText
	}
	return fitRow(" ", styleDim.Italic(true).Render("› "+meta.LastPrompt), rightText, m.width)
}

func (m model) footer() []hint {
	if m.replying {
		return []hint{{"enter send", "enter", hintAct}, {"esc cancel", "esc", hintQuiet}}
	}
	esc := "esc close"
	switch {
	case m.filter.Value() != "":
		esc = "esc clear"
	case m.show != stageAll:
		esc = "esc all"
	}
	// By kind, so the colours sit together: go, act, view, leave.
	hs := []hint{{"enter go to agent", "enter", hintGo}, {"tab reply", "tab", hintAct}}
	// ^s only with herdr-snooze there to do it.
	if _, ok := m.links[snoozePlugin]; ok && m.selected() != nil {
		if snoozed(m.selected().agent) {
			hs = append(hs, hint{"^w wake", "ctrl+w", hintAct})
		}
		hs = append(hs, hint{"^s snooze", "ctrl+s", hintAct})
	}
	// ^r takes the title on offer, or with none asks for one.
	if e := m.selected(); e != nil && e.renaming == "" && suggestion(e) != "" {
		hs = append(hs, hint{"^r rename", "ctrl+r", hintAct}, hint{"^x ignore", "ctrl+x", hintView})
	} else {
		hs = append(hs, hint{"^r suggest title", "ctrl+r", hintView})
	}
	if m.linked(m.selected(), githubPlugin) {
		hs = append(hs, hint{"^g pull request", "ctrl+g", hintView})
	}
	if m.linked(m.selected(), linearPlugin) {
		hs = append(hs, hint{"^l issue", "ctrl+l", hintView})
	}
	return append(hs, hint{"←→ stage", "right", hintView}, hint{esc, "esc", hintQuiet})
}

func runPicker(ctx context.Context, cfg config, demo bool) error {
	// Ask the terminal for its background now: once the program owns stdin,
	// the reply would arrive as stray input.
	if cfg.Theme != "dark" && cfg.Theme != "light" {
		cfg.Theme = "light"
		if lipgloss.HasDarkBackground() {
			cfg.Theme = "dark"
		}
	}
	darkTerminal = cfg.Theme == "dark"
	useTheme(pickerTheme(darkTerminal))
	if !demo {
		defer notePopup()()
	}
	var src source = liveSource{cfg}
	if demo {
		src = newDemoSource()
	}
	m := newModel(ctx, src)
	m.tokens = cfg.Tokens
	if !demo {
		m.startOn = os.Getenv(selectEnv)
	}
	// WithContext: a SIGTERM (a newer open replacing this popup) ends it
	// cleanly, restoring the terminal.
	_, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion(), tea.WithContext(ctx)).Run()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if errors.Is(err, tea.ErrProgramKilled) {
		return nil
	}
	return err
}

// debugList prints the rows as the popup would find them, without drawing
// it: for checking what herdr and Claude report.
func debugList(cfg config) error {
	src := liveSource{cfg}
	agents, _, err := src.agents()
	if err != nil {
		return err
	}
	for _, a := range agents {
		fmt.Printf("%s  %-8s %-7s %s\n", a.PaneID, a.Status, a.Agent, title(a))
		if !src.capable(a) {
			continue
		}
		s, err := src.session(context.Background(), a)
		if err != nil {
			fmt.Println("    session:", err)
			continue
		}
		fmt.Printf("    session %s  source %s  config %s\n    transcript %s\n", s.ID, s.Agent, s.ConfigDir, s.Transcript)
		mt := s.Meta
		c := readChanges(a.Cwd)
		fmt.Printf("    branch %q (folder %q)  model %s  mode %q  tasks %d/%d  changes %+v\n",
			mt.Branch, gitBranch(a.Cwd), mt.Model, mt.Mode, mt.TasksDone, mt.TasksTotal, c)
		fmt.Printf("    active %s  prompted %s  pending %q\n    last prompt %q\n",
			mt.Active.Format(time.RFC3339), mt.PromptAt.Format(time.RFC3339), mt.Pending, shorten(mt.LastPrompt, 80))
		if r, current := src.cached(s); r != nil {
			fmt.Printf("    recap (%s, current=%v): %s\n", r.At.Format(time.RFC3339), current, r.Text)
		}
	}
	fmt.Fprintln(os.Stderr, "state:", stateDir())
	return nil
}
