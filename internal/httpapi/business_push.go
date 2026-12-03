package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/alexey-va/my-utils-api/internal/businessbot"
	"github.com/alexey-va/my-utils-api/internal/businesspush"
	"github.com/go-chi/chi/v5"
)

type BusinessPushConfig struct {
	Owner   string
	Service *businesspush.Service
}

func (a *API) registerBusinessPushRoutes(router chi.Router) {
	if a.business == nil || a.businessPush.Service == nil || a.businessPush.Owner == "" {
		return
	}
	router.Get("/api/admin/business/push", a.businessPushKey)
	router.Put("/api/admin/business/push/subscriptions", a.businessPushSubscription)
	router.Delete("/api/admin/business/push/subscriptions", a.businessPushSubscription)
}

func (a *API) businessPushKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if businessOwner(r) != a.businessPush.Owner {
		a.notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"publicKey": a.businessPush.Service.PublicKey()})
}

func (a *API) businessPushSubscription(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	owner, service := a.businessPush.Owner, a.businessPush.Service
	if businessOwner(r) != owner {
		a.notFound(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var subscription businesspush.Subscription
	if !decodeJSON(w, r, &subscription) {
		return
	}
	ctx := r.Context()
	var err error
	if r.Method == http.MethodDelete {
		err = service.Unsubscribe(ctx, owner, subscription.Endpoint)
	} else {
		workspace, loadErr := a.business.Workspace(ctx, owner, "all", "")
		if loadErr != nil {
			writeDomainError(w, loadErr)
			return
		}
		today := time.Now().In(time.FixedZone("MSK", 3*60*60)).Format(time.DateOnly)
		err = service.Subscribe(ctx, owner, subscription, today, businessbot.PushPaymentBaseline(workspace))
	}
	if errors.Is(err, businesspush.ErrInvalidSubscription) {
		writeError(w, http.StatusBadRequest, "Некорректная подписка")
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "business push subscription update failed", "method", r.Method, "error", err)
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
