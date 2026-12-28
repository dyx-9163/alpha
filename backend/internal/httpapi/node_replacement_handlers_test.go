package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aifar-deployment/backend/internal/servers/nodereplace"
	"aifar-deployment/backend/internal/store"
)

func TestReplaceNodeRequiresOwnerAndConfirmation(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	owner := issueTestToken(t, db, secret, "owner", "owner")
	viewer := issueTestToken(t, db, secret, "viewer", "viewer")
	for _, tc := range []struct {
		token string
		body  string
		want  int
	}{
		{viewer, `{"targetServerId":"new","consumersReady":true}`, http.StatusForbidden},
		{owner, `{"targetServerId":"new"}`, http.StatusBadRequest},
		{owner, `{"targetServerId":"old","consumersReady":true}`, http.StatusUnprocessableEntity},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/v2/servers/old/replace", strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+tc.token)
		recorder := httptest.NewRecorder()
		api.Router().ServeHTTP(recorder, request)
		if recorder.Code != tc.want {
			t.Fatalf("status %d, want %d: %s", recorder.Code, tc.want, recorder.Body.String())
		}
	}
}

func TestServerRecordEditsAreBlockedDuringReplacement(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	owner := issueTestToken(t, db, secret, "owner", "owner")
	if _, err := db.AcquireOperationLock(store.OperationLock{
		Scope: nodereplace.ServerLockScope, ResourceID: "node-1", Operation: operationLockMutation,
	}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		request := httptest.NewRequest(method, "/api/v2/servers/node-1", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+owner)
		recorder := httptest.NewRecorder()
		api.Router().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusConflict {
			t.Fatalf("%s status %d: %s", method, recorder.Code, recorder.Body.String())
		}
	}
}
