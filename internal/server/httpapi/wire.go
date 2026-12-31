package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// decode reads a JSON request body of at most maxJSONBody bytes. Any
// provided Content-Type must parse as application/json (blocking CORS-safelisted
// text/plain or form-encoded browser POSTs); cookie-authenticated requests must
// explicitly send application/json.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			return invalid("Content-Type must be application/json")
		}
	} else if principalOf(r).kind == principalUI {
		return invalid("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return invalid("request body: %v", err)
	}
	return nil
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// fail answers err as an api.Error. A request whose client has gone gets no
// answer: nobody would read it.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
		return
	}
	var ae *api.Error
	if !errors.As(err, &ae) {
		s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		ae = &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	status := api.StatusForCode(ae.Code)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(api.HeaderError, "1")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(ae)
}

func apiErr(code, format string, args ...any) *api.Error {
	return &api.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) *api.Error {
	return apiErr(api.CodeInvalid, format, args...)
}

// caller is who makes the call: an attempt, a named member, or the legacy Lead.
func caller(r *http.Request) server.Caller {
	return server.Caller{
		Context:  r.Context(),
		Attempt:  model.AttemptID(r.Header.Get(api.HeaderAttempt)),
		Member:   r.Header.Get(api.HeaderMember),
		ClientID: r.Header.Get(api.HeaderClient),
	}
}

// uintParam reads an optional non-negative integer query parameter.
func uintParam(r *http.Request, name string) (uint64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(v, 10, 63)
	if err != nil {
		return 0, invalid("%s: %v", name, err)
	}
	return n, nil
}

// waitParam reads a long-poll wait in whole seconds, capped at maxWait.
func waitParam(r *http.Request) (time.Duration, error) {
	n, err := uintParam(r, api.ParamWait)
	return min(time.Duration(min(n, 1<<20))*time.Second, maxWait), err
}

func runParam(r *http.Request) model.RunID   { return model.RunID(r.PathValue(api.WildRun)) }
func taskParam(r *http.Request) model.TaskID { return model.TaskID(r.PathValue(api.WildTask)) }
func nodeParam(r *http.Request) model.NodeID { return model.NodeID(r.PathValue(api.WildNode)) }
func memberParam(r *http.Request) string     { return r.PathValue(api.WildMember) }
func attemptParam(r *http.Request) model.AttemptID {
	return model.AttemptID(r.PathValue(api.WildAttempt))
}
