package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"aifar-deployment/backend/internal/auth"
	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/reclaim"
)

// During the switch normal authentication would wait on the offline store.
// The only exception is read-only progress, using the signed token and the
// administrators and token versions captured just before suspending writes.
func (a *API) spaceGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/health/live" {
			next.ServeHTTP(w, r)
			return
		}
		write := r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != "/api/v2/maintenance/space/run"
		if a.space.Admit(write) {
			if write {
				defer a.space.Done()
			}
			next.ServeHTTP(w, r)
			return
		}
		lang := languageFromRequest(r)
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/maintenance/space/progress" {
			claims, err := auth.ParseToken(a.cfg.JWTSecret, bearerToken(r))
			if err != nil {
				writeError(w, 401, "UNAUTHORIZED", i18n.Text(lang, "api.authRequired"), nil)
			} else if !a.space.AllowedDuringMaintenance(claims.UserID, claims.TokenVersion) {
				writeError(w, 403, "FORBIDDEN", i18n.Text(lang, "api.permissionDenied"), nil)
			} else {
				a.spaceProgress(w, r)
			}
			return
		}
		w.Header().Set("Retry-After", "5")
		writeError(w, 503, "SQLITE_MAINTENANCE", i18n.Text(lang, "space.busy"), nil)
	})
}

func writeSpaceError(w http.ResponseWriter, r *http.Request, err error) {
	lang := languageFromRequest(r)
	if errors.Is(err, reclaim.ErrConflict) {
		writeError(w, 409, "SPACE_CONFLICT", i18n.Text(lang, "space.conflict"), nil)
		return
	}
	writeError(w, 500, "SPACE_FAILED", i18n.Text(lang, "space.failed"), nil)
}

func (a *API) getTableUsage(w http.ResponseWriter, r *http.Request) {
	report, err := a.space.Tables(r.Context())
	if errors.Is(err, reclaim.ErrConflict) {
		writeSpaceError(w, r, err)
		return
	}
	if err != nil {
		writeError(w, 500, "TABLE_USAGE_FAILED", i18n.Text(languageFromRequest(r), "space.tablesFailed"), nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, report)
}

func (a *API) getSpace(w http.ResponseWriter, r *http.Request) {
	view, err := a.space.View(r.Context(), languageFromRequest(r))
	if err != nil {
		writeSpaceError(w, r, err)
		return
	}
	writeJSON(w, 200, view)
}

func (a *API) spaceProgress(w http.ResponseWriter, r *http.Request) {
	op, _ := a.space.Progress()
	if op.ID == "" {
		// Report the last durable outcome even after a process restart.
		rec, err := reclaim.Read(a.cfg.DatabasePath)
		if err != nil {
			writeSpaceError(w, r, err)
			return
		}
		op = rec.Operation
	}
	if op.ID == "" {
		writeJSON(w, 200, map[string]any{})
		return
	}
	writeJSON(w, 200, map[string]any{"operation": op})
}

func confirmSpace(r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

func (a *API) runSpace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm bool `json:"confirm"`
		Archive bool `json:"archive"`
	}
	lang := languageFromRequest(r)
	if !confirmSpace(r, &req) || !req.Confirm {
		writeError(w, 400, "SPACE_CONFIRMATION_REQUIRED", i18n.Text(lang, "space.invalid"), nil)
		return
	}
	user := currentUser(r)
	task, err := a.space.Start(r.Context(), user.UserID, user.Username, lang, req.Archive)
	if err != nil {
		writeSpaceError(w, r, err)
		return
	}
	respondTask(w, task, nil)
}

func (a *API) releaseSpace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm bool   `json:"confirm"`
		ID      string `json:"id"`
	}
	lang := languageFromRequest(r)
	if !confirmSpace(r, &req) || !req.Confirm || req.ID == "" {
		writeError(w, 400, "SPACE_CONFIRMATION_REQUIRED", i18n.Text(lang, "space.invalid"), nil)
		return
	}
	if err := a.space.Release(req.ID, currentUser(r).Username, lang); err != nil {
		writeSpaceError(w, r, err)
		return
	}
	a.getSpace(w, r)
}
