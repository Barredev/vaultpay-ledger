package httptransport

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// NewRouter builds the root HTTP handler with core operational middlewares and routes.
func NewRouter(logger *slog.Logger, health *HealthHandler, ledger *LedgerHandler) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(RequestLogger(logger))
	r.Use(middleware.Recoverer)

	r.Get("/health", health.Liveness)
	r.Get("/ready", health.Readiness)

	if ledger != nil {
		r.Route("/v1", func(r chi.Router) {
			r.Post("/accounts", ledger.CreateAccount)
			r.Get("/accounts/{id}", ledger.GetAccount)
			r.Get("/accounts/{id}/ledger", ledger.ListAccountLedger)

			r.Post("/transactions/topup", ledger.TopUp)
			r.Post("/transactions/transfer", ledger.Transfer)
			r.Post("/transactions/refund", ledger.Refund)
		})
	}

	return r
}
