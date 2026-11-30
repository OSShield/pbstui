package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	styleSel    = lipgloss.NewStyle().Reverse(true)
	styleDim    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleMark   = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	styleErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	styleStatus = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	styleAccent = lipgloss.NewStyle().Foreground(lipgloss.Color("208")).Bold(true) // the icon's cursor
)

// brand is the inline mark: the icon's chevron and cursor, then the name.
func brand() string {
	return styleTitle.Render("<") + styleAccent.Render("_") + styleTitle.Render(" pbstui")
}

// logoArt is the app icon (packaging/icon.svg) in block characters, one █
// pair per grid square; "######" marks the cursor.
const logoArt = `╭────────────────────╮
│                    │
│      ██            │
│    ██              │
│  ██                │
│    ██              │
│      ██  ######    │
│                    │
╰────────────────────╯`

// logo renders logoArt on the icon's dark tile, so it reads on light and
// dark terminals alike.
func logo() string {
	tile := lipgloss.NewStyle().Background(lipgloss.Color("#16181D")).Foreground(lipgloss.Color("#F2F0EA"))
	cursor := tile.Foreground(lipgloss.Color("208"))
	var lines []string
	for _, l := range strings.Split(logoArt, "\n") {
		before, after, ok := strings.Cut(l, "######")
		if ok {
			lines = append(lines, tile.Render(before)+cursor.Render("██████")+tile.Render(after))
		} else {
			lines = append(lines, tile.Render(l))
		}
	}
	return strings.Join(lines, "\n")
}

// screen is one level of the UI stack.
type screen interface {
	title() string
	help() string
	update(a *app, msg tea.Msg) tea.Cmd
	view(a *app) string
}

// closer is implemented by screens holding resources, released on pop.
type closer interface{ close() }

// doMsg carries the result of background work back to the UI goroutine,
// where it is applied.
type doMsg func(a *app) tea.Cmd

type errMsg struct{ err error }

type app struct {
	cfgPath string
	cfg     *Config
	conn    *conn // nil until connected
	stack   []screen
	w, h    int
	status  string
	isErr   bool
	busy    string
}

func newApp(cfgPath string, cfg *Config) *app {
	a := &app{cfgPath: cfgPath, cfg: cfg}
	a.stack = []screen{newProfilesScreen(a)}
	return a
}

func (a *app) Init() tea.Cmd {
	if !keyringOK() && vaultExists() {
		return vaultForm(a, func(*app) tea.Cmd { return nil })
	}
	return nil
}

func (a *app) top() screen { return a.stack[len(a.stack)-1] }

func (a *app) push(s screen) tea.Cmd {
	a.stack = append(a.stack, s)
	if f, ok := s.(*formScreen); ok {
		return f.focusCmd()
	}
	return nil
}

func (a *app) pop() {
	if len(a.stack) == 1 {
		return
	}
	if c, ok := a.top().(closer); ok {
		c.close()
	}
	a.stack = a.stack[:len(a.stack)-1]
}

// popScreen pops s if it is on top (it may have been closed already).
func (a *app) popScreen(s screen) {
	if a.top() == s {
		a.pop()
	}
}

// popTo pops until n screens are left.
func (a *app) popTo(n int) {
	for len(a.stack) > n {
		a.pop()
	}
}

func (a *app) info(format string, args ...any) {
	a.status, a.isErr = fmt.Sprintf(format, args...), false
}

func (a *app) fail(err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		a.status, a.isErr = err.Error(), true
	}
}

// run performs work off the UI goroutine; the returned doMsg (or error) is
// applied when it finishes.
func (a *app) run(label string, work func() (doMsg, error)) tea.Cmd {
	a.busy = label
	return func() tea.Msg {
		d, err := work()
		if err != nil {
			return errMsg{err}
		}
		return d
	}
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.w, a.h = msg.Width, msg.Height
		return a, nil
	case doMsg:
		a.busy = ""
		if msg == nil {
			return a, nil
		}
		return a, msg(a)
	case errMsg:
		a.busy = ""
		a.fail(msg.err)
		return a, nil
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return a, tea.Quit
		}
		a.status = ""
	}
	return a, a.top().update(a, msg)
}

func (a *app) bodyHeight() int { return max(a.h-4, 3) }

func (a *app) View() tea.View {
	var crumbs []string
	for _, s := range a.stack {
		crumbs = append(crumbs, s.title())
	}
	var b strings.Builder
	b.WriteString(brand() + styleDim.Render(" › ") + strings.Join(crumbs, styleDim.Render(" › ")) + "\n\n")
	body := a.top().view(a)
	b.WriteString(body)
	if pad := a.bodyHeight() - strings.Count(body, "\n") - 1; pad > 0 {
		b.WriteString(strings.Repeat("\n", pad))
	}
	b.WriteString("\n")
	switch {
	case a.status != "" && a.isErr:
		b.WriteString(styleErr.Render(a.status))
	case a.status != "":
		b.WriteString(styleStatus.Render(a.status))
	case a.busy != "":
		b.WriteString(styleStatus.Render(a.busy + "…"))
	}
	b.WriteString("\n" + styleDim.Render(a.top().help()))
	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

// --- list -----------------------------------------------------------------

type item struct {
	label, detail string
	data          any
}

type list struct {
	items    []item
	cur, off int
	loading  bool
}

func (l *list) selected() (item, bool) {
	if l.cur < len(l.items) {
		return l.items[l.cur], true
	}
	return item{}, false
}

// key moves the cursor; it reports whether the key was handled.
func (l *list) key(k string, height int) bool {
	switch k {
	case "up", "k":
		l.cur--
	case "down", "j":
		l.cur++
	case "pgup":
		l.cur -= height
	case "pgdown":
		l.cur += height
	case "home", "g":
		l.cur = 0
	case "end", "G":
		l.cur = len(l.items) - 1
	default:
		return false
	}
	l.cur = max(0, min(l.cur, len(l.items)-1))
	return true
}

// render draws the visible window; mark reports whether an item is marked.
func (l *list) render(width, height int, mark func(item) bool) string {
	if l.loading {
		return styleDim.Render("loading…")
	}
	if len(l.items) == 0 {
		return styleDim.Render("(empty)")
	}
	if l.cur < l.off {
		l.off = l.cur
	}
	if l.cur >= l.off+height {
		l.off = l.cur - height + 1
	}
	labelW := 0
	for _, it := range l.items {
		labelW = max(labelW, lipgloss.Width(it.label))
	}
	labelW = min(labelW, max(width/2, 20))
	var rows []string
	for i := l.off; i < min(len(l.items), l.off+height); i++ {
		it := l.items[i]
		prefix := "  "
		if mark != nil && mark(it) {
			prefix = styleMark.Render("* ")
		}
		label := truncate(it.label, labelW)
		label += strings.Repeat(" ", labelW-lipgloss.Width(label)) + "  "
		detail := truncate(it.detail, width-labelW-6)
		row := label + styleDim.Render(detail)
		if i == l.cur {
			row = styleSel.Render(label + detail)
		}
		rows = append(rows, prefix+row)
	}
	return strings.Join(rows, "\n")
}

func truncate(s string, w int) string {
	if lipgloss.Width(s) <= w {
		return s
	}
	if w < 2 {
		return ""
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > w {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// --- list screen ----------------------------------------------------------

// listScreen is a generic list level; onKey handles everything beyond
// navigation and esc.
type listScreen struct {
	list
	name, keys string
	header     func() string
	mark       func(item) bool
	onKey      func(a *app, it item, ok bool, key string) tea.Cmd
	onClose    func()

	searching bool
	query     string
}

func (s *listScreen) title() string { return s.name }
func (s *listScreen) help() string {
	if s.searching {
		return "type to search · ↑/↓ prev/next match · enter open · esc done"
	}
	return "↑/↓ move · / search · esc back · " + s.keys
}

// find moves the cursor to the next item from `from` (stepping dir, wrapping)
// whose label contains the query, ignoring case.
func (s *listScreen) find(from, dir int) {
	q, n := strings.ToLower(s.query), len(s.items)
	for i := range n {
		j := ((from+dir*i)%n + n) % n
		if strings.Contains(strings.ToLower(s.items[j].label), q) {
			s.cur = j
			return
		}
	}
}

// search handles a key while searching; it reports whether the key was used.
func (s *listScreen) search(k tea.KeyPressMsg) bool {
	switch k.String() {
	case "esc":
		s.searching = false
	case "enter":
		s.searching = false
		return false // open the match
	case "down", "tab":
		s.find(s.cur+1, 1)
	case "up", "shift+tab":
		s.find(s.cur-1, -1)
	case "backspace":
		if s.query == "" {
			s.searching = false
		}
		r := []rune(s.query)
		s.query = string(r[:max(len(r)-1, 0)])
		s.find(s.cur, 1)
	default:
		if k.Text != "" {
			s.query += k.Text
			s.find(s.cur, 1)
		}
	}
	return true
}
func (s *listScreen) close() {
	if s.onClose != nil {
		s.onClose()
	}
}

func (s *listScreen) update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	if s.searching && s.search(k) {
		return nil
	}
	if k.String() == "/" {
		s.searching, s.query = true, ""
		return nil
	}
	if s.key(k.String(), a.bodyHeight()-2) {
		return nil
	}
	if k.String() == "esc" || k.String() == "backspace" || k.String() == "left" || k.String() == "h" {
		a.pop()
		return nil
	}
	it, has := s.selected()
	return s.onKey(a, it, has, k.String())
}

func (s *listScreen) view(a *app) string {
	head := ""
	if s.header != nil {
		head = s.header() + "\n"
	}
	if s.searching {
		head += styleTitle.Render("/") + s.query + "█\n"
	}
	return head + s.render(a.w, a.bodyHeight()-strings.Count(head, "\n"), s.mark)
}

// --- form -----------------------------------------------------------------

type field struct {
	label   string
	input   textinput.Model
	options []string // non-nil: choose with ←/→
	opt     int
	when    func(f *formScreen) bool // nil: always shown
}

func (f *field) value() string {
	if f.options != nil {
		return f.options[f.opt]
	}
	return strings.TrimSpace(f.input.Value())
}

type formScreen struct {
	name, note string
	fields     []*field
	focus      int
	submit     func(a *app, f *formScreen) tea.Cmd
	onClose    func()
}

func newField(label, value, placeholder string, secret bool) *field {
	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = placeholder
	ti.SetValue(value)
	ti.SetWidth(60)
	if secret {
		ti.EchoMode = textinput.EchoPassword
	}
	return &field{label: label, input: ti}
}

func optionField(label string, options []string, current string) *field {
	f := &field{label: label, options: options}
	for i, o := range options {
		if o == current {
			f.opt = i
		}
	}
	return f
}

// prompt is a form with one input.
func prompt(name, note, label string, secret bool, submit func(a *app, value string) tea.Cmd) *formScreen {
	return &formScreen{name: name, note: note, fields: []*field{newField(label, "", "", secret)},
		submit: func(a *app, f *formScreen) tea.Cmd { return submit(a, f.fields[0].value()) }}
}

func (f *formScreen) title() string { return f.name }
func (f *formScreen) help() string {
	return "tab/↑/↓ field · ←/→ choose · enter submit · esc cancel"
}
func (f *formScreen) close() {
	if f.onClose != nil {
		f.onClose()
	}
}

func (f *formScreen) visible(i int) bool { return f.fields[i].when == nil || f.fields[i].when(f) }

func (f *formScreen) focusCmd() tea.Cmd {
	var cmd tea.Cmd
	for i, fl := range f.fields {
		if i == f.focus && fl.options == nil {
			cmd = fl.input.Focus()
		} else {
			fl.input.Blur()
		}
	}
	return cmd
}

func (f *formScreen) move(d int) tea.Cmd {
	for i := 0; i < len(f.fields); i++ {
		f.focus = (f.focus + d + len(f.fields)) % len(f.fields)
		if f.visible(f.focus) {
			break
		}
	}
	return f.focusCmd()
}

func (f *formScreen) update(a *app, msg tea.Msg) tea.Cmd {
	cur := f.fields[f.focus]
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc":
			a.pop()
			return nil
		case "enter":
			return f.submit(a, f)
		case "tab", "down":
			return f.move(1)
		case "shift+tab", "up":
			return f.move(-1)
		case "left", "right", "space":
			if cur.options != nil {
				d := 1
				if k.String() == "left" {
					d = -1
				}
				cur.opt = (cur.opt + d + len(cur.options)) % len(cur.options)
				return nil
			}
		}
	}
	if cur.options != nil {
		return nil
	}
	var cmd tea.Cmd
	cur.input, cmd = cur.input.Update(msg)
	return cmd
}

func (f *formScreen) view(a *app) string {
	var b strings.Builder
	if f.note != "" {
		note := f.note
		if a.w > 0 {
			note = ansi.Wrap(note, a.w, "") // long URLs break mid-word
		}
		b.WriteString(note + "\n\n")
	}
	labelW := 0
	for _, fl := range f.fields {
		labelW = max(labelW, len(fl.label))
	}
	for i, fl := range f.fields {
		if !f.visible(i) {
			continue
		}
		label := fmt.Sprintf("%-*s  ", labelW, fl.label)
		if i == f.focus {
			label = styleTitle.Render(label)
		}
		val := fl.input.View()
		if fl.options != nil {
			var opts []string
			for j, o := range fl.options {
				if j == fl.opt {
					o = styleSel.Render(" " + o + " ")
				} else {
					o = styleDim.Render(" " + o + " ")
				}
				opts = append(opts, o)
			}
			val = "◂" + strings.Join(opts, "") + "▸"
		}
		b.WriteString(label + val + "\n")
	}
	return b.String()
}

// --- confirm --------------------------------------------------------------

type confirmScreen struct {
	name, text string
	yes        func(a *app) tea.Cmd
}

func (c *confirmScreen) title() string { return c.name }
func (c *confirmScreen) help() string  { return "y yes · n/esc no" }
func (c *confirmScreen) view(a *app) string {
	if a.w > 0 {
		return ansi.Wrap(c.text, a.w, "")
	}
	return c.text
}

func (c *confirmScreen) update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	switch k.String() {
	case "y", "Y":
		a.pop()
		return c.yes(a)
	case "n", "N", "esc":
		a.pop()
	}
	return nil
}

// --- text viewer ----------------------------------------------------------

type textScreen struct {
	name string
	vp   viewport.Model
}

func newTextScreen(name, content string) *textScreen {
	vp := viewport.New()
	vp.SetContent(content)
	return &textScreen{name: name, vp: vp}
}

func (t *textScreen) title() string { return t.name }
func (t *textScreen) help() string  { return "↑/↓/pgup/pgdn scroll · esc back" }
func (t *textScreen) update(a *app, msg tea.Msg) tea.Cmd {
	if k, ok := msg.(tea.KeyPressMsg); ok && (k.String() == "esc" || k.String() == "q") {
		a.pop()
		return nil
	}
	var cmd tea.Cmd
	t.vp, cmd = t.vp.Update(msg)
	return cmd
}

func (t *textScreen) view(a *app) string {
	t.vp.SetWidth(a.w)
	t.vp.SetHeight(a.bodyHeight())
	return t.vp.View()
}
