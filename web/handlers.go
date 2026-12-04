package web

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/ipc"
)

// handleLiveness answers whether the console can reach the daemon. Used by the
// deploy verification step and by systemd's health checking.
func (s *Server) handleLiveness(w http.ResponseWriter, r *http.Request) {
	if err := s.client.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":     false,
			"reason": "the router daemon is not responding",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleLogin verifies a password and issues a session cookie.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(r) {
		writeError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
		return
	}

	var body struct {
		Password string `json:"password"`
		TOTP     string `json:"totp"`
	}
	if !decode(w, r, &body) {
		return
	}

	var result struct {
		Token     string `json:"token"`
		CSRF      string `json:"csrf"`
		ExpiresAt int64  `json:"expires_at"`
	}
	// The password is forwarded to the daemon and verified there. This
	// process never holds the stored verifier, so a flaw here cannot leak the
	// material needed for an offline attack.
	err := s.client.Call(r.Context(), ipc.MethodAuthVerify, map[string]string{
		"password":   body.Password,
		"totp":       body.TOTP,
		"source":     s.clientAddress(r),
		"user_agent": truncate(r.UserAgent(), 160),
	}, &result)
	if err != nil {
		writeIPCError(w, err)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:  sessionCookie,
		Value: result.Token,
		Path:  "/",
		// The console is HTTPS-only, so the cookie must never travel in the
		// clear even if something later adds a plaintext listener.
		Secure:   true,
		HttpOnly: true,
		// Strict, not Lax: there is no legitimate cross-site navigation into
		// an authenticated router console.
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Unix(result.ExpiresAt, 0),
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"csrf":       result.CSRF,
		"expires_at": result.ExpiresAt,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, sess session) {
	s.client.Call(r.Context(), ipc.MethodSessionEnd,
		map[string]string{"token": sess.Token}, nil)
	clearSessionCookie(w)
	s.hub.Poke()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRevokeAll(w http.ResponseWriter, r *http.Request, sess session) {
	var result map[string]int64
	if err := s.client.Call(r.Context(), ipc.MethodSessionEndAll, nil, &result); err != nil {
		writeIPCError(w, err)
		return
	}
	clearSessionCookie(w)
	s.hub.Poke()
	writeJSON(w, http.StatusOK, result)
}

// handleRevokeSession signs out one other browser.
//
// If the operator revokes the session they are using, the cookie goes with it
// — otherwise the console would keep presenting a session the daemon has
// already forgotten, and every later request would 401 with no explanation.
func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request, sess session) {
	var body struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	var result struct {
		OK   bool `json:"ok"`
		Self bool `json:"self"`
	}
	if err := s.client.Call(r.Context(), ipc.MethodSessionRevoke,
		map[string]string{"id": body.ID, "token": sess.Token}, &result); err != nil {
		writeIPCError(w, err)
		return
	}
	if result.Self {
		clearSessionCookie(w)
	}
	s.hub.Poke()
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request, sess session) {
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &body) {
		return
	}
	// Checking the confirmation here rather than in the daemon keeps a typo
	// from becoming an unrecoverable password change.
	if body.New != body.Confirm {
		writeError(w, http.StatusBadRequest, "invalid", "the new passwords do not match")
		return
	}

	var result map[string]int64
	err := s.client.Call(r.Context(), ipc.MethodAuthSetPass, map[string]string{
		"current": body.Current,
		"new":     body.New,
	}, &result)
	if err != nil {
		writeIPCError(w, err)
		return
	}

	// The daemon revoked every session, including this one.
	clearSessionCookie(w)
	s.hub.Poke()
	writeJSON(w, http.StatusOK, result)
}

// --- second factor ----------------------------------------------------------

// handleTOTPBegin starts enrolment and returns the secret and its otpauth URI.
//
// The URI is rendered into a QR code in the browser. It is never logged and
// never stored by this process, which holds nothing about authentication
// beyond passing it along.
func (s *Server) handleTOTPBegin(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodTOTPBegin, body)
}

func (s *Server) handleTOTPConfirm(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodTOTPConfirm, body)
}

func (s *Server) handleTOTPDisable(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodTOTPDisable, body)
}

// --- read endpoints ---------------------------------------------------------

// handleSessionProbe answers whether the cookie is still good, and nothing
// else.
//
// The console used to establish both that and its CSRF token by fetching a
// full snapshot, which it then immediately received again on the stream — two
// hundred kilobytes to paint one page. The token rides on the header that
// every authenticated safe request carries, so this needs no body at all.
func (s *Server) handleSessionProbe(w http.ResponseWriter, _ *http.Request, _ session) {
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodSnapshot, nil)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, _ session) {
	params := map[string]any{"limit": intParam(r, "limit", 100)}
	if after := intParam(r, "after", 0); after > 0 {
		params["after"] = after
	}
	s.proxyRead(w, r, ipc.MethodEvents, params)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodUsage, map[string]any{
		"limit": intParam(r, "limit", 200),
	})
}

func (s *Server) handleSamples(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodSamples, map[string]any{
		"since_hours": intParam(r, "hours", 24),
		"limit":       intParam(r, "limit", 1440),
	})
}

func (s *Server) handleDiag(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodDiag, map[string]any{"hours": intParam(r, "hours", 24)})
}

func (s *Server) handleClients(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodClients, nil)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodSessions, nil)
}

// handleArchivedCredentials lists retired credentials.
//
// Deliberately not part of the snapshot: this is a drawer the operator opens
// occasionally, and every section in the snapshot is paid for on every stream
// frame by every open console.
func (s *Server) handleArchivedCredentials(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodArchivedCredentials, nil)
}

// handleFirmwareStatus reports installed firmware and any pending change.
//
// Read-only. The operations themselves — apply, confirm, revert — remain on
// the privileged IPC method the console cannot call at all.
func (s *Server) handleFirmwareStatus(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodFirmwareStatus, nil)
}

// handleBackups lists the backups that exist. Names and sizes only: there is
// no download, because that would move the database through this process.
func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodBackupList, nil)
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyRead(w, r, ipc.MethodScan, nil)
}

// proxyRead forwards a read method and streams the result through.
func (s *Server) proxyRead(w http.ResponseWriter, r *http.Request, method string, params any) {
	var result json.RawMessage
	if err := s.client.Call(r.Context(), method, params, &result); err != nil {
		writeIPCError(w, err)
		return
	}
	if result == nil {
		result = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(result)
}

// handleUsageCSV exports per-credential usage.
func (s *Server) handleUsageCSV(w http.ResponseWriter, r *http.Request, _ session) {
	var rows []struct {
		Day      string `json:"day"`
		Username string `json:"username"`
		RxBytes  int64  `json:"rx_bytes"`
		TxBytes  int64  `json:"tx_bytes"`
	}
	err := s.client.Call(r.Context(), ipc.MethodUsage,
		map[string]any{"limit": 2000}, &rows)
	if err != nil {
		writeIPCError(w, err)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		`attachment; filename="router-credential-usage.csv"`)

	writer := csv.NewWriter(w)
	writer.Write([]string{"day", "credential", "download_bytes", "upload_bytes", "total_bytes"})
	for _, row := range rows {
		writer.Write([]string{
			row.Day,
			escapeCSVFormula(row.Username),
			strconv.FormatInt(row.RxBytes, 10),
			strconv.FormatInt(row.TxBytes, 10),
			strconv.FormatInt(row.RxBytes+row.TxBytes, 10),
		})
	}
	writer.Flush()
}

// escapeCSVFormula neutralises spreadsheet formula injection.
//
// A username beginning with =, +, -, or @ is executed as a formula when the
// export is opened in a spreadsheet. Credential usernames are operator-entered
// and this export is meant to be opened in exactly such a program.
func escapeCSVFormula(value string) string {
	if value == "" {
		return value
	}
	if strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

// --- mutating endpoints -----------------------------------------------------

func (s *Server) handleSaveCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  bool   `json:"enabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodSaveCredential, body)
}

func (s *Server) handleToggleCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodToggleCredential, body)
}

func (s *Server) handleArchiveCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID int64 `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodArchiveCredential, body)
}

func (s *Server) handleMoveCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID        int64  `json:"id"`
		Direction string `json:"direction"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodMoveCredential, body)
}

func (s *Server) handleReorderCredentials(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodReorderCredentials, body)
}

func (s *Server) handlePreferCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID int64 `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodPreferCredential, body)
}

func (s *Server) handleRestoreCredential(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID int64 `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodRestoreCredential, body)
}

func (s *Server) handleSetEgressMode(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		Mode string `json:"mode"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodSetEgressMode, body)
}

func (s *Server) handleRestartTunnel(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyWrite(w, r, ipc.MethodRestartTunnel, nil)
}

func (s *Server) handleRunHealth(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyWrite(w, r, ipc.MethodRunHealth, nil)
}

func (s *Server) handleCaptiveLogin(w http.ResponseWriter, r *http.Request, _ session) {
	s.proxyWrite(w, r, ipc.MethodCaptiveLogin, nil)
}

// handleBlockClient denies or restores a device's access beyond the router.
// handleSelectUplink brings up a configured uplink profile by name.
func (s *Server) handleSelectUplink(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		Profile string `json:"profile"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodSelectUplink, body)
}

func (s *Server) handleBlockClient(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		MAC     string `json:"mac"`
		Blocked bool   `json:"blocked"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodBlockClient, body)
}

// handleClientLimits sets a device's daily allowance. A null limit restores
// the site default.
func (s *Server) handleClientLimits(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		MAC      string `json:"mac"`
		Limit    *int64 `json:"limit"`
		Uncapped bool   `json:"uncapped"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodClientLimits, body)
}

// handleClientRates caps a device's speed in bits per second. Null lifts a
// direction's cap.
func (s *Server) handleClientRates(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		MAC  string `json:"mac"`
		Down *int64 `json:"down"`
		Up   *int64 `json:"up"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodClientRates, body)
}

// handleCredentialLimits sets an account's daily allowance and low-usage days.
func (s *Server) handleCredentialLimits(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		ID           int64    `json:"id"`
		Limit        *int64   `json:"limit"`
		LowUsageDays []string `json:"low_usage_days"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodCredentialLimits, body)
}

func (s *Server) handleLabelClient(w http.ResponseWriter, r *http.Request, _ session) {
	var body struct {
		MAC   string `json:"mac"`
		Label string `json:"label"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.proxyWrite(w, r, ipc.MethodLabelClient, body)
}

// proxyWrite forwards a mutating method and nudges the event hub so every open
// dashboard reflects the change immediately.
func (s *Server) proxyWrite(w http.ResponseWriter, r *http.Request, method string, params any) {
	var result json.RawMessage
	if err := s.client.Call(r.Context(), method, params, &result); err != nil {
		writeIPCError(w, err)
		return
	}

	s.hub.Poke()

	if result == nil {
		result = json.RawMessage(`{"ok":true}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(result)
}

func intParam(r *http.Request, name string, fallback int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return fallback
	}
	return value
}

func truncate(value string, limit int) string {
	if len(value) > limit {
		return value[:limit]
	}
	return value
}
