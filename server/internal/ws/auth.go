package ws

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
)

const (
	roleAdmin    = "admin"
	roleOperator = "operator"
	roleViewer   = "viewer"
)

type permission int

const (
	permRead permission = iota
	permTask
	permBroadcast
	permAudit
	permTerminal
	permHistoryDelete
)

var rolePermissions = map[string]map[permission]bool{
	roleViewer:   {permRead: true},
	roleOperator: {permRead: true, permTask: true, permTerminal: true},
	roleAdmin:    {permRead: true, permTask: true, permBroadcast: true, permAudit: true, permTerminal: true, permHistoryDelete: true},
}

func validRole(role string) bool {
	_, ok := rolePermissions[role]
	return ok
}

type roleContextKey struct{}

func roleFrom(r *http.Request) string {
	role, _ := r.Context().Value(roleContextKey{}).(string)
	return role
}

// operatorRole resolves the caller role from Bearer header (and optionally
// the operator WebSocket ?token= query parameter). With no tokens configured
// all operators are treated as admin.
func (h *Hub) operatorRole(r *http.Request, allowQuery bool) (string, bool) {
	if len(h.operatorTokens) == 0 {
		return roleAdmin, true
	}
	token := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimPrefix(auth, "Bearer ")
	}
	if token == "" && allowQuery {
		token = r.URL.Query().Get("token")
	}
	role := ""
	authenticated := false
	for candidate, candidateRole := range h.operatorTokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(candidate)) == 1 {
			role = candidateRole
			authenticated = true
		}
	}
	return role, authenticated
}

func (h *Hub) hasPermission(role string, perm permission) bool {
	return rolePermissions[role][perm]
}

func (h *Hub) requirePermission(perm permission, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role, ok := h.operatorRole(r, false)
		if !ok {
			h.recordAudit(AuditEntry{
				Actor: "anonymous", Action: "auth_failed", Remote: remoteHost(r.RemoteAddr),
				Detail: r.Method + " " + r.URL.Path,
			})
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !h.hasPermission(role, perm) {
			h.recordAudit(AuditEntry{
				Actor: role, Action: "auth_forbidden", Remote: remoteHost(r.RemoteAddr),
				Detail: r.Method + " " + r.URL.Path,
			})
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), roleContextKey{}, role)))
	}
}
