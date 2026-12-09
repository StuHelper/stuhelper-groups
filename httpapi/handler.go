// Package httpapi accepts principals only from the host authentication middleware.
package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/transport"
	"github.com/getkin/kin-openapi/openapi3"
)

type Identity func(*http.Request) (account.Principal, error)

func handleGroupPage[T any](
	mux *http.ServeMux,
	wrap func(func(http.ResponseWriter, *http.Request, account.Principal)) http.HandlerFunc,
	pattern string,
	fn func(context.Context, account.Principal, string, string, int) (g.Page[T], error),
) {
	mux.HandleFunc(pattern, wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r)
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := fn(r.Context(), p, r.PathValue("group"), cursor, limit)
		write(w, v, e)
	}))
}

func Handler(s *g.Service, identity Identity) http.Handler {
	mux := http.NewServeMux()
	wrap := func(fn func(http.ResponseWriter, *http.Request, account.Principal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if identity == nil {
				write(w, nil, g.ErrUnauthenticated)
				return
			}
			p, e := identity(r)
			if e != nil || !p.Valid() {
				write(w, nil, g.ErrUnauthenticated)
				return
			}
			if tp := r.Header.Get("Traceparent"); tp != "" {
				r = r.WithContext(g.WithTraceParent(r.Context(), tp))
			}
			fn(w, r, p)
		}
	}
	mux.HandleFunc("GET /api/v1/groups/operations/archive-settings", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		if r.URL.RawQuery != "" {
			write(w, nil, g.ErrInvalid)
			return
		}
		value, err := s.ArchiveSettings(r.Context(), p)
		write(w, value, err)
	}))
	mux.HandleFunc("PUT /api/v1/groups/operations/archive-settings", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		if r.URL.RawQuery != "" {
			write(w, nil, g.ErrInvalid)
			return
		}
		var input g.ArchiveSettingsInput
		if err := decode(w, r, "ArchiveSettingsInput", &input); err != nil {
			write(w, nil, err)
			return
		}
		value, err := s.UpdateArchiveSettings(r.Context(), p, r.Header.Get("Idempotency-Key"), input)
		write(w, value, err)
	}))
	workerArchiveSettings := ArchiveSettingsWorkerHandler(s, nil)
	mux.Handle("GET /api/v1/groups/operations/archive-settings/worker", workerArchiveSettings)
	mux.Handle("POST /api/v1/groups/operations/archive-settings/worker", workerArchiveSettings)
	registerGovernanceRoutes(mux, s, wrap)
	mux.HandleFunc("GET /api/v1/groups/me", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r)
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.MyGroups(r.Context(), p, cursor, limit)
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/directory", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		q := r.URL.Query()
		cursor, limit, e := pagination(r, "school", "category")
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.Directory(r.Context(), p, g.DirectoryQuery{School: q.Get("school"), Category: q.Get("category"), Cursor: cursor, Limit: limit})
		if e != nil {
			write(w, nil, e)
			return
		}
		encoded, err := json.Marshal(v)
		if err != nil {
			write(w, nil, g.ErrUnavailable)
			return
		}
		sum := sha256.Sum256(encoded)
		transport.RespondConditionalJSON(w, r, transport.ConditionalOptions{
			ScopeVary:    r.URL.Path + "\x00" + p.Key() + "\x00" + r.URL.RawQuery,
			ETagRevision: hex.EncodeToString(sum[:]),
			ComputeBody:  func() (any, error) { return json.RawMessage(encoded), nil },
		})
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		v, e := s.Configuration(r.Context(), p, r.PathValue("group"))
		write(w, v, e)
	}))
	mux.HandleFunc("PUT /api/v1/groups/{group}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var c g.GroupConfigInput
		if e := decode(w, r, "GroupConfigInput", &c); e != nil {
			write(w, nil, e)
			return
		}
		if c.ID != r.PathValue("group") {
			write(w, nil, g.ErrInvalid)
			return
		}
		v, e := s.Configure(r.Context(), p, r.Header.Get("Idempotency-Key"), c)
		write(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/{group}/commands", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var c g.Command
		if e := decode(w, r, "Command", &c); e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.Command(r.Context(), p, r.PathValue("group"), r.Header.Get("Idempotency-Key"), c)
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "q")
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.SearchGroups(r.Context(), p, cursor, limit, r.URL.Query().Get("q"))
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/progress", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		v, e := s.Progress(r.Context(), p, r.PathValue("group"))
		write(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/{group}/batch", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var in g.Bulk
		if e := decode(w, r, "Bulk", &in); e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.Batch(r.Context(), p, r.PathValue("group"), r.Header.Get("Idempotency-Key"), in)
		write(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/blacklists", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var in g.BlacklistInput
		if e := decode(w, r, "BlacklistInput", &in); e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.Blacklists(r.Context(), p, r.Header.Get("Idempotency-Key"), in)
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/members", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "joined", "exempt")
		if e != nil {
			write(w, nil, e)
			return
		}
		joined, e := optionalBool(r, "joined")
		if e != nil {
			write(w, nil, e)
			return
		}
		exempt, e := optionalBool(r, "exempt")
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.QueryMembers(r.Context(), p, r.PathValue("group"), g.MemberQuery{Cursor: cursor, Limit: limit, State: r.URL.Query().Get("state"), Joined: joined, Exempt: exempt})
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/actions", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "kind", "order")
		if e != nil {
			write(w, nil, e)
			return
		}
		q := r.URL.Query()
		v, e := s.QueryActions(r.Context(), p, r.PathValue("group"), g.ActionQuery{Cursor: cursor, Limit: limit, Order: q.Get("order"), State: q.Get("state"), Kind: q.Get("kind")})
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/actions/{action}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		action, err := s.ReadAction(r.Context(), p, r.PathValue("group"), r.PathValue("action"))
		write(w, action, err)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/reports", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "order")
		if e != nil {
			write(w, nil, e)
			return
		}
		q := r.URL.Query()
		v, e := s.QueryReports(r.Context(), p, r.PathValue("group"), g.ReportQuery{Cursor: cursor, Limit: limit, Order: q.Get("order"), State: q.Get("state")})
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/hits", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "order")
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.QueryHits(r.Context(), p, r.PathValue("group"), g.HitQuery{Cursor: cursor, Limit: limit, Order: r.URL.Query().Get("order")})
		write(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/messages", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "recalled", "order")
		if e != nil {
			write(w, nil, e)
			return
		}
		recalled, e := optionalBool(r, "recalled")
		if e != nil {
			write(w, nil, e)
			return
		}
		v, e := s.QueryMessages(r.Context(), p, r.PathValue("group"), g.MessageQuery{Cursor: cursor, Limit: limit, Order: r.URL.Query().Get("order"), Recalled: recalled})
		write(w, v, e)
	}))
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/subscriptions", s.Subscriptions)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/blacklist", s.Blacklist)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/warnings", s.Warnings)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/watch", s.Watch)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/deliveries", s.Deliveries)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/audit", s.Audits)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(&errorNoStoreWriter{ResponseWriter: w}, r)
	})
}

type errorNoStoreWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *errorNoStoreWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if status >= 400 {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Del("ETag")
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *errorNoStoreWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// ArchiveSettingsWorkerHandler serves the worker policy and acknowledgment route.
func ArchiveSettingsWorkerHandler(service *g.Service, authenticate func(*http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticate == nil {
			write(w, nil, g.ErrUnauthenticated)
			return
		}
		if err := authenticate(r); err != nil {
			write(w, nil, err)
			return
		}
		if r.URL.RawQuery != "" {
			write(w, nil, g.ErrInvalid)
			return
		}
		if r.Method == http.MethodPost {
			var input g.ArchiveWorkerAck
			if err := decode(w, r, "ArchiveWorkerAck", &input); err != nil {
				write(w, nil, err)
				return
			}
			if err := service.AcknowledgeArchiveWorker(r.Context(), input); err != nil {
				write(w, nil, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		value, err := service.ArchiveSettingsForWorker(r.Context())
		write(w, value, err)
	})
}

func optionalBool(r *http.Request, name string) (*bool, error) {
	raw, exists := r.URL.Query()[name]
	if !exists {
		return nil, nil
	}
	if len(raw) != 1 || (raw[0] != "true" && raw[0] != "false") {
		return nil, g.ErrInvalid
	}
	v := raw[0] == "true"
	return &v, nil
}

func pagination(r *http.Request, extra ...string) (string, int, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", 0, g.ErrInvalid
	}
	for name, values := range q {
		if len(values) != 1 || (name != "cursor" && name != "limit" && !slices.Contains(extra, name)) {
			return "", 0, g.ErrInvalid
		}
	}
	if len(q["limit"]) > 1 || len(q["cursor"]) > 1 || len(q.Get("cursor")) > 4096 {
		return "", 0, g.ErrInvalid
	}
	limit := 50
	if raw, exists := q["limit"]; exists {
		n, e := strconv.Atoi(raw[0])
		if e != nil || n < 1 || n > 100 {
			return "", 0, g.ErrInvalid
		}
		limit = n
	}
	return q.Get("cursor"), limit, nil
}

var contract = sync.OnceValues(func() (*openapi3.T, error) { return openapi3.NewLoader().LoadFromData(g.OpenAPI()) })

func decode(w http.ResponseWriter, r *http.Request, schema string, v any) error {
	// Allow escaped Unicode at the schema limits, including 100 batch targets.
	var limit int64 = 128 << 10
	switch schema {
	case "GroupConfigInput":
		limit = 512 << 10
	case "Bulk", "BlacklistInput":
		limit = 3 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, e := io.ReadAll(r.Body)
	if e != nil {
		return g.ErrInvalid
	}
	var value any
	if !utf8.Valid(data) {
		return g.ErrInvalid
	}
	if e = json.Unmarshal(data, &value); e != nil {
		return g.ErrInvalid
	}
	doc, e := contract()
	if e != nil {
		return g.ErrUnavailable
	}
	definition := doc.Components.Schemas[schema].Value
	if e = definition.VisitJSON(value); e != nil {
		var fieldError *openapi3.SchemaError
		if schema == "GroupConfigInput" && errors.As(e, &fieldError) {
			if path := fieldError.JSONPointer(); len(path) > 0 && definition.Properties[path[0]] != nil {
				return g.NewErrorDetail(g.ErrUnprocessable, "invalid_field", path[0], 0)
			}
		}
		return g.NewErrorDetail(g.ErrUnprocessable, "schema_validation_failed", "", 0)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		return g.NewErrorDetail(g.ErrUnprocessable, "schema_validation_failed", "", 0)
	}
	return nil
}

type problemResponse struct {
	Code              string `json:"code"`
	Reason            string `json:"reason,omitempty"`
	Field             string `json:"field,omitempty"`
	RetryAfterSeconds *int64 `json:"retry_after_seconds,omitempty"`
}

func write(w http.ResponseWriter, v any, e error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if e != nil {
		status, code := 503, g.ErrUnavailable.Error()
		for _, pair := range []struct {
			err    error
			status int
			code   string
		}{
			{g.ErrInvalid, 400, g.ErrInvalid.Error()}, {g.ErrUnauthenticated, 401, g.ErrUnauthenticated.Error()}, {admin.ErrUnauthenticated, 401, g.ErrUnauthenticated.Error()},
			{g.ErrForbidden, 403, g.ErrForbidden.Error()}, {admin.ErrForbidden, 403, g.ErrForbidden.Error()}, {g.ErrNotFound, 404, g.ErrNotFound.Error()},
			{g.ErrConflict, 409, g.ErrConflict.Error()}, {g.ErrCooldown, 409, g.ErrCooldown.Error()}, {g.ErrUnprocessable, 422, g.ErrUnprocessable.Error()}, {g.ErrDisabled, 422, g.ErrDisabled.Error()},
		} {
			if errors.Is(e, pair.err) {
				status = pair.status
				code = pair.code
				break
			}
		}
		resp := problemResponse{Code: code}
		var detail *g.ErrorDetail
		if errors.As(e, &detail) && detail != nil {
			resp.Reason = detail.Reason
			resp.Field = detail.Field
			if detail.RetryAfterSeconds > 0 {
				retry := detail.RetryAfterSeconds
				resp.RetryAfterSeconds = &retry
				w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
			}
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}
