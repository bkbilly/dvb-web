package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

const (
	settingAdminPinHash = "admin_pin_hash"
	settingAdminPinSalt = "admin_pin_salt"
	adminSessionCookie  = "dvb_admin_token"
	adminSessionTTL     = 24 * time.Hour
)

func (s *Server) isPinEnabled() bool {
	hash := s.db.GetSetting(settingAdminPinHash, "")
	return strings.TrimSpace(hash) != ""
}

func hashAdminPin(pin, salt string) string {
	sum := sha256.Sum256([]byte(salt + ":" + pin))
	return hex.EncodeToString(sum[:])
}

func (s *Server) verifyAdminPin(pin string) bool {
	storedHash := s.db.GetSetting(settingAdminPinHash, "")
	if storedHash == "" {
		return false
	}
	salt := s.db.GetSetting(settingAdminPinSalt, "")
	candidate := hashAdminPin(pin, salt)
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(storedHash)) == 1
}

func generateRandomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Server) createAdminSession(w http.ResponseWriter) {
	token, err := generateRandomHex(32)
	if err != nil {
		return
	}
	now := time.Now()
	s.authMu.Lock()
	if s.authSessions == nil {
		s.authSessions = make(map[string]time.Time)
	}
	// Prune expired sessions opportunistically
	for k, exp := range s.authSessions {
		if now.After(exp) {
			delete(s.authSessions, k)
		}
	}
	s.authSessions[token] = now.Add(adminSessionTTL)
	s.authMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(adminSessionTTL.Seconds()),
	})
}

func (s *Server) clearAdminSessionCookie(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(adminSessionCookie); err == nil && cookie.Value != "" {
		s.authMu.Lock()
		delete(s.authSessions, cookie.Value)
		s.authMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (s *Server) isSessionUnlocked(r *http.Request) bool {
	if !s.isPinEnabled() {
		return true
	}
	cookie, err := r.Cookie(adminSessionCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	s.authMu.RLock()
	exp, ok := s.authSessions[cookie.Value]
	s.authMu.RUnlock()
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		s.authMu.Lock()
		delete(s.authSessions, cookie.Value)
		s.authMu.Unlock()
		return false
	}
	return true
}

func (s *Server) requireAdminUnlock(w http.ResponseWriter, r *http.Request) bool {
	if s.isSessionUnlocked(r) {
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error":  "Admin PIN required",
		"locked": true,
	})
	return false
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{
		"pin_enabled": s.isPinEnabled(),
		"unlocked":    s.isSessionUnlocked(r),
	})
}

func (s *Server) handleAuthUnlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.isPinEnabled() {
		jsonResponse(w, http.StatusOK, map[string]bool{
			"pin_enabled": false,
			"unlocked":    true,
		})
		return
	}
	var req struct {
		Pin string `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}
	if !s.verifyAdminPin(req.Pin) {
		jsonError(w, "Incorrect PIN", http.StatusUnauthorized)
		return
	}
	s.createAdminSession(w)
	jsonResponse(w, http.StatusOK, map[string]bool{
		"pin_enabled": true,
		"unlocked":    true,
	})
}

func (s *Server) handleAuthLock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.clearAdminSessionCookie(w, r)
	jsonResponse(w, http.StatusOK, map[string]bool{
		"pin_enabled": s.isPinEnabled(),
		"unlocked":    !s.isPinEnabled(),
	})
}

func (s *Server) handleAuthPin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		CurrentPin string `json:"current_pin"`
		NewPin     string `json:"new_pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}

	if s.isPinEnabled() {
		if !s.verifyAdminPin(req.CurrentPin) {
			jsonError(w, "Current PIN is incorrect", http.StatusUnauthorized)
			return
		}
	}

	newPin := strings.TrimSpace(req.NewPin)
	if newPin == "" {
		// Remove PIN protection
		_ = s.db.SetSetting(settingAdminPinHash, "")
		_ = s.db.SetSetting(settingAdminPinSalt, "")
		s.authMu.Lock()
		s.authSessions = make(map[string]time.Time)
		s.authMu.Unlock()
		jsonResponse(w, http.StatusOK, map[string]bool{
			"pin_enabled": false,
			"unlocked":    true,
		})
		return
	}

	if len(newPin) < 4 {
		jsonError(w, "PIN must be at least 4 characters", http.StatusBadRequest)
		return
	}

	salt, err := generateRandomHex(16)
	if err != nil {
		jsonError(w, "failed to generate salt", http.StatusInternalServerError)
		return
	}
	hash := hashAdminPin(newPin, salt)
	if err := s.db.SetSetting(settingAdminPinSalt, salt); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.db.SetSetting(settingAdminPinHash, hash); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Reset old sessions and issue a fresh unlocked session for the caller
	s.authMu.Lock()
	s.authSessions = make(map[string]time.Time)
	s.authMu.Unlock()
	s.createAdminSession(w)

	jsonResponse(w, http.StatusOK, map[string]bool{
		"pin_enabled": true,
		"unlocked":    true,
	})
}
