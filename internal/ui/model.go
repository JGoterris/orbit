package ui

import (
	"slices"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/console"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/core/resources"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/projects"
	"github.com/JGoterris/orbit/internal/ui/graphlayout"
	"github.com/JGoterris/orbit/internal/ui/term"
	"github.com/JGoterris/orbit/internal/ui/theme"
)

type mode int

const (
	modeNormal mode = iota
	modePalette
	modeFilter
	modeHelp
	modeEnv
	modeQuit
	modeStopping
	modeCopy
	modeTheme
	modeConsole
	modeReload
	modeProjects
	modeSwitch
	modeTasks
	modeProfiles
	modePlugin
)

// pane is a focusable panel.
type pane string

const (
	paneServices pane = "services"
	paneDetail   pane = "detail"
	paneLogs     pane = "logs"
	paneGraph    pane = "graph"
)

// viewDef is one of the screens, in header / number-key order.
type viewDef struct {
	id             string
	label          string
	panes          []pane
	defaultPane    pane
	compactSidebar bool
	// plugin is set for the views a plugin adds
	plugin *pluginViewRef
}

var views = []viewDef{
	{id: "dashboard", label: "Dashboard", panes: []pane{paneServices, paneDetail, paneLogs}, defaultPane: paneServices},
	{id: "graph", label: "Graph", panes: []pane{paneServices, paneGraph}, defaultPane: paneGraph, compactSidebar: true},
	{id: "logs", label: "Logs", panes: []pane{paneServices, paneLogs}, defaultPane: paneLogs},
	{id: "git", label: "Git", panes: []pane{paneRepos, paneChanges, paneBranches, paneCommits, paneStash, paneGitDiff, paneGitLog}, defaultPane: paneRepos},
}

func (v viewDef) has(p pane) bool { return slices.Contains(v.panes, p) }

const (
	minSidebar    = 16
	minDetail     = 3
	defaultDetail = 9
)

// Options of New.
type Options struct {
	Sup supervisor.Like
	// OnQuit stops or leaves the services ("stop" | "detach"); it blocks until that is done, and runs off the UI loop.
	OnQuit func(how string)
	// Themes are every selectable theme: the built-in ones first, then the user's. Nil means the built-in ones.
	Themes map[string]theme.Palette
	// ThemeOrder is the order they are offered in
	ThemeOrder []string
	// CustomThemes are the names in Themes that come from the user's themes dir
	CustomThemes []string
	// InitialTheme is applied before the first render
	InitialTheme string
	// ThemeErrors are problems found while loading user themes, shown once as a toast
	ThemeErrors []string
	// Notice is shown once as a toast when the app opens
	Notice string
	// Relaunch is an orbit.yaml that differs from what the running orbit has: offered as soon as the app opens
	Relaunch *Relaunch
	// SaveTheme persists the chosen theme; nil means it is not saved
	SaveTheme func(name string) bool
	// SetNotifications persists desktop notifications on / off and says whether it worked; Notifications reads it
	SetNotifications func(on bool) bool
	Notifications    func() bool
	// LoadProfiles loads the project with this set of profiles active; SaveProfiles remembers the selection
	LoadProfiles func(names []string) (*config.OrbitConfig, error)
	SaveProfiles func(names []string)
	// Started gets the program once it exists: the owner can ask it to quit from the outside
	Started func(p *tea.Program)
	// OpenProject switches to the project in dir ("stop" or "detach" the services of the current one). It blocks
	// and runs off the UI loop; on error nothing changed. Nil means switching is not available.
	OpenProject func(dir, how string) (supervisor.Like, *Relaunch, error)
	// Rebind is called with the new supervisor after a switch, so the owner can follow its events
	Rebind func(sup supervisor.Like)
	// StartWithPicker opens the project picker right away (orbit was started in a folder that is not a project)
	StartWithPicker bool
	// Splash plays the animated logo before the app shows up
	Splash bool
	// Version is orbit's, shown on the splash
	Version string
	// PluginKeys rebinds the keys of plugin actions ("<plugin>.<action>" → key), from config.json
	PluginKeys map[string]string
}

// Relaunch is an orbit.yaml on disk that differs from what the running orbit has.
type Relaunch struct {
	Diff   config.ConfigDiff
	Config *config.OrbitConfig
}

type themeEntry struct {
	name    string
	palette theme.Palette
	custom  bool
}

type toast struct {
	id    int
	text  string
	color string
}

type reloadOffer struct {
	diff config.ConfigDiff
	cfg  *config.OrbitConfig
	// title replaces "orbit.yaml changed" in the modal
	title string
	// profiles: applying it makes cfg.Profiles the selection of the project, remembered for the next session
	profiles bool
}

type consoleState struct {
	name    string
	session *console.Session
	term    *term.Terminal
	detach  func()
	cols    int
	rows    int
	// task: the console runs a task of orbit.yaml, so it stays open after the command ends until a key is pressed
	task    bool
	exited  bool
	code    int
	elapsed time.Duration
	started time.Time
}

// geometry is what the last render measured: the mouse and the scroll keys need it between frames.
type geometry struct {
	mu sync.Mutex
	geoData
}

// geoData is the copyable part of geometry.
type geoData struct {
	// service rows: y of the first row, how many, and the index of the first service shown
	listX, listY, listW, listH int
	listFirst                  int
	// log panel: its origin and the line (seq) at each row; maxBack is how far it can scroll
	logX, logY, logW, logH int
	logRows                []int
	maxBack                int
	// graph panel
	graphX, graphY, graphW, graphH int
	graphPadX, graphPadY           int
	graphOffX, graphOffY           int
	// header tabs: x ranges
	tabs []tabHit
	// badges of the header that a click runs
	badges []badgeHit
	// clickable panels of the last render (the git view and the service detail)
	hits []hitRegion
	// log window of the last render: indexes into the displayed lines
	first, end int
}

// hitRegion is a panel the mouse can focus: its box, and for lists the first content row and the item shown there.
type hitRegion struct {
	x, y, w, h int
	pane       pane
	items      int // rows the list holds (0: not a list)
	first      int
}

// hit records a clickable panel while rendering; the content rows start under the top border.
func (m *Model) hit(p pane, x, y, w, h, items, first int) {
	m.geo.mu.Lock()
	m.geo.hits = append(m.geo.hits, hitRegion{x: x, y: y, w: w, h: h, pane: p, items: items, first: first})
	m.geo.mu.Unlock()
}

type tabHit struct {
	x0, x1 int
	view   string
}

// Model is the Bubble Tea model of the whole interface.
type Model struct {
	opts Options
	sup  supervisor.Like
	geo  *geometry
	// splash is the intro animation while it plays
	splash *splashState

	width, height int
	tick          int

	selected string
	view     string
	mode     mode
	focus    pane
	zoomed   bool

	resRange resources.Range
	logScope string // "selected" | "all"

	filter      string
	search      string
	bar         input
	barKind     string // "filter" | "search"
	scrollBack  int
	showTime    bool
	wrap        bool
	fold        bool
	expanded    map[int]bool
	expandedVer int
	match       int // seq of the line n / N is on (0: none)

	rawCache struct {
		valid   bool
		ver     int
		service string
		filter  string
		lines   []logs.Line
	}
	viewCache struct {
		valid       bool
		ver         int
		service     string
		filter      string
		fold        bool
		expandedVer int
		lines       []logs.Line
	}
	searchCache struct {
		query string
		match func(logs.Line) bool
	}

	copyCursor int // seq (0: none)
	copyAnchor int

	palette    input
	paletteIdx int

	envScroll       int
	envCursor       int // variable under the cursor
	envAnchor       int // where a range started (v), -1 for none
	helpScroll      int
	envReveal       bool
	envCacheValid   bool
	envCacheSvc     string
	envCacheEntries []config.EnvEntry
	envCacheMissing []string

	gitRootCache map[string]string

	themeEntries []themeEntry
	themeIdx     int
	taskIdx      int
	profIdx      int
	profSel      map[string]bool
	themeName    string
	savedTheme   string

	consoles        *console.Manager
	console         *consoleState
	watchedConsoles map[*console.Session]bool

	reload *reloadOffer

	toast   *toast
	toastID int

	sidebarDelta map[string]int
	detailH      int

	unread int
	seen   struct {
		key string
		seq int
	}

	layout    *graphlayout.Layout
	layoutKey uint64

	history    []resources.Bucket
	historyFor string
	historyAt  time.Time
	historyRng resources.Range

	projEntries  []projects.Entry
	projStatuses map[string]projects.Status
	projQuery    input
	projIdx      int
	pendingDir   string
	busyHow      string // "stop" | "detach": what the services are going through while modeStopping

	git        *gitState
	pendingGit bool

	lastStatus  map[string]supervisor.Status
	lastRes     map[string]resReport
	pendingSeen string

	quitting bool
	gen      int

	plug pluginUI
}

// New builds the model for a supervisor.
func New(opts Options) *Model {
	themes := opts.Themes
	order := opts.ThemeOrder
	if themes == nil {
		themes = theme.Themes
		order = theme.Builtin
	}
	if len(order) == 0 {
		for n := range themes {
			order = append(order, n)
		}
		slices.Sort(order)
	}
	initial := opts.InitialTheme
	if _, ok := themes[initial]; !ok {
		initial = theme.DefaultName
	}
	theme.Apply(themes[initial])

	m := &Model{
		opts: opts, sup: opts.Sup, geo: &geometry{},
		width: 100, height: 30,
		view: views[0].id, focus: views[0].defaultPane,
		resRange: resources.Range2m, logScope: "all",
		wrap: true, fold: true, expanded: map[int]bool{}, barKind: "filter",
		sidebarDelta: map[string]int{},
		themeName:    initial, savedTheme: initial,
		consoles:        console.NewManager(),
		watchedConsoles: map[*console.Session]bool{},
		gitRootCache:    map[string]string{},
		lastStatus:      map[string]supervisor.Status{}, lastRes: map[string]resReport{},
	}
	m.initPlugins()
	for _, n := range order {
		m.themeEntries = append(m.themeEntries, themeEntry{name: n, palette: themes[n], custom: slices.Contains(opts.CustomThemes, n)})
	}
	if names := m.sup.Order(); len(names) > 0 {
		m.selected = names[0]
	}
	for _, n := range m.sup.Names() {
		st := m.sup.State(n)
		m.lastStatus[n] = st.Status
		m.lastRes[n] = resourceReport(st)
	}
	return m
}

// ---------------------------------------------------------------- messages

type tickMsg struct{}
type refreshMsg struct{}
type stateMsg struct{ name string }
type toastExpireMsg struct{ id int }
type quitDoneMsg struct{}
type copyDoneMsg struct {
	res  copyResult
	what string
	n    int
	unit string // what n counts; "line" when empty
}
type openURLMsg struct {
	url string
	ok  bool
}
type reloadDoneMsg struct {
	gen  int
	diff config.ConfigDiff
	err  error
}
type exportDoneMsg struct {
	path  string
	lines int
	err   error
}
type projectSwitchedMsg struct {
	sup      supervisor.Like
	relaunch *Relaunch
}
type projectSwitchFailedMsg struct{ err error }
type consoleExitMsg struct {
	gen     int
	session *console.Session
	name    string
	code    int
	elapsed time.Duration
}

// taskDepsMsg: the services a task depends on were started (ok: all of them are ready).
type taskDepsMsg struct {
	gen  int
	name string
	ok   bool
}
type historyMsg struct {
	gen     int
	name    string
	rng     resources.Range
	buckets []resources.Bucket
}

func tickEvery(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg { return tickMsg{} })
}

// ---------------------------------------------------------------- derived values

func (m *Model) names() []string { return m.sup.Order() }

// logService is the service the focused log panel shows; "" means all of them.
func (m *Model) logService() string {
	if m.view == "logs" && m.logScope == "all" {
		return ""
	}
	return m.selected
}

// rawViewLines are the lines that match the filter, stack traces included: what is copied, exported and searched.
func (m *Model) rawViewLines() []logs.Line {
	ver := m.sup.LogStore().Version()
	svc := m.logService()
	if m.rawCache.valid && m.rawCache.ver == ver && m.rawCache.service == svc && m.rawCache.filter == m.filter {
		return m.rawCache.lines
	}
	lines := logs.FilterLines(m.sup.LogStore().Lines(svc), m.filter)
	m.rawCache.valid = true
	m.rawCache.ver = ver
	m.rawCache.service = svc
	m.rawCache.filter = m.filter
	m.rawCache.lines = lines
	return lines
}

// viewLines are the rows the focused log panel shows (after the filter and the folding).
func (m *Model) viewLines() []logs.Line {
	ver := m.sup.LogStore().Version()
	svc := m.logService()
	if m.viewCache.valid && m.viewCache.ver == ver && m.viewCache.service == svc &&
		m.viewCache.filter == m.filter && m.viewCache.fold == m.fold && m.viewCache.expandedVer == m.expandedVer {
		return m.viewCache.lines
	}
	raw := m.rawViewLines()
	lines := raw
	if m.fold {
		lines = logs.FoldTraces(raw, m.expanded)
	}
	m.viewCache.valid = true
	m.viewCache.ver = ver
	m.viewCache.service = svc
	m.viewCache.filter = m.filter
	m.viewCache.fold = m.fold
	m.viewCache.expandedVer = m.expandedVer
	m.viewCache.lines = lines
	return lines
}

func (m *Model) searchMatcher() func(logs.Line) bool {
	if m.search == "" {
		return nil
	}
	if m.searchCache.match != nil && m.searchCache.query == m.search {
		return m.searchCache.match
	}
	fn := logs.Matcher(m.search)
	m.searchCache.query = m.search
	m.searchCache.match = fn
	return fn
}

func (m *Model) viewDef() viewDef { return m.viewByID(m.view) }

func (m *Model) defaultSidebarW() int {
	if m.viewDef().compactSidebar {
		return min(30, max(22, m.width*18/100))
	}
	return min(52, max(40, m.width*30/100))
}

func (m *Model) clampSidebar(w int) int { return max(minSidebar, min(w, max(minSidebar, m.width-30))) }
func (m *Model) clampDetail(h int) int  { return max(minDetail, min(h, max(minDetail, m.height-10))) }

func (m *Model) sidebarW() int { return m.clampSidebar(m.defaultSidebarW() + m.sidebarDelta[m.view]) }

func (m *Model) detailRows() int {
	if m.detailH == 0 {
		return m.clampDetail(defaultDetail)
	}
	return m.clampDetail(m.detailH)
}

// pageSize is how many log rows a page key scrolls.
func (m *Model) pageSize() int {
	chrome := 5
	if m.zoomed {
		chrome = 4
	} else if m.view == "dashboard" {
		chrome = m.detailRows() + 3
	}
	return max(5, m.height-chrome)
}

func (m *Model) counts() (up, bad, busy int) {
	for _, n := range m.names() {
		switch m.sup.State(n).Status {
		case supervisor.Healthy, supervisor.Running:
			up++
		case supervisor.Crashed, supervisor.Failed, supervisor.Unhealthy:
			bad++
		case supervisor.Starting, supervisor.Waiting, supervisor.Stopping:
			busy++
		}
	}
	return
}

func resourceReport(st supervisor.ServiceState) resReport {
	r := st.Resources
	if r == nil {
		return resReport{}
	}
	return resReport{level: r.Level, leak: r.Leak != nil}
}
