package fakegithub

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Failure makes requests fail, for testing how callers cope.
type Failure struct {
	// ID is assigned when the failure is added.
	ID int `json:"id"`
	// Match is what the failure applies to: a GraphQL field name the
	// request selects anywhere in its query, such as "createIssue",
	// "search", "repository" or "reactions"; "installation" or
	// "access_tokens" for the app's REST calls; or "*" for every GraphQL
	// request. In mode "field" it may be a dotted path of field names,
	// matched against the end of the field's path, such as
	// "issue.projectItems".
	Match string `json:"match"`
	// Count is how many requests fail: 0 means 1, negative means every one
	// until the failure is removed.
	Count int `json:"count,omitempty"`
	// Mode is how they fail:
	//   - "error" (the default): HTTP 200 with no data and one GraphQL
	//     error of Type; a REST call gets Status, default 500.
	//   - "field": every field matching Match resolves to null with an
	//     error of Type at its path; the rest of the response is normal.
	//     NullParent also nulls the object holding the field, as an error
	//     on a non-null field does.
	//   - "rateLimit": HTTP 403, X-RateLimit-Remaining 0 and a reset
	//     RetryAfter seconds away: the hourly limit.
	//   - "secondaryRateLimit": HTTP 403 with Retry-After: RetryAfter.
	//   - "graphqlRateLimit": HTTP 200 with a RATE_LIMITED error.
	//   - "http": HTTP Status with Message as the body.
	Mode string `json:"mode,omitempty"`
	// Type is the GraphQL error type, default SERVICE_UNAVAILABLE ("error")
	// or FORBIDDEN ("field").
	Type    string `json:"type,omitempty"`
	Message string `json:"message,omitempty"`
	Status  int    `json:"status,omitempty"`
	// RetryAfter is in seconds, default 60.
	RetryAfter int  `json:"retryAfter,omitempty"`
	NullParent bool `json:"nullParent,omitempty"`
	// After, in a mode that fails a whole GraphQL request, runs the
	// request first and then answers with the failure instead of its
	// result: the work is done but the answer is lost, as when a
	// connection drops after GitHub acted on a mutation.
	After bool `json:"after,omitempty"`
	// Hits is how many requests the failure has failed.
	Hits int `json:"hits"`
}

var failureModes = []string{"error", "field", "rateLimit", "secondaryRateLimit", "graphqlRateLimit", "http"}

// failureModesRequest are the modes that fail a whole request.
var failureModesRequest = []string{"error", "rateLimit", "secondaryRateLimit", "graphqlRateLimit", "http"}

func (f *Failure) normalize() error {
	if f.Match == "" {
		return fmt.Errorf("match is required")
	}
	if f.Mode == "" {
		f.Mode = "error"
	}
	if !slices.Contains(failureModes, f.Mode) {
		return fmt.Errorf("mode %q isn't one of %v", f.Mode, failureModes)
	}
	if f.Count == 0 {
		f.Count = 1
	}
	if f.Type == "" {
		f.Type = "SERVICE_UNAVAILABLE"
		if f.Mode == "field" {
			f.Type = "FORBIDDEN"
		}
	}
	if f.RetryAfter <= 0 {
		f.RetryAfter = 60
	}
	if f.Mode == "http" && f.Status == 0 {
		f.Status = http.StatusBadGateway
	}
	return nil
}

// AddFailure injects a failure and returns it with its ID.
func (s *Server) AddFailure(f Failure) (Failure, error) {
	if err := f.normalize(); err != nil {
		return f, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFail++
	f.ID = s.lastFail
	s.failures = append(s.failures, &f)
	return f, nil
}

func (f *Failure) matches(fields map[string]bool) bool {
	if f.Match == "*" {
		return true
	}
	parts := strings.Split(f.Match, ".")
	return fields[parts[len(parts)-1]]
}

// takeFailure returns the first failure in one of modes matching the
// request's fields, counting it.
func (s *Server) takeFailure(fields map[string]bool, modes ...string) *Failure {
	return s.takeFailureWhen(fields, false, modes...)
}

// takeFailureWhen is takeFailure for failures with After set as given.
func (s *Server) takeFailureWhen(fields map[string]bool, after bool, modes ...string) *Failure {
	for _, f := range s.failures {
		if f.After == after && slices.Contains(modes, f.Mode) && f.matches(fields) {
			s.use(f)
			return f
		}
	}
	return nil
}

// takeFailures returns every failure in mode matching the request.
func (s *Server) takeFailures(fields map[string]bool, mode string) []*Failure {
	var out []*Failure
	for _, f := range slices.Clone(s.failures) {
		if f.Mode == mode && f.matches(fields) {
			s.use(f)
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) use(f *Failure) {
	f.Hits++
	if f.Count > 0 {
		f.Count--
		if f.Count == 0 {
			s.failures = slices.DeleteFunc(s.failures, func(x *Failure) bool { return x == f })
		}
	}
}

// failRequest answers a GraphQL request with a failure and returns the
// status code.
func (s *Server) failRequest(w http.ResponseWriter, f *Failure, rw *rateWindow, installationID int64) int {
	msg := f.Message
	switch f.Mode {
	case "rateLimit", "graphqlRateLimit":
		if msg == "" {
			msg = fmt.Sprintf("API rate limit exceeded for installation ID %d.", installationID)
		}
		h := w.Header()
		h.Set("X-RateLimit-Limit", strconv.Itoa(s.opts.RateLimit))
		h.Set("X-RateLimit-Remaining", "0")
		h.Set("X-RateLimit-Used", strconv.Itoa(s.opts.RateLimit))
		h.Set("X-RateLimit-Reset", strconv.FormatInt(s.now().Add(time.Duration(f.RetryAfter)*time.Second).Unix(), 10))
		h.Set("X-RateLimit-Resource", "graphql")
		if f.Mode == "graphqlRateLimit" {
			writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []gqlError{{Type: "RATE_LIMITED", Message: msg}}})
			return http.StatusOK
		}
		restError(w, http.StatusForbidden, msg)
		return http.StatusForbidden
	case "secondaryRateLimit":
		if msg == "" {
			msg = "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."
		}
		s.setRateHeaders(w, rw)
		w.Header().Set("Retry-After", strconv.Itoa(f.RetryAfter))
		restError(w, http.StatusForbidden, msg)
		return http.StatusForbidden
	case "http":
		if msg == "" {
			msg = http.StatusText(f.Status)
		}
		s.setRateHeaders(w, rw)
		restError(w, f.Status, msg)
		return f.Status
	default:
		if msg == "" {
			msg = "Something went wrong while executing your query. This may be the result of a timeout, or it could be a GitHub bug."
		}
		s.setRateHeaders(w, rw)
		writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []gqlError{{Type: f.Type, Message: msg}}})
		return http.StatusOK
	}
}

// restFailure fails a REST call named op if a failure matches it.
func (s *Server) restFailure(w http.ResponseWriter, op string) bool {
	var f *Failure
	for _, x := range s.failures {
		if x.Match == op && slices.Contains(failureModesRequest, x.Mode) {
			f = x
			break
		}
	}
	if f == nil {
		return false
	}
	s.use(f)
	switch f.Mode {
	case "rateLimit", "graphqlRateLimit":
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(s.now().Add(time.Duration(f.RetryAfter)*time.Second).Unix(), 10))
		restError(w, http.StatusForbidden, "API rate limit exceeded")
	case "secondaryRateLimit":
		w.Header().Set("Retry-After", strconv.Itoa(f.RetryAfter))
		restError(w, http.StatusForbidden, "You have exceeded a secondary rate limit.")
	default:
		code := f.Status
		if code == 0 {
			code = http.StatusInternalServerError
		}
		msg := f.Message
		if msg == "" {
			msg = http.StatusText(code)
		}
		restError(w, code, msg)
	}
	return true
}
