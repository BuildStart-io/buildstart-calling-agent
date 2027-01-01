package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	agentIDRe        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	whatsappCallIDRe = regexp.MustCompile(`^[0-9A-Za-z_-]{8,80}$`)
)

// handleAgentGetRecording serves a WhatsApp call's recording by agent id instead of by session, so recordings still open
// after the agent's WhatsApp was disconnected (its session is gone then). Global platform only; optional presign=1.
func (s *server) handleAgentGetRecording(w http.ResponseWriter, r *http.Request) {
	if callerPlatform(r) != "global" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	agentID, callID := r.PathValue("agent_id"), r.PathValue("id")
	if !agentIDRe.MatchString(agentID) || !whatsappCallIDRe.MatchString(callID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agent id and call id required"})
		return
	}
	serveGlobalRecording(w, r, strings.ToLower(agentID), callID)
}

// serveGlobalRecording answers with the audio, or with a short-lived link to it for ?presign=1. 404 when there is no such file.
func serveGlobalRecording(w http.ResponseWriter, r *http.Request, prefix, callID string) {
	presign := r.URL.Query().Get("presign") == "1"
	timeout := 60 * time.Second
	if presign {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	obj, info, err := openRecordingObject(ctx, "global", prefix, callID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}
	defer obj.Close()
	if presign {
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
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s.wav"`, callID))
	http.ServeContent(w, r, callID+".wav", info.LastModified, obj)
}
