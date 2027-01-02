package main

// Landline (Cloud Telecom PBX) support, reports/LOCAL_INTEGRATION.md §7 in calling-agent-global.
// Everything landline lives in cmd/server/landline_*.go and internal/landline/**. The WhatsApp call and
// messaging code is not changed: existing helpers are only called, never edited (D28, §7.6).
// Off unless LANDLINE_ENABLED=true; while off nothing here starts and the /api/v1/landline routes are not registered.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"wacalls/internal/landline/manager"
	"wacalls/internal/landline/pool"
	"wacalls/internal/landline/rtc"
)

func landlineEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("LANDLINE_ENABLED")), "true")
}

func landlineEnvInt(k string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil {
		return v
	}
	return def
}

func landlineEnvList(k string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(k), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type landlineService struct {
	srv  *server
	mgr  *manager.Manager
	cap  *pool.Capacity
	log  *slog.Logger
	http *http.Client

	mediaMu  sync.Mutex
	media    *rtc.Engine
	mediaKey string

	callsMu sync.Mutex
	calls   map[string]*landlineCall

	// Seams for the tests; production uses ringTime, the session store and the outbox.
	ringTime    func() time.Duration
	agentConfig func(ctx context.Context, agentID string) (AgentConfigRow, error)
	emit        func(agentID, lineID, partitionKey, eventType string, data any)
}

// startLandline is the only startup hook (called from main after sessions are restored). It returns nil and starts
// nothing unless LANDLINE_ENABLED=true.
func (s *server) startLandline(ctx context.Context) *landlineService {
	if !landlineEnabled() {
		return nil
	}
	ls := newLandlineService(s, nil)
	s.landline = ls
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ls.log.Error("landline manager panic recovered", "panic", fmt.Sprint(r))
			}
		}()
		ls.mgr.Run(ctx)
	}()
	ls.log.Info("landline enabled", "max_calls_total", landlineEnvInt("LANDLINE_MAX_CALLS_TOTAL", 10),
		"udp_ports", fmt.Sprintf("%d-%d", landlineEnvInt("LANDLINE_UDP_PORT_MIN", 40000), landlineEnvInt("LANDLINE_UDP_PORT_MAX", 40100)))
	return ls
}

// newLandlineService builds the service without starting it. fetch nil = engine-landline over HTTPS.
func newLandlineService(s *server, fetch func(context.Context, manager.FetchRequest) (manager.Snapshot, error)) *landlineService {
	ls := &landlineService{
		srv:   s,
		cap:   pool.NewCapacity(landlineEnvInt("LANDLINE_MAX_CALLS_TOTAL", 10)),
		log:   s.log.With("component", "landline"),
		http:  &http.Client{Timeout: 20 * time.Second},
		calls: map[string]*landlineCall{},
	}
	ls.agentConfig = func(ctx context.Context, agentID string) (AgentConfigRow, error) {
		return s.sessions.store.getAgentConfig(ctx, agentID)
	}
	ls.emit = ls.enqueue
	ls.ringTime = ringTime
	if fetch == nil {
		fetch = ls.fetchConfig
	}
	ls.mgr = manager.New(manager.Config{
		Fetch:        fetch,
		OnInbound:    ls.onInbound,
		Interval:     time.Duration(landlineEnvInt("LANDLINE_CONFIG_INTERVAL_SECONDS", 60)) * time.Second,
		RegExpires:   landlineEnvInt("LANDLINE_REGISTER_EXPIRES", 600),
		Log:          s.log,
		SIPUserAgent: "BuildStart-Landline/1.0",
	})
	return ls
}

// landlineConfigURL is engine-landline next to the global engine-webhook unless LANDLINE_CONFIG_URL is set.
func landlineConfigURL() (string, string) {
	webhookURL, secret := platformWebhookConfig("global")
	if u := strings.TrimSpace(os.Getenv("LANDLINE_CONFIG_URL")); u != "" {
		return u, secret
	}
	if strings.HasSuffix(webhookURL, "/engine-webhook") {
		return strings.TrimSuffix(webhookURL, "engine-webhook") + "engine-landline", secret
	}
	return "", secret
}

// fetchConfig calls engine-landline with the engine HMAC. The response holds SIP passwords: it is decoded straight
// into memory and never logged.
func (ls *landlineService) fetchConfig(ctx context.Context, req manager.FetchRequest) (manager.Snapshot, error) {
	url, secret := landlineConfigURL()
	if url == "" || secret == "" {
		return manager.Snapshot{}, fmt.Errorf("LANDLINE_CONFIG_URL / PLATFORM_GLOBAL_WEBHOOK_URL and PLATFORM_GLOBAL_WEBHOOK_SECRET are required")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return manager.Snapshot{}, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return manager.Snapshot{}, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("X-Engine-Signature", signEngineWebhook(secret, time.Now().Unix(), body))
	resp, err := ls.http.Do(hr)
	if err != nil {
		return manager.Snapshot{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return manager.Snapshot{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return manager.Snapshot{}, fmt.Errorf("engine-landline HTTP %d", resp.StatusCode)
	}
	var snap manager.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return manager.Snapshot{}, fmt.Errorf("engine-landline: bad JSON")
	}
	return snap, nil
}

// mediaEngine returns the Pion engine for the current ICE servers (rebuilt only when they change).
func (ls *landlineService) mediaEngine(settings manager.Settings) (*rtc.Engine, error) {
	var ice []webrtc.ICEServer
	for _, s := range settings.ICEServers {
		if len(s.URLs) == 0 {
			continue
		}
		ice = append(ice, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	if len(ice) == 0 {
		ice = []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}}
	}
	keyB, _ := json.Marshal(ice)
	ls.mediaMu.Lock()
	defer ls.mediaMu.Unlock()
	if ls.media != nil && ls.mediaKey == string(keyB) {
		return ls.media, nil
	}
	e, err := rtc.NewEngine(rtc.Config{
		ICEServers: ice,
		UDPPortMin: uint16(landlineEnvInt("LANDLINE_UDP_PORT_MIN", 40000)),
		UDPPortMax: uint16(landlineEnvInt("LANDLINE_UDP_PORT_MAX", 40100)),
		Interfaces: landlineEnvList("LANDLINE_ICE_INTERFACES"),
		OfferSetup: strings.TrimSpace(os.Getenv("LANDLINE_OFFER_SETUP")),
		Log:        ls.log,
	})
	if err != nil {
		return nil, err
	}
	ls.media, ls.mediaKey = e, string(keyB)
	return e, nil
}

func (ls *landlineService) track(c *landlineCall) {
	ls.callsMu.Lock()
	ls.calls[c.id] = c
	ls.callsMu.Unlock()
}

func (ls *landlineService) untrack(id string) {
	ls.callsMu.Lock()
	delete(ls.calls, id)
	ls.callsMu.Unlock()
}

func (ls *landlineService) call(id string) *landlineCall {
	ls.callsMu.Lock()
	defer ls.callsMu.Unlock()
	return ls.calls[id]
}

func (ls *landlineService) activeCalls() []map[string]any {
	ls.callsMu.Lock()
	defer ls.callsMu.Unlock()
	out := make([]map[string]any, 0, len(ls.calls))
	for _, c := range ls.calls {
		out = append(out, c.view())
	}
	return out
}

// enqueue sends a global platform event through the existing outbox, with the same short retry as WhatsApp events.
func (ls *landlineService) enqueue(agentID, lineID, partitionKey, eventType string, data any) {
	ob := ls.srv.outbox
	if ob == nil || agentID == "" {
		return
	}
	sessionID := "landline:" + lineID
	try := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := ob.Enqueue(ctx, "global", sessionID, agentID, partitionKey, eventType, data)
		return err
	}
	var err error
	for _, d := range []time.Duration{0, 50 * time.Millisecond, 150 * time.Millisecond} {
		time.Sleep(d)
		if err = try(); err == nil {
			return
		}
	}
	go func() {
		for _, d := range []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second} {
			time.Sleep(d)
			if err = try(); err == nil {
				return
			}
		}
		ls.log.Error("landline event not queued after retries", "event", eventType, "err", err)
	}()
}
