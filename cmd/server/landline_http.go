package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"wacalls/internal/landline/pool"
)

var landlineUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// registerLandlineRoutes adds /api/v1/landline/* only when landline is running (LANDLINE_ENABLED=true).
// With the flag off nothing is registered, so these paths are 404 exactly as before.
func (s *server) registerLandlineRoutes(mux *http.ServeMux) {
	ls := s.landline
	if ls == nil {
		return
	}
	g := ls.globalOnly
	mux.HandleFunc("GET /api/v1/landline/status", g(ls.handleStatus))
	mux.HandleFunc("POST /api/v1/landline/reload", g(ls.handleReload))
	mux.HandleFunc("POST /api/v1/landline/lines/{id}/test", g(ls.handleTest))
	mux.HandleFunc("POST /api/v1/landline/calls", g(ls.handleDial))
	mux.HandleFunc("DELETE /api/v1/landline/calls/{id}", g(ls.handleHangup))
	mux.HandleFunc("GET /api/v1/landline/calls/{id}/recording", g(ls.handleRecording))
}

// globalOnly: landline belongs to the global platform; any other platform key gets 404 (§7.6 rule 6).
func (ls *landlineService) globalOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if callerPlatform(r) != "global" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		defer func() {
			if rec := recover(); rec != nil {
				ls.log.Error("landline handler panic recovered", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			}
		}()
		h(w, r)
	}
}

func (ls *landlineService) handleStatus(w http.ResponseWriter, _ *http.Request) {
	enabled, lastFetch, lines := ls.mgr.Views()
	resp := map[string]any{"enabled": enabled, "lines": lines, "calls": ls.activeCalls(), "calls_in_use": ls.cap.InUse("")}
	if !lastFetch.IsZero() {
		resp["last_config_fetch"] = lastFetch.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (ls *landlineService) handleReload(w http.ResponseWriter, _ *http.Request) {
	ls.mgr.Reload()
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (ls *landlineService) handleTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !landlineUUIDRe.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid line id"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, ls.mgr.Test(ctx, id))
}

func (ls *landlineService) handleDial(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentID        string `json:"agent_id"`
		Phone          string `json:"phone"`
		ClientRef      string `json:"client_ref"`
		Greeting       string `json:"greeting"`
		Context        string `json:"context"`
		MaxCallSeconds int    `json:"max_call_seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if !landlineUUIDRe.MatchString(body.AgentID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agent_id required"})
		return
	}
	phone := strings.TrimSpace(body.Phone)
	if !pool.IsSriLankan(phone) { // D21: Sri Lankan numbers only, checked before anything is dialled
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_phone", "message": "Landline can only call Sri Lankan numbers (+94XXXXXXXXX)."})
		return
	}
	if body.MaxCallSeconds < 0 {
		body.MaxCallSeconds = 0
	}
	line, settings, ua, err := ls.mgr.ForAgent(body.AgentID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no_line", "message": "This agent has no active landline."})
		return
	}
	callID, why, err := ls.dial(line, settings, ua, phone, landlineCallOptions{
		Greeting: body.Greeting, Context: body.Context, ClientRef: strings.TrimSpace(body.ClientRef), MaxCallSeconds: body.MaxCallSeconds})
	switch {
	case errors.Is(err, errLandlineBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "line_busy", "reason": why})
		return
	case errors.Is(err, errLandlineNotAccepting):
		if why == "" {
			why = line.BlockedReason
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": "line_not_accepting", "reason": why})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "dial failed"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"call_id": callID, "line_id": line.ID})
}

func (ls *landlineService) handleHangup(w http.ResponseWriter, r *http.Request) {
	c := ls.call(r.PathValue("id"))
	if c == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	c.hangup()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRecording mirrors GET /api/v1/sessions/{sid}/calls/{id}/recording for landline calls (?agent_id=…, optional presign=1).
func (ls *landlineService) handleRecording(w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	agentID := r.URL.Query().Get("agent_id")
	if !landlineCallIDRe.MatchString(callID) || !landlineUUIDRe.MatchString(agentID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "call id and agent_id required"})
		return
	}
	prefix := landlineRecordingPrefix(strings.ToLower(agentID))
	if r.URL.Query().Get("presign") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		obj, info, err := openRecordingObject(ctx, "global", prefix, callID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
			return
		}
		_ = obj.Close()
		if info.Size == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
			return
		}
		u, err := presignRecordingURL(ctx, "global", prefix, callID, 15*time.Minute)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"url": u, "expires_in_seconds": 900})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	obj, info, err := openRecordingObject(ctx, "global", prefix, callID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}
	defer obj.Close()
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s.wav"`, callID))
	http.ServeContent(w, r, callID+".wav", info.LastModified, obj)
}
