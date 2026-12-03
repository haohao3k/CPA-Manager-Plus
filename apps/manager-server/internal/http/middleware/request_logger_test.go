package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestLoggerDoesNotBlameAbortedRequestsOnTheServer(t *testing.T) {
	failing := RequestLogger(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	aborted, abort := context.WithCancel(context.Background())
	abort()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want int
	}{
		"client hung up": {aborted, statusClientClosedRequest},
		"client waiting": {context.Background(), http.StatusInternalServerError},
	} {
		recorder := httptest.NewRecorder()
		failing.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(tc.ctx))
		if recorder.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", name, recorder.Code, tc.want)
		}
	}
}
