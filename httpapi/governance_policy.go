package httpapi

import (
	"net/http"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
)

func registerGovernanceRoutes(mux *http.ServeMux, service *g.Service, wrap func(func(http.ResponseWriter, *http.Request, account.Principal)) http.HandlerFunc) {
	const policy = "/api/v1/groups/{group}/governance-policy"
	mux.HandleFunc("GET "+policy, wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		if r.URL.RawQuery != "" {
			write(w, r, nil, g.ErrInvalid)
			return
		}
		value, err := service.GovernancePolicy(r.Context(), p, r.PathValue("group"))
		writePrivate(w, r, value, err)
	}))
	mux.HandleFunc("PUT "+policy, wrap(func(w http.ResponseWriter, r *http.Request, p account.Principal) {
		if r.URL.RawQuery != "" {
			write(w, r, nil, g.ErrInvalid)
			return
		}
		var input g.GovernancePolicyInput
		if err := decode(w, r, "GovernancePolicyInput", &input); err != nil {
			write(w, r, nil, err)
			return
		}
		value, err := service.UpdateGovernancePolicy(r.Context(), p, r.PathValue("group"), r.Header.Get("Idempotency-Key"), input)
		write(w, r, value, err)
	}))
	const worker = "/api/v1/groups/operations/governance-policy/worker"
	handler := GovernancePolicyWorkerHandler(service, "", nil)
	mux.Handle("GET "+worker, handler)
	mux.Handle("POST "+worker, handler)
}

// GovernancePolicyWorkerHandler accepts only the identity and scope supplied by the host.
func GovernancePolicyWorkerHandler(service *g.Service, group string, authenticate func(*http.Request) error) http.Handler {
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
		if r.Method == http.MethodGet {
			value, err := service.GovernancePolicyForWorker(r.Context(), group)
			write(w, r, value, err)
			return
		}
		var input g.GovernanceWorkerAck
		if err := decode(w, r, "GovernanceWorkerAck", &input); err != nil {
			write(w, r, nil, err)
			return
		}
		if err := service.AcknowledgeGovernanceWorker(r.Context(), group, input); err != nil {
			write(w, r, nil, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
}
