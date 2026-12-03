package middleware

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"
)

func RequestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK, request: r}
		next.ServeHTTP(recorder, r)
		log.Printf(
			"http %s %s status=%d duration=%s remote=%s",
			r.Method,
			r.URL.Path,
			recorder.status,
			time.Since(started),
			r.RemoteAddr,
		)
	})
}

// statusClientClosedRequest is nginx's status for a client that hung up first.
const statusClientClosedRequest = 499

type statusRecorder struct {
	http.ResponseWriter
	status  int
	request *http.Request
}

func (r *statusRecorder) WriteHeader(status int) {
	// Handlers turn the canceled queries of a client that hung up into 400 or
	// 500. Neither the request nor the server was at fault.
	if status >= http.StatusBadRequest && errors.Is(r.request.Context().Err(), context.Canceled) {
		status = statusClientClosedRequest
	}
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}
