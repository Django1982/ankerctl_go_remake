package handler

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/django1982/ankerctl/internal/model"
	"github.com/django1982/ankerctl/internal/notifications"
)

// NotificationsGet returns apprise settings.
func (h *Handler) NotificationsGet(w http.ResponseWriter, _ *http.Request) {
	cfg, _ := h.loadConfig()
	var apprise model.AppriseConfig
	if cfg != nil {
		apprise = cfg.Notifications.Apprise
	}
	apprise.Key = maskSecret(apprise.Key)
	h.writeJSON(w, http.StatusOK, map[string]any{"apprise": apprise})
}

// NotificationsUpdate updates notification settings.
func (h *Handler) NotificationsUpdate(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	apprisePayload := payload
	if raw, ok := payload["apprise"]; ok {
		m, ok := raw.(map[string]any)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "Invalid apprise payload")
			return
		}
		apprisePayload = m
	}

	if h.cfg == nil {
		h.writeError(w, http.StatusServiceUnavailable, "config manager unavailable")
		return
	}
	if cfg, err := h.loadConfig(); err == nil && cfg != nil {
		a := cfg.Notifications.Apprise
		if keepsSecretForNewTarget(apprisePayload, "key", a.Key, "server_url", a.ServerURL) {
			h.writeError(w, http.StatusBadRequest, "Enter the Apprise key again when changing the server")
			return
		}
	}
	dropPlaceholder(apprisePayload, "key")
	var updated model.AppriseConfig
	err := h.cfg.Modify(func(cfg *model.Config) (*model.Config, error) {
		if cfg == nil {
			return cfg, nil
		}
		updated = cfg.Notifications.Apprise
		mergeIntoStruct(&updated, apprisePayload)
		cfg.Notifications.Apprise = updated
		return cfg, nil
	})
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "failed to update settings")
		return
	}
	updated.Key = maskSecret(updated.Key)
	h.writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "apprise": updated})
}

// NotificationsTest sends a real Apprise test message, optionally using payload overrides.
func (h *Handler) NotificationsTest(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil && err != io.EOF {
		h.writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	var apprisePayload map[string]any
	if payload != nil {
		if raw, ok := payload["apprise"]; ok {
			m, ok := raw.(map[string]any)
			if !ok {
				h.writeError(w, http.StatusBadRequest, "Invalid apprise payload")
				return
			}
			apprisePayload = m
		} else {
			apprisePayload = payload
		}
	}

	cfg, err := h.loadConfig()
	if err != nil || cfg == nil {
		h.writeError(w, http.StatusBadRequest, "No printers configured")
		return
	}

	appriseCfg := cfg.Notifications.Apprise
	if apprisePayload != nil {
		if keepsSecretForNewTarget(apprisePayload, "key", appriseCfg.Key, "server_url", appriseCfg.ServerURL) {
			h.writeError(w, http.StatusBadRequest, "Enter the Apprise key again when changing the server")
			return
		}
		// Only allow overriding connection parameters for the test request.
		// This is defense-in-depth against SSRF: even if URL validation in
		// notifyURL() were bypassed, an attacker cannot influence templates,
		// event flags, or other behavior through the test endpoint.
		if v, ok := apprisePayload["server_url"].(string); ok {
			appriseCfg.ServerURL = v
		}
		// The UI posts the placeholder back for an unchanged key.
		if v, ok := apprisePayload["key"].(string); ok && v != secretPlaceholder {
			appriseCfg.Key = v
		}
	}

	var snap notifications.SnapshotCapturer
	if vq, ok := h.videoQueue(); ok {
		snap = vq
	}

	ok, message := notifications.SendTestNotification(r.Context(), appriseCfg, snap)
	if !ok {
		h.writeError(w, http.StatusBadRequest, message)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": message})
}
