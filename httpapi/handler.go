// Package httpapi accepts principals only from the host authentication middleware.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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
			write(w, r, nil, e)
			return
		}
		v, e := fn(r.Context(), p, r.PathValue("group"), cursor, limit)
		write(w, r, v, e)
	}))
}

func Handler(s *g.Service, identity Identity) http.Handler {
	mux := http.NewServeMux()
	wrap := func(fn func(http.ResponseWriter, *http.Request, account.Principal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if identity == nil {
				write(w, r, nil, g.ErrUnauthenticated)
				return
			}
			p, e := identity(r)
			if e != nil || !p.Valid() {
				write(w, r, nil, g.ErrUnauthenticated)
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
			write(w, r, nil, g.ErrInvalid)
			return
		}
		value, err := s.ArchiveSettings(r.Context(), p)
		writePrivate(w, r, value, err)
	}))
	mux.HandleFunc("PUT /api/v1/groups/operations/archive-settings", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		if r.URL.RawQuery != "" {
			write(w, r, nil, g.ErrInvalid)
			return
		}
		var input g.ArchiveSettingsInput
		if err := decode(w, r, "ArchiveSettingsInput", &input); err != nil {
			write(w, r, nil, err)
			return
		}
		value, err := s.UpdateArchiveSettings(r.Context(), p, r.Header.Get("Idempotency-Key"), input)
		write(w, r, value, err)
	}))
	workerArchiveSettings := ArchiveSettingsWorkerHandler(s, nil)
	mux.Handle("GET /api/v1/groups/operations/archive-settings/worker", workerArchiveSettings)
	mux.Handle("POST /api/v1/groups/operations/archive-settings/worker", workerArchiveSettings)
	registerGovernanceRoutes(mux, s, wrap)
	mux.HandleFunc("GET /api/v1/groups/me", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r)
		if e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.MyGroups(r.Context(), p, cursor, limit)
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/directory", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		q := r.URL.Query()
		cursor, limit, e := pagination(r, "school", "category")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		payload, e := s.DirectoryEncoded(r.Context(), p, g.DirectoryQuery{School: q.Get("school"), Category: q.Get("category"), Cursor: cursor, Limit: limit})
		if e != nil {
			write(w, r, nil, e)
			return
		}
		transport.RespondConditionalBytes(w, r, r.URL.Path+"\x00"+p.Key()+"\x00"+r.URL.RawQuery, false, payload)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		v, e := s.Configuration(r.Context(), p, r.PathValue("group"))
		writePrivate(w, r, v, e)
	}))
	mux.HandleFunc("PUT /api/v1/groups/{group}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var c g.GroupConfigInput
		if e := decode(w, r, "GroupConfigInput", &c); e != nil {
			write(w, r, nil, e)
			return
		}
		if c.ID != r.PathValue("group") {
			write(w, r, nil, g.ErrInvalid)
			return
		}
		v, e := s.Configure(r.Context(), p, r.Header.Get("Idempotency-Key"), c)
		write(w, r, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/{group}/commands", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var c g.Command
		if e := decode(w, r, "Command", &c); e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.Command(r.Context(), p, r.PathValue("group"), r.Header.Get("Idempotency-Key"), c)
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "q")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.SearchGroups(r.Context(), p, cursor, limit, r.URL.Query().Get("q"))
		writePrivate(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/progress", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		v, e := s.Progress(r.Context(), p, r.PathValue("group"))
		write(w, r, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/{group}/batch", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var in g.Bulk
		if e := decode(w, r, "Bulk", &in); e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.Batch(r.Context(), p, r.PathValue("group"), r.Header.Get("Idempotency-Key"), in)
		write(w, r, v, e)
	}))
	mux.HandleFunc("POST /api/v1/groups/blacklists", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		var in g.BlacklistInput
		if e := decode(w, r, "BlacklistInput", &in); e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.Blacklists(r.Context(), p, r.Header.Get("Idempotency-Key"), in)
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/members", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "joined", "exempt")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		joined, e := optionalBool(r, "joined")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		exempt, e := optionalBool(r, "exempt")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.QueryMembers(r.Context(), p, r.PathValue("group"), g.MemberQuery{Cursor: cursor, Limit: limit, State: r.URL.Query().Get("state"), Joined: joined, Exempt: exempt})
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/actions", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "kind", "order")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		q := r.URL.Query()
		v, e := s.QueryActions(r.Context(), p, r.PathValue("group"), g.ActionQuery{Cursor: cursor, Limit: limit, Order: q.Get("order"), State: q.Get("state"), Kind: q.Get("kind")})
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/actions/{action}", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		action, err := s.ReadAction(r.Context(), p, r.PathValue("group"), r.PathValue("action"))
		write(w, r, action, err)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/reports", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "state", "order")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		q := r.URL.Query()
		v, e := s.QueryReports(r.Context(), p, r.PathValue("group"), g.ReportQuery{Cursor: cursor, Limit: limit, Order: q.Get("order"), State: q.Get("state")})
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/hits", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "order")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.QueryHits(r.Context(), p, r.PathValue("group"), g.HitQuery{Cursor: cursor, Limit: limit, Order: r.URL.Query().Get("order")})
		write(w, r, v, e)
	}))
	mux.HandleFunc("GET /api/v1/groups/{group}/messages", wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		cursor, limit, e := pagination(r, "recalled", "order")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		recalled, e := optionalBool(r, "recalled")
		if e != nil {
			write(w, r, nil, e)
			return
		}
		v, e := s.QueryMessages(r.Context(), p, r.PathValue("group"), g.MessageQuery{Cursor: cursor, Limit: limit, Order: r.URL.Query().Get("order"), Recalled: recalled})
		write(w, r, v, e)
	}))
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/subscriptions", s.Subscriptions)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/blacklist", s.Blacklist)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/warnings", s.Warnings)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/watch", s.Watch)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/deliveries", s.Deliveries)
	handleGroupPage(mux, wrap, "GET /api/v1/groups/{group}/audit", s.Audits)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

// ArchiveSettingsWorkerHandler serves the worker policy and acknowledgment route.
func ArchiveSettingsWorkerHandler(service *g.Service, authenticate func(*http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticate == nil {
			write(w, r, nil, g.ErrUnauthenticated)
			return
		}
		if err := authenticate(r); err != nil {
			write(w, r, nil, err)
			return
		}
		if r.URL.RawQuery != "" {
			write(w, r, nil, g.ErrInvalid)
			return
		}
		if r.Method == http.MethodPost {
			var input g.ArchiveWorkerAck
			if err := decode(w, r, "ArchiveWorkerAck", &input); err != nil {
				write(w, r, nil, err)
				return
			}
			if err := service.AcknowledgeArchiveWorker(r.Context(), input); err != nil {
				write(w, r, nil, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		value, err := service.ArchiveSettingsForWorker(r.Context())
		write(w, r, value, err)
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

// Load the embedded contract once at startup, before serving any writes.
var requestSpec, requestSpecErr = openapi3.NewLoader().LoadFromData(g.OpenAPI())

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
	if requestSpecErr != nil || requestSpec.Components == nil {
		return g.ErrUnavailable
	}
	ref := requestSpec.Components.Schemas[schema]
	if ref == nil || ref.Value == nil {
		return g.ErrUnavailable
	}
	definition := ref.Value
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

func writePrivate(w http.ResponseWriter, r *http.Request, value any, err error) {
	if err != nil {
		write(w, r, nil, err)
		return
	}
	transport.RespondPrivateJSON(w, r, value)
}

func write(w http.ResponseWriter, r *http.Request, v any, e error) {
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
			}
		}
		transport.WriteProblemJSON(w, r, status, resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(v)
	}
}
