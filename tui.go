package main

// Full-screen terminal interface: a scrolling transcript, pickers, and one
// input line.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type (
	sayMsg    string
	deltaMsg  string
	thinkMsg  string
	tickMsg   struct{} // redraws the clock and spinner
	statusMsg string
	usageMsg  struct {
		in, out int
		cost    string // total so far, "" if unknown
		cached  int    // part of in read from the prompt cache
	}
	sideUsageMsg usageMsg // a call outside the conversation, which does not fill its context
	windowMsg    struct {
		model string
		size  int
	}
	doneMsg   struct{ err error }
	resultMsg struct {
		res  Result
		line string
	}
	questionMsg struct {
		q     Question
		reply chan string // "" is no answer
	}
	pasteMsg struct {
		path string
		err  error
		key  bool // by Ctrl-V, which otherwise pastes text
	}
	askMsg struct {
		tool, reason string
		input        json.RawMessage
		reply        chan bool
	}
)

var (
	youStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	dimStyle   = lipgloss.NewStyle().Faint(true)
	askStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3"))
	thinkStyle = lipgloss.NewStyle().Faint(true).Italic(true)
	selStyle   = lipgloss.NewStyle().Reverse(true)
)

const (
	popupRows = 10
	spinner   = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"
)

var answers = []string{"No", "Yes, this once", "Always this session"}

type entry struct {
	style    lipgloss.Style
	text     string
	thinking bool   // reasoning, which Ctrl-T hides
	drawn    string // text wrapped to the current width; "" means redraw
}

type picker struct {
	menu   *Menu
	filter string
	cursor int
}

// matches are the entries that contain every word of the filter.
func (p *picker) matches() []Item {
	var out []Item
next:
	for _, it := range p.menu.Items {
		for _, word := range strings.Fields(strings.ToLower(p.filter)) {
			if !strings.Contains(strings.ToLower(it.Label+" "+it.Detail), word) {
				continue next
			}
		}
		out = append(out, it)
	}
	if len(out) == 0 && p.menu.Custom != "" && p.filter != "" {
		out = []Item{{Label: "use " + p.filter, Run: p.menu.Custom + p.filter}}
	}
	return out
}

type tui struct {
	width, height int
	input         textinput.Model
	view          viewport.Model
	log           []entry
	live          string // "text" or "thinking" while the last entry is streaming
	ready         bool
	last          time.Time          // when the last message was sent or received
	cancel        context.CancelFunc // set while a turn or command is running
	ask           *askMsg            // set while waiting for approval
	question      *questionMsg       // set while waiting for an answer
	chosen        map[int]bool       // options ticked, when several may be
	choice        int                // highlighted answer
	draft         string             // input set aside during an approval
	always        map[string]bool
	menu          *picker
	hint          int // highlighted command completion
	showThinking  bool
	frame         int
	inTokens      int            // input tokens of every request so far
	cost          string         // of every request so far
	cached        int            // the part of inTokens read from the cache
	outTokens     int            // output tokens, likewise
	used          int            // how much of the context the last request filled
	model         string         // provider/model in use
	windows       map[string]int // context window per model, 0 if unknown
	title         string         // model and effort, refreshed when idle
	commands      []Item

	refresh func() (title string, commands []Item)
	window  func() (model string, lookup func() int) // if set
	start   func(ctx context.Context, text string)   // runs one turn, then sends doneMsg
	command func(ctx context.Context, line string) Result
	replay  func() []entry // the current conversation
	allow   func(tool string)
	paste   func() (string, error) // saves the clipboard's image; may be nil
}

func (m *tui) add(style lipgloss.Style, text string) { m.push(entry{style: style, text: clean(text)}) }

func (m *tui) push(e entry) {
	follow := !m.ready || m.view.AtBottom()
	m.log, m.live = append(m.log, e), ""
	m.render()
	if follow {
		m.view.GotoBottom()
	}
}

// stream appends to the reply or reasoning being written; "" ends it.
func (m *tui) stream(kind, s string) {
	if s == "" {
		m.live = ""
		return
	}
	if m.live != kind {
		e := entry{style: lipgloss.NewStyle(), text: clean(s)}
		if kind == "thinking" {
			e.style, e.thinking = thinkStyle, true
		}
		m.push(e)
		m.live = kind
		return
	}
	follow := m.view.AtBottom()
	e := &m.log[len(m.log)-1]
	e.text, e.drawn = e.text+clean(s), ""
	m.render()
	if follow {
		m.view.GotoBottom()
	}
}

// render wraps the transcript to the current width.
func (m *tui) render() {
	var parts []string
	for i := range m.log {
		e := &m.log[i]
		if e.thinking && !m.showThinking {
			continue
		}
		if e.drawn == "" {
			e.drawn = e.style.Width(m.view.Width).Render(strings.ReplaceAll(e.text, "\t", "    "))
		}
		parts = append(parts, e.drawn)
	}
	m.view.SetContent(strings.Join(parts, "\n\n"))
}

func (m *tui) Init() tea.Cmd { return tea.Batch(textinput.Blink, tick(), m.findWindow()) }

// findWindow asks, once per model and in the background, how big its context is.
func (m *tui) findWindow() tea.Cmd {
	if m.window == nil {
		return nil
	}
	model, lookup := m.window()
	m.model = model
	if _, asked := m.windows[model]; asked {
		return nil
	}
	if m.windows == nil {
		m.windows = map[string]int{}
	}
	m.windows[model] = 0
	return func() tea.Msg { return windowMsg{model, lookup()} }
}

// usage is the token part of the status line.
func (m *tui) usage() string {
	s := " | in " + thousands(m.inTokens)
	if m.cached > 0 {
		s += " (" + thousands(m.cached) + " cached)"
	}
	s += " out " + thousands(m.outTokens)
	if m.cost != "" {
		s += " | " + m.cost
	}
	switch size := m.windows[m.model]; {
	case size > 0:
		s += fmt.Sprintf(" | ctx %d%% of %s", (m.used*100+size/2)/size, thousands(size))
	case m.used > 0:
		s += " | ctx " + thousands(m.used)
	}
	return s
}

func tick() tea.Cmd {
	return tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

// ago is a short age, such as "12s", "5m" or "2h 3m".
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

func thousands(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 999_950: // above this, "k" would round up to 1000.0k
		return strings.Replace(fmt.Sprintf("%.1fk", float64(n)/1000), ".0k", "k", 1)
	}
	return strings.Replace(fmt.Sprintf("%.1fM", float64(n)/1_000_000), ".0M", "M", 1)
}

func (m *tui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	follow := !m.ready || m.view.AtBottom()
	cmd := m.update(msg)
	if m.ready { // the popup takes its room from the transcript
		m.view.Height = max(m.height-2-len(m.popup()), 1)
		if follow {
			m.view.GotoBottom()
		}
	}
	return m, cmd
}

func (m *tui) update(msg tea.Msg) tea.Cmd {
	switch msg.(type) {
	case sayMsg, deltaMsg, thinkMsg, statusMsg, askMsg, questionMsg, doneMsg:
		m.last = time.Now()
	}
	switch msg := msg.(type) {
	case tickMsg:
		m.frame++
		return tick()
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.view.Width, m.view.Height = msg.Width, max(msg.Height-2, 1)
		m.input.Width = max(msg.Width-3, 1)
		m.ready = true
		for i := range m.log {
			m.log[i].drawn = ""
		}
		m.render()
	case sayMsg:
		m.add(lipgloss.NewStyle(), string(msg))
	case deltaMsg:
		m.stream("text", string(msg))
	case thinkMsg:
		m.stream("thinking", string(msg))
	case statusMsg:
		m.add(dimStyle, "· "+string(msg))
	case usageMsg:
		m.inTokens, m.outTokens = m.inTokens+msg.in, m.outTokens+msg.out
		m.used, m.cost, m.cached = msg.in+msg.out, msg.cost, m.cached+msg.cached
	case sideUsageMsg:
		m.inTokens, m.outTokens, m.cost = m.inTokens+msg.in, m.outTokens+msg.out, msg.cost
		m.cached += msg.cached
	case windowMsg:
		m.windows[msg.model] = msg.size
	case doneMsg:
		m.cancel, m.ask, m.question = nil, nil, nil
		if m.refresh != nil { // plan mode may have been left
			m.title, m.commands = m.refresh()
		}
		if errors.Is(msg.err, context.Canceled) {
			m.add(dimStyle, "(stopped)")
		} else if msg.err != nil {
			m.add(askStyle, "error: "+msg.err.Error())
		}
	case resultMsg:
		return m.result(msg)
	case questionMsg:
		m.question, m.draft, m.choice, m.chosen, m.menu = &msg, m.input.Value(), 0, map[int]bool{}, nil
		m.input.SetValue("")
		m.add(askStyle, msg.q.Text)
		m.view.GotoBottom()
	case pasteMsg:
		switch {
		case msg.err == nil:
			value := strings.TrimRight(m.input.Value(), " ")
			m.input.SetValue(strings.TrimLeft(value+` @"`+msg.path+`" `, " "))
			m.input.CursorEnd()
		case msg.key: // no image: paste text, as Ctrl-V does
			return textinput.Paste
		default:
			m.add(dimStyle, msg.err.Error())
		}
	case askMsg:
		if m.always[msg.tool] && msg.tool != exitPlan {
			msg.reply <- true
			return nil
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, msg.input, "  ", "  ") != nil {
			msg.reply <- false
			return nil
		}
		// Start from an empty line, so text already being typed cannot approve.
		m.ask, m.draft, m.choice, m.menu = &msg, m.input.Value(), 0, nil
		m.input.SetValue("")
		if plan := planText(msg.tool, msg.input); plan != "" {
			m.add(askStyle, "The plan:")
			m.add(lipgloss.NewStyle(), plan)
		} else {
			m.add(askStyle, fmt.Sprintf("%s wants to run (%s):\n  %s", msg.tool, msg.reason, pretty.String()))
		}
		m.view.GotoBottom()
	case tea.KeyMsg:
		return m.key(msg)
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return cmd
	}
	return nil
}

func (m *tui) key(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "ctrl+c":
		if m.menu != nil {
			m.menu = nil
			return nil
		}
		if m.cancel == nil {
			return tea.Quit
		}
		m.cancel()
		if m.question != nil {
			m.reply("")
		}
		if m.ask != nil {
			m.answer("n")
		}
		return nil
	case "pgup", "pgdown":
		var cmd tea.Cmd
		m.view, cmd = m.view.Update(msg)
		return cmd
	case "ctrl+t":
		m.toggleThinking()
		return nil
	}
	if m.ask != nil {
		return m.askKey(msg)
	}
	if m.question != nil {
		return m.questionKey(msg)
	}
	if m.menu != nil {
		return m.menuKey(msg)
	}
	hints := m.hints()
	switch msg.String() {
	case "ctrl+v":
		if m.paste != nil {
			return m.pasteCmd(true)
		}
	case "shift+tab":
		if m.cancel == nil {
			return m.run("/effort")
		}
		return nil
	case "up", "down":
		if len(hints) > 0 {
			step := map[string]int{"up": -1, "down": 1}[msg.String()]
			m.hint = (m.hint + step + len(hints)) % len(hints)
		}
		return nil
	case "tab":
		if len(hints) > 0 {
			m.input.SetValue(hints[min(m.hint, len(hints)-1)].Label + " ")
			m.input.CursorEnd()
		}
		return nil
	case "esc":
		m.input.SetValue("")
		return nil
	case "enter":
		if len(hints) > 0 { // run the highlighted command
			m.input.SetValue(hints[min(m.hint, len(hints)-1)].Label)
		}
		return m.submit()
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != before {
		m.hint = 0
	}
	return cmd
}

// hints are the commands that complete what is being typed.
func (m *tui) hints() (out []Item) {
	v := m.input.Value()
	if m.ask != nil || m.menu != nil || !strings.HasPrefix(v, "/") || strings.Contains(v, " ") {
		return nil
	}
	for _, c := range m.commands {
		if strings.HasPrefix(c.Label, v) {
			out = append(out, c)
		}
	}
	return out
}

func (m *tui) menuKey(msg tea.KeyMsg) tea.Cmd {
	p := m.menu
	items := p.matches()
	p.cursor = max(min(p.cursor, len(items)-1), 0)
	switch msg.Type {
	case tea.KeyEsc:
		m.menu = nil
	case tea.KeyUp:
		if len(items) > 0 {
			p.cursor = (p.cursor + len(items) - 1) % len(items)
		}
	case tea.KeyDown, tea.KeyTab:
		if len(items) > 0 {
			p.cursor = (p.cursor + 1) % len(items)
		}
	case tea.KeyBackspace:
		if r := []rune(p.filter); len(r) > 0 {
			p.filter, p.cursor = string(r[:len(r)-1]), 0
		}
	case tea.KeyRunes:
		p.filter, p.cursor = p.filter+string(msg.Runes), 0
	case tea.KeySpace:
		if !p.menu.Toggle {
			p.filter, p.cursor = p.filter+" ", 0
		} else if len(items) > 0 && m.cancel == nil {
			return m.run(items[p.cursor].Run)
		}
	case tea.KeyEnter:
		if p.menu.Toggle {
			m.menu = nil
		} else if len(items) > 0 && m.cancel == nil {
			m.menu = nil
			return m.run(items[p.cursor].Run)
		}
	}
	return nil
}

// askKey: the typed line is the answer, as before; with nothing typed, the
// arrows pick one, starting on No.
func (m *tui) askKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "up", "left":
		m.choice = (m.choice + len(answers) - 1) % len(answers)
	case "down", "right", "tab":
		m.choice = (m.choice + 1) % len(answers)
	case "esc":
		m.answer("n")
	case "enter":
		if v := m.input.Value(); v != "" {
			m.answer(v)
		} else {
			m.answer([]string{"n", "y", "a"}[m.choice])
		}
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return cmd
	}
	return nil
}

func (m *tui) answer(s string) {
	ok := false
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "y", "yes":
		ok = true
	case "a", "always":
		ok, m.always[m.ask.tool] = true, true
		if m.allow != nil { // so that background tasks have it too
			m.allow(m.ask.tool)
		}
	}
	m.ask.reply <- ok
	m.ask = nil
	m.input.SetValue(m.draft)
	if ok {
		m.add(dimStyle, "allowed")
	} else {
		m.add(dimStyle, "declined")
	}
}

func (m *tui) pasteCmd(key bool) tea.Cmd {
	paste := m.paste
	return func() tea.Msg {
		path, err := paste()
		return pasteMsg{path, err, key}
	}
}

// questionKey: the arrows pick an option, Space ticks when several may be, and
// typed text is an answer of your own.
func (m *tui) questionKey(msg tea.KeyMsg) tea.Cmd {
	q, n := m.question.q, len(m.question.q.Options)
	switch key := msg.String(); {
	case key == "esc":
		m.reply("")
	case key == "up" && n > 0:
		m.choice = (m.choice + n - 1) % n
	case (key == "down" || key == "tab") && n > 0:
		m.choice = (m.choice + 1) % n
	case msg.Type == tea.KeySpace && q.Multiple && m.input.Value() == "":
		m.chosen[m.choice] = !m.chosen[m.choice]
	case key == "enter":
		answer := picked(q, strings.TrimSpace(m.input.Value()))
		if answer == "" && n > 0 {
			var ticked []string
			for i, o := range q.Options {
				if m.chosen[i] {
					ticked = append(ticked, o)
				}
			}
			if len(ticked) == 0 {
				ticked = []string{q.Options[m.choice]}
			}
			answer = strings.Join(ticked, ", ")
		}
		if answer != "" {
			m.reply(answer)
		}
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return cmd
	}
	return nil
}

func (m *tui) reply(answer string) {
	m.question.reply <- answer
	m.question = nil
	m.input.SetValue(m.draft)
	if answer == "" {
		answer = "(no answer)"
	}
	m.add(youStyle, "> "+answer)
}

func (m *tui) toggleThinking() {
	m.showThinking = !m.showThinking
	for i := range m.log {
		m.log[i].drawn = ""
	}
	m.render()
}

// run starts a command off the UI loop, as it may talk to a slow plugin.
func (m *tui) run(line string) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	command := m.command
	return func() tea.Msg {
		defer cancel()
		return resultMsg{command(ctx, line), line}
	}
}

func (m *tui) result(msg resultMsg) tea.Cmd {
	m.cancel = nil
	m.title, m.commands = m.refresh()
	r := msg.res
	if r.Quit {
		return tea.Quit
	}
	if r.Reset {
		m.log, m.live, m.inTokens, m.outTokens, m.used, m.cost = m.replay(), "", 0, 0, 0, ""
		m.cached = 0
		m.render()
		m.view.GotoBottom()
	}
	switch {
	case r.Menu != nil && r.Menu.Toggle && m.menu != nil && m.menu.menu.Title == r.Menu.Title:
		m.menu.menu = r.Menu // same menu, new state: keep the place
	case r.Menu != nil && len(r.Menu.Items)+len(r.Menu.Custom) > 0:
		m.menu = &picker{menu: r.Menu}
		for i, it := range r.Menu.Items {
			if it.On && !r.Menu.Toggle {
				m.menu.cursor = i
			}
		}
	case r.Out != "":
		m.add(dimStyle, r.Out)
	}
	return m.findWindow() // the model may have changed
}

func (m *tui) submit() tea.Cmd {
	line := strings.TrimSpace(m.input.Value())
	if line == "" || m.cancel != nil { // keep the text until the turn ends
		return nil
	}
	m.input.SetValue("")
	m.hint = 0
	if line == "/thinking" {
		m.toggleThinking()
		m.add(dimStyle, map[bool]string{true: "showing reasoning", false: "hiding reasoning"}[m.showThinking])
		return nil
	}
	if line == "/paste" && m.paste != nil {
		return m.pasteCmd(false)
	}
	m.add(youStyle, "> "+line)
	m.view.GotoBottom()
	if strings.HasPrefix(line, "/") {
		return m.run(line)
	}
	m.last = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.start(ctx, line)
	return nil
}

// popup is what sits between the transcript and the status line.
func (m *tui) popup() []string {
	var rows []string
	row := func(text string, selected bool) {
		style := lipgloss.NewStyle()
		if selected {
			style = selStyle
		}
		rows = append(rows, style.MaxWidth(m.width).Render(text))
	}
	// window shows the part of a long list around the cursor.
	window := func(items []Item, cursor int, mark func(Item) string) {
		n := min(popupRows, max(m.height-5, 1))
		first := max(min(cursor-n/2, len(items)-n), 0)
		for i := first; i < min(first+n, len(items)); i++ {
			row(fmt.Sprintf(" %s%-28s %s", mark(items[i]), clean(items[i].Label), clean(items[i].Detail)), i == cursor)
		}
		if len(items) > n {
			rows = append(rows, dimStyle.Render(fmt.Sprintf(" %d of %d", cursor+1, len(items))))
		}
	}
	switch {
	case m.question != nil:
		q := m.question.q
		keys := "arrows, then Enter · or type an answer · Esc declines"
		if q.Multiple {
			keys = "Space ticks, Enter sends · or type an answer · Esc declines"
		}
		rows = append(rows, askStyle.MaxWidth(m.width).Render(keys))
		var items []Item
		for i, o := range q.Options {
			items = append(items, Item{Label: o, On: m.chosen[i]})
		}
		window(items, m.choice, func(it Item) string {
			switch {
			case !q.Multiple:
				return ""
			case it.On:
				return "[x] "
			}
			return "[ ] "
		})
	case m.ask != nil:
		selected := m.choice
		switch strings.ToLower(strings.TrimSpace(m.input.Value())) {
		case "":
		case "y", "yes":
			selected = 1
		case "a", "always":
			selected = 2
		default:
			selected = 0
		}
		rows = append(rows, askStyle.MaxWidth(m.width).Render("Allow "+m.ask.tool+"?  arrows or y / a / n, then Enter"))
		for i, a := range answers {
			row("  "+a+"  ", i == selected)
		}
	case m.menu != nil:
		keys := "Enter picks · Esc closes"
		if m.menu.menu.Toggle {
			keys = "Space toggles · Esc closes"
		}
		head := m.menu.menu.Title + " · " + keys
		if m.menu.filter != "" {
			head = m.menu.menu.Title + " · filter: " + m.menu.filter
		}
		rows = append(rows, askStyle.MaxWidth(m.width).Render(head))
		items := m.menu.matches()
		window(items, max(min(m.menu.cursor, len(items)-1), 0), func(it Item) string {
			switch {
			case m.menu.menu.Toggle && it.On:
				return "[x] "
			case m.menu.menu.Toggle:
				return "[ ] "
			case it.On:
				return "● "
			}
			return "  "
		})
	default:
		if hints := m.hints(); len(hints) > 0 {
			window(hints, min(m.hint, len(hints)-1), func(Item) string { return "" })
		}
	}
	if extra := len(rows) - max(m.height-3, 0); extra > 0 {
		rows = rows[:len(rows)-extra]
	}
	return rows
}

func (m *tui) View() string {
	if !m.ready {
		return ""
	}
	// The age goes early, so a narrow window does not cut it off.
	age := ""
	if !m.last.IsZero() {
		age = " | " + ago(time.Since(m.last)) + " ago"
	}
	tokens := m.usage()
	status := m.title + tokens + age + " | /help"
	if m.question != nil {
		status = "waiting for your answer" + age + " | Ctrl-C stop"
	} else if m.ask != nil {
		status = "waiting for your approval" + age + " | Ctrl-C stop"
	} else if m.cancel != nil {
		s := []rune(spinner)
		status = string(s[m.frame%len(s)]) + " working... " + m.title + tokens + " | Ctrl-C stop"
	}
	out := m.view.View() + "\n"
	for _, row := range m.popup() {
		out += row + "\n"
	}
	return out + dimStyle.MaxWidth(m.view.Width).Render(status) + "\n" + m.input.View()
}

// transcript turns a saved conversation into entries.
func transcript(msgs []Message) (out []entry) {
	for _, msg := range msgs {
		for _, b := range msg.Content {
			if isMedia(b) {
				out = append(out, entry{style: dimStyle, text: "[" + b.Type + "]"})
			} else if b.Type == "text" && msg.Role == "user" {
				if strings.HasPrefix(b.Text, note) {
					continue
				}
				out = append(out, entry{style: youStyle, text: clean("> " + b.Text)})
			} else if b.Type == "text" {
				out = append(out, entry{style: lipgloss.NewStyle(), text: clean(b.Text)})
			}
		}
	}
	return out
}

func newViewport() viewport.Model { return viewport.New(80, 20) }

func newInput() textinput.Model {
	input := textinput.New()
	input.Focus()
	input.Placeholder = "Ask something, or type / for commands"
	return input
}

// runTUI takes over the agent's callbacks and runs until the user quits.
func runTUI(app *App, opts ...tea.ProgramOption) error {
	a := app.Agent
	m := &tui{input: newInput(), view: newViewport(), always: map[string]bool{}, showThinking: true,
		command: app.Command,
		replay:  func() []entry { return transcript(a.Session.Messages) },
		refresh: func() (string, []Item) {
			title := fmt.Sprintf("%s/%s | effort %s", app.Model.provider, app.Model.model, app.effortName())
			if a.Planning() {
				title = "PLAN MODE | " + title
			}
			return title, app.CommandList()
		}}
	m.window = func() (string, func() int) {
		return app.Model.provider + "/" + app.Model.model, app.contextWindow()
	}
	m.allow = a.Allow
	m.paste = func() (string, error) { return pasteImage(filepath.Join(app.stateDir, "pasted")) }
	m.title, m.commands = m.refresh()
	m.log = m.replay()
	if app.notice != "" {
		m.add(dimStyle, app.notice)
	}

	// A resumed session was last written when its last message was added.
	if info, err := os.Stat(a.Session.Path); err == nil && len(a.Session.Messages) > 0 {
		m.last = info.ModTime()
	}

	p := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithAltScreen()}, opts...)...)
	quit, stop := context.WithCancel(context.Background())
	running := make(chan struct{}, 1) // holds a token while a turn runs
	var turn context.Context
	a.Say = func(s string) { p.Send(sayMsg(s)) }
	a.Delta = func(s string) { p.Send(deltaMsg(s)) }
	a.Status = func(s string) { p.Send(statusMsg(s)) }
	a.Usage = func(in, out, cached int, side bool) {
		if side {
			p.Send(sideUsageMsg{in, out, a.Spent.String(), cached})
		} else {
			p.Send(usageMsg{in, out, a.Spent.String(), cached})
		}
	}
	think := func(s string) { p.Send(thinkMsg(s)) }
	a.Question = func(q Question) (string, bool) {
		reply := make(chan string, 1)
		p.Send(questionMsg{q, reply})
		select {
		case answer := <-reply:
			return answer, answer != ""
		case <-turn.Done():
			return "", false
		}
	}
	a.Ask = func(tool, reason string, in json.RawMessage) bool {
		reply := make(chan bool, 1)
		p.Send(askMsg{tool, reason, in, reply})
		select {
		case ok := <-reply:
			return ok
		case <-turn.Done():
			return false
		}
	}
	m.start = func(ctx context.Context, text string) {
		ctx, cancel := context.WithCancel(ctx)
		context.AfterFunc(quit, cancel)
		// Read here, on the UI loop: asking for reasoning costs nothing extra
		// to see, so only ask when it is shown.
		show := m.showThinking
		go func() {
			running <- struct{}{}
			turn = ctx
			a.Think = nil
			if show {
				a.Think = think
			}
			err := a.Run(ctx, text)
			cancel()
			<-running
			p.Send(doneMsg{err})
		}()
	}

	_, err := p.Run()
	// Let a running turn finish cancelling before the plugins are stopped.
	stop()
	running <- struct{}{}
	return err
}
