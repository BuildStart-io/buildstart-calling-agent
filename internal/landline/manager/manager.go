// Package manager keeps one SIP user agent per landline line, using configs fetched from Supabase
// (engine-landline, §7.3–7.4). Credentials live in memory only and are dropped when a line goes away.
// It knows nothing about Gemini or the engine's WhatsApp code: inbound calls are handed to Config.OnInbound.
package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"wacalls/internal/landline/sip"
)

// StringList accepts a JSON string or array of strings (ICE "urls" may be either).
type StringList []string

func (s *StringList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = StringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

type ICEServer struct {
	URLs       StringList `json:"urls"`
	Username   string     `json:"username,omitempty"`
	Credential string     `json:"credential,omitempty"`
}

// Settings are the shared PBX settings (platform_settings.landline, D21).
type Settings struct {
	WSSURL     string      `json:"wss_url"`
	SIPDomain  string      `json:"sip_domain"`
	DialFormat string      `json:"dial_format"`
	ICEServers []ICEServer `json:"ice_servers"`
	MaxCallMin int         `json:"max_call_min"`
}

// Line is one account's landline (landline_lines + entitlement), as returned by engine-landline.
type Line struct {
	ID              string `json:"id"`
	WorkspaceID     string `json:"workspace_id"`
	AgentID         string `json:"agent_id"`
	Extension       string `json:"extension"`
	AuthUsername    string `json:"auth_username"`
	Password        string `json:"password"`
	CallerID        string `json:"caller_id"`
	MaxCalls        int    `json:"max_calls"`
	InboundEnabled  bool   `json:"inbound_enabled"`
	OutboundEnabled bool   `json:"outbound_enabled"`
	Accepting       bool   `json:"accepting"`
	BlockedReason   string `json:"blocked_reason"`
	MaxCallSeconds  int    `json:"max_call_seconds"`
	TestOnly        bool   `json:"test_only"`
}

// Snapshot is one engine-landline response.
type Snapshot struct {
	Enabled  bool      `json:"enabled"`
	Settings *Settings `json:"settings"`
	Lines    []Line    `json:"lines"`
}

// LineStatus is reported back to Supabase on every fetch (landline_lines.status / last_error / last_registered_at).
type LineStatus struct {
	ID           string     `json:"id"`
	Status       string     `json:"status"` // registered | unregistered | error
	LastError    string     `json:"last_error,omitempty"`
	RegisteredAt *time.Time `json:"last_registered_at,omitempty"`
	TestedAt     *time.Time `json:"last_tested_at,omitempty"`
}

// FetchRequest is the signed body sent to engine-landline.
type FetchRequest struct {
	Status      []LineStatus `json:"line_status"`
	IncludeLine string       `json:"include_line,omitempty"` // line test: return this line even if not entitled (test_only)
}

// Config wires the manager to the engine.
type Config struct {
	Fetch        func(ctx context.Context, req FetchRequest) (Snapshot, error)
	OnInbound    func(line Line, settings Settings, c *sip.Call) // runs in its own goroutine; must answer, ring or reject
	Interval     time.Duration                                   // config refetch interval (default 60 s)
	StaleAfter   time.Duration                                   // no successful fetch for this long ⇒ lines stop accepting (default 15 min)
	RegExpires   int
	Log          *slog.Logger
	NewUA        func(cfg sip.Config) *sip.UA // tests
	TestTimeout  time.Duration
	SIPUserAgent string
}

type lineRunner struct {
	key    string // credentials + PBX endpoint; a change restarts the UA
	ua     *sip.UA
	cancel context.CancelFunc
	done   chan struct{}

	mu           sync.Mutex
	line         Line
	status       string
	lastErr      string
	registeredAt *time.Time
	testedAt     *time.Time
}

func (r *lineRunner) snapshot() (Line, LineStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.line, LineStatus{ID: r.line.ID, Status: r.status, LastError: r.lastErr, RegisteredAt: r.registeredAt, TestedAt: r.testedAt}
}

// Manager runs the lines.
type Manager struct {
	cfg Config
	log *slog.Logger

	mu        sync.Mutex
	settings  Settings
	enabled   bool
	lines     map[string]*lineRunner
	lastFetch time.Time
	tested    map[string]LineStatus // results of tests on lines that are not in the pool, reported once
	runCtx    context.Context

	reload chan struct{}
}

func New(cfg Config) *Manager {
	if cfg.Interval <= 0 {
		cfg.Interval = 60 * time.Second
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 15 * time.Minute
	}
	if cfg.TestTimeout <= 0 {
		cfg.TestTimeout = 15 * time.Second
	}
	if cfg.NewUA == nil {
		cfg.NewUA = sip.NewUA
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Manager{cfg: cfg, log: log.With("component", "landline"), lines: map[string]*lineRunner{}, tested: map[string]LineStatus{}, reload: make(chan struct{}, 1)}
}

func (m *Manager) safe(where string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			m.log.Error("landline panic recovered", "where", where, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// Reload asks for an immediate config refetch (POST /api/v1/landline/reload). It never blocks.
func (m *Manager) Reload() {
	select {
	case m.reload <- struct{}{}:
	default:
	}
}

// Run fetches configs at start, every Interval and on Reload, until ctx ends; then it stops every line (un-REGISTER).
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	for {
		m.safe("refresh", func() { m.refresh(ctx) })
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-t.C:
		case <-m.reload:
			// Coalesce bursts (several admin edits in a row) into one fetch.
			select {
			case <-time.After(300 * time.Millisecond):
			case <-ctx.Done():
			}
		}
	}
}

func (m *Manager) refresh(ctx context.Context) {
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	snap, err := m.cfg.Fetch(fctx, FetchRequest{Status: m.Statuses()})
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("landline config fetch failed; keeping the last config", "err", err)
		}
		return
	}
	m.mu.Lock()
	m.tested = map[string]LineStatus{}
	m.mu.Unlock()
	m.Apply(ctx, snap)
}

// Apply makes the running lines match snap. Exposed for tests.
func (m *Manager) Apply(ctx context.Context, snap Snapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastFetch = time.Now()
	m.enabled = snap.Enabled
	if snap.Settings != nil {
		m.settings = *snap.Settings
	}
	want := map[string]Line{}
	if snap.Enabled && m.settings.WSSURL != "" && m.settings.SIPDomain != "" {
		for _, l := range snap.Lines {
			if l.TestOnly || l.ID == "" || l.Extension == "" || l.Password == "" {
				continue
			}
			if !l.InboundEnabled && !l.OutboundEnabled {
				continue
			}
			want[l.ID] = l
		}
	}
	for id, r := range m.lines {
		if _, ok := want[id]; !ok {
			m.log.Info("landline line removed", "line_id", id)
			m.stopLocked(id, r)
		}
	}
	for id, l := range want {
		key := m.settings.WSSURL + "|" + m.settings.SIPDomain + "|" + l.Extension + "|" + l.AuthUsername + "|" + l.Password + "|" + fmt.Sprint(l.InboundEnabled)
		if r, ok := m.lines[id]; ok {
			if r.key == key {
				r.mu.Lock()
				r.line = l
				r.mu.Unlock()
				continue
			}
			m.log.Info("landline line credentials changed; reconnecting", "line_id", id)
			m.stopLocked(id, r)
		}
		m.startLocked(ctx, l, key)
	}
}

func (m *Manager) startLocked(ctx context.Context, l Line, key string) {
	rctx, cancel := context.WithCancel(ctx)
	r := &lineRunner{key: key, cancel: cancel, done: make(chan struct{}), line: l, status: "unregistered"}
	user := l.AuthUsername
	if user == "" {
		user = l.Extension
	}
	ua := m.cfg.NewUA(sip.Config{
		WSSURL: m.settings.WSSURL, Domain: m.settings.SIPDomain, Extension: user, Password: l.Password,
		Register: l.InboundEnabled, Expires: m.cfg.RegExpires, UserAgent: m.cfg.SIPUserAgent, Log: m.log.With("line_id", l.ID),
	})
	ua.OnRegState = func(st sip.RegState) {
		r.mu.Lock()
		prev := r.status
		if st.Registered {
			now := time.Now().UTC()
			r.status, r.lastErr, r.registeredAt = "registered", "", &now
		} else if st.Err != nil {
			r.status, r.lastErr = "error", truncate(st.Err.Error(), 300)
		} else {
			r.status = "unregistered"
		}
		changed := prev != r.status
		r.mu.Unlock()
		if changed {
			m.Reload() // report the new status within a second, not at the next 60 s tick
		}
	}
	ua.OnInvite = func(c *sip.Call) {
		m.safe("onInvite", func() {
			line, _ := r.snapshot()
			if !m.fresh() {
				line.Accepting = false
				if line.BlockedReason == "" {
					line.BlockedReason = "config_stale"
				}
			}
			m.mu.Lock()
			settings := m.settings
			m.mu.Unlock()
			if m.cfg.OnInbound == nil {
				c.Reject(480, "Temporarily Unavailable")
				return
			}
			m.cfg.OnInbound(line, settings, c)
		})
	}
	r.ua = ua
	m.lines[l.ID] = r
	go func() {
		defer close(r.done)
		m.safe("ua.Run", func() { ua.Run(rctx) })
	}()
	m.log.Info("landline line started", "line_id", l.ID, "register", l.InboundEnabled, "max_calls", l.MaxCalls)
}

func (m *Manager) stopLocked(id string, r *lineRunner) {
	r.cancel()
	delete(m.lines, id)
	r.mu.Lock()
	r.line.Password = "" // credentials are dropped with the line
	r.mu.Unlock()
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	runners := make([]*lineRunner, 0, len(m.lines))
	for id, r := range m.lines {
		runners = append(runners, r)
		m.stopLocked(id, r)
	}
	m.mu.Unlock()
	for _, r := range runners {
		select {
		case <-r.done:
		case <-time.After(4 * time.Second): // un-REGISTER uses a 3 s timeout
		}
	}
}

func (m *Manager) fresh() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.lastFetch.IsZero() && time.Since(m.lastFetch) < m.cfg.StaleAfter
}

// Statuses reports every running line (and recent tests of lines outside the pool), sorted by ID.
func (m *Manager) Statuses() []LineStatus {
	m.mu.Lock()
	out := make([]LineStatus, 0, len(m.lines)+len(m.tested))
	for _, r := range m.lines {
		_, st := r.snapshot()
		out = append(out, st)
	}
	for id, st := range m.tested {
		if _, running := m.lines[id]; !running {
			out = append(out, st)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ErrNoLine means the agent has no landline in the pool (not entitled, disabled or not configured).
var ErrNoLine = errors.New("landline: no line for this agent")

// ForAgent returns the line answering for agentID, the PBX settings and its user agent. Accepting is forced
// false when the config is stale.
func (m *Manager) ForAgent(agentID string) (Line, Settings, *sip.UA, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stale := m.lastFetch.IsZero() || time.Since(m.lastFetch) >= m.cfg.StaleAfter
	for _, r := range m.lines {
		l, _ := r.snapshot()
		if l.AgentID != "" && l.AgentID == agentID {
			if stale {
				l.Accepting = false
				if l.BlockedReason == "" {
					l.BlockedReason = "config_stale"
				}
			}
			return l, m.settings, r.ua, nil
		}
	}
	return Line{}, m.settings, nil, ErrNoLine
}

// LineView is the public (secret-free) view used by the status endpoint.
type LineView struct {
	ID              string     `json:"id"`
	WorkspaceID     string     `json:"workspace_id"`
	AgentID         string     `json:"agent_id,omitempty"`
	CallerID        string     `json:"caller_id"`
	MaxCalls        int        `json:"max_calls"`
	InboundEnabled  bool       `json:"inbound_enabled"`
	OutboundEnabled bool       `json:"outbound_enabled"`
	Accepting       bool       `json:"accepting"`
	BlockedReason   string     `json:"blocked_reason,omitempty"`
	Status          string     `json:"status"`
	LastError       string     `json:"last_error,omitempty"`
	RegisteredAt    *time.Time `json:"last_registered_at,omitempty"`
}

// Views lists the lines without credentials.
func (m *Manager) Views() (enabled bool, lastFetch time.Time, views []LineView) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.lines {
		l, st := r.snapshot()
		views = append(views, LineView{ID: l.ID, WorkspaceID: l.WorkspaceID, AgentID: l.AgentID, CallerID: l.CallerID, MaxCalls: l.MaxCalls,
			InboundEnabled: l.InboundEnabled, OutboundEnabled: l.OutboundEnabled, Accepting: l.Accepting, BlockedReason: l.BlockedReason,
			Status: st.Status, LastError: st.LastError, RegisteredAt: st.RegisteredAt})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	return m.enabled, m.lastFetch, views
}

// TestResult is the answer to a line test (§7.3).
type TestResult struct {
	OK        bool   `json:"ok"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	InPool    bool   `json:"in_pool"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// Test checks a line's registration. A line already running reports its live registration (a second REGISTER for
// the same extension could replace the pool's contact on the PBX). Otherwise the line is fetched with
// include_line, registered once and un-registered.
func (m *Manager) Test(ctx context.Context, lineID string) TestResult {
	start := time.Now()
	res := m.test(ctx, lineID)
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res
}

func (m *Manager) test(ctx context.Context, lineID string) TestResult {
	now := time.Now().UTC()
	m.mu.Lock()
	r, running := m.lines[lineID]
	m.mu.Unlock()
	if running {
		l, st := r.snapshot()
		if !l.InboundEnabled {
			return m.testOnce(ctx, l) // outbound-only lines never register in the pool
		}
		deadline := time.Now().Add(m.cfg.TestTimeout)
		for st.Status == "unregistered" && time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(250 * time.Millisecond)
			_, st = r.snapshot()
		}
		r.mu.Lock()
		r.testedAt = &now
		r.mu.Unlock()
		return TestResult{OK: st.Status == "registered", Status: st.Status, Error: st.LastError, InPool: true}
	}
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	snap, err := m.cfg.Fetch(fctx, FetchRequest{Status: m.Statuses(), IncludeLine: lineID})
	cancel()
	if err != nil {
		return TestResult{Status: "error", Error: "config fetch failed: " + err.Error()}
	}
	var line *Line
	for i := range snap.Lines {
		if snap.Lines[i].ID == lineID {
			line = &snap.Lines[i]
		}
	}
	if snap.Settings != nil {
		m.mu.Lock()
		m.settings = *snap.Settings
		m.mu.Unlock()
	}
	if line == nil {
		return TestResult{Status: "error", Error: "line not found or disabled"}
	}
	return m.testOnce(ctx, *line)
}

func (m *Manager) testOnce(ctx context.Context, l Line) TestResult {
	m.mu.Lock()
	settings := m.settings
	m.mu.Unlock()
	if settings.WSSURL == "" || settings.SIPDomain == "" {
		return TestResult{Status: "error", Error: "PBX settings missing"}
	}
	user := l.AuthUsername
	if user == "" {
		user = l.Extension
	}
	tctx, cancel := context.WithTimeout(ctx, m.cfg.TestTimeout)
	defer cancel()
	ua := m.cfg.NewUA(sip.Config{WSSURL: settings.WSSURL, Domain: settings.SIPDomain, Extension: user, Password: l.Password,
		Register: true, Expires: 60, UserAgent: m.cfg.SIPUserAgent, Log: m.log.With("line_id", l.ID, "test", true)})
	got := make(chan sip.RegState, 1)
	ua.OnRegState = func(st sip.RegState) {
		select {
		case got <- st:
		default:
		}
	}
	runCtx, stop := context.WithCancel(tctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		m.safe("test.Run", func() { ua.Run(runCtx) })
	}()
	var res TestResult
	select {
	case st := <-got:
		if st.Registered {
			res = TestResult{OK: true, Status: "registered"}
		} else {
			res = TestResult{Status: "error", Error: errString(st.Err)}
		}
	case <-tctx.Done():
		res = TestResult{Status: "error", Error: "timed out waiting for the PBX"}
	}
	stop() // un-REGISTER
	select {
	case <-finished:
	case <-time.After(4 * time.Second):
	}
	now := time.Now().UTC()
	st := LineStatus{ID: l.ID, Status: res.Status, LastError: res.Error, TestedAt: &now}
	if res.OK {
		st.Status = "unregistered" // test registration was removed again; the pool reports "registered" when it runs the line
		st.RegisteredAt = &now
	}
	m.mu.Lock()
	m.tested[l.ID] = st
	m.mu.Unlock()
	m.Reload()
	return res
}

func errString(err error) string {
	if err == nil {
		return "registration failed"
	}
	return truncate(err.Error(), 300)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
