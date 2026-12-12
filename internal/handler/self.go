package handler

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubik/newsletter-system/internal/db"
	"github.com/kubik/newsletter-system/internal/listmonk"
	"github.com/kubik/newsletter-system/internal/members"
	"github.com/kubik/newsletter-system/internal/worker"
)

// Member self-service routes (/me/...). They need only a valid token: the
// caller is the member whose keycloak_sub is the token's sub. Each first
// imports the member's current Listmonk memberships (one Listmonk call), so
// opt-outs made there show up without waiting for the subscription sync.
// client is nil when Listmonk is not configured.

// listmonkFetchTimeout bounds the Listmonk call, so a slow Listmonk only
// makes the portal answer from our data instead of hanging.
const listmonkFetchTimeout = 3 * time.Second

type myListsResponse struct {
	Lists []myListItem `json:"lists"`
}

type myListItem struct {
	ID          pgtype.UUID `json:"id" swaggertype:"string" format:"uuid"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Visibility  string      `json:"visibility" enums:"private,members,public"`
	// The member's own status on the list; null when they were never on it.
	Status *string `json:"status" enums:"subscribed,unsubscribed,removed"`
}

// ListMyLists handles GET /me/lists.
//
// @Summary      List my newsletters
// @Description  Any valid token; the caller is the member linked to the token's sub. Their Listmonk memberships are imported first, so opt-outs made there show. Every active members and public list, plus any other list the member is subscribed to, with the member's own status (null: never on it), ordered by name. 404 when no member is linked to the token.
// @Tags         me
// @Security     BearerAuth
// @Produce      json
// @Success      200  {object}  handler.myListsResponse
// @Failure      401,403,404  {object}  map[string]string
// @Router       /me/lists [get]
func ListMyLists(pool *pgxpool.Pool, client *listmonk.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subscriber, ok := me(w, r, db.New(pool))
		if !ok {
			return
		}
		current := fetchListmonk(r.Context(), client, subscriber)
		var rows []db.ListMyListsRow
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
			queries := db.New(tx)
			if err := importListmonk(r.Context(), queries, subscriber, current); err != nil {
				return err
			}
			var err error
			rows, err = queries.ListMyLists(r.Context(), subscriber.ID)
			return err
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list lists")
			return
		}
		response := myListsResponse{Lists: make([]myListItem, 0, len(rows))}
		for _, row := range rows {
			response.Lists = append(response.Lists, myListItem(row))
		}
		writeJSON(w, http.StatusOK, response)
	}
}

// SubscribeMe handles PUT /me/lists/{id}.
//
// @Summary      Subscribe myself to a list
// @Description  Any valid token; the caller is the member linked to the token's sub. Their Listmonk memberships are imported first, so opt-outs made there show. Subscribes the member to an active members or public list, also after they unsubscribed or were removed. No approval. 404 when no member is linked to the token, or for a missing, deleted or private list.
// @Tags         me
// @Security     BearerAuth
// @Param        id  path  string  true  "List ID (UUID)"
// @Success      204
// @Failure      400,401,403,404  {object}  map[string]string
// @Router       /me/lists/{id} [put]
func SubscribeMe(pool *pgxpool.Pool, client *listmonk.Client, service members.Service) http.HandlerFunc {
	return changeMySubscription(pool, client, service.SelfSubscribe)
}

// UnsubscribeMe handles DELETE /me/lists/{id}.
//
// @Summary      Unsubscribe myself from a list
// @Description  Any valid token; the caller is the member linked to the token's sub. Their Listmonk memberships are imported first, so opt-outs made there show. Sets the member's subscription to unsubscribed, on any active list, private included; rules and admins never re-add it. A member who is not subscribed is left as is. 404 when no member is linked to the token, or for a missing or deleted list.
// @Tags         me
// @Security     BearerAuth
// @Param        id  path  string  true  "List ID (UUID)"
// @Success      204
// @Failure      400,401,403,404  {object}  map[string]string
// @Router       /me/lists/{id} [delete]
func UnsubscribeMe(pool *pgxpool.Pool, client *listmonk.Client, service members.Service) http.HandlerFunc {
	return changeMySubscription(pool, client, service.SelfUnsubscribe)
}

func changeMySubscription(pool *pgxpool.Pool, client *listmonk.Client, flow func(ctx context.Context, queries *db.Queries, subscriberID, listID pgtype.UUID) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		listID, ok := uuidParam(w, r, "id")
		if !ok {
			return
		}
		subscriber, ok := me(w, r, db.New(pool))
		if !ok {
			return
		}
		current := fetchListmonk(r.Context(), client, subscriber)
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
			queries := db.New(tx)
			if err := importListmonk(r.Context(), queries, subscriber, current); err != nil {
				return err
			}
			return flow(r.Context(), queries, subscriber.ID, listID)
		})
		switch {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, members.ErrListNotFound):
			writeError(w, http.StatusNotFound, "list not found")
		default:
			writeError(w, http.StatusInternalServerError, "failed to change subscription")
		}
	}
}

// me loads the member linked to the caller's token, answering itself when
// there is none.
func me(w http.ResponseWriter, r *http.Request, queries *db.Queries) (db.Subscriber, bool) {
	sub, ok := callerSub(w, r)
	if !ok {
		return db.Subscriber{}, false
	}
	subscriber, err := queries.GetSubscriberByKeycloakSub(r.Context(), &sub)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "no member linked to this account")
		return subscriber, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load member")
		return subscriber, false
	}
	return subscriber, true
}

// fetchListmonk returns the member's current Listmonk subscriber, or nil
// when Listmonk is not configured, the member is not linked yet, or the
// fetch fails (logged; the caller answers from our data).
func fetchListmonk(ctx context.Context, client *listmonk.Client, subscriber db.Subscriber) *listmonk.Subscriber {
	if client == nil || subscriber.ListmonkSubscriberID == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, listmonkFetchTimeout)
	defer cancel()
	current, err := client.GetSubscriber(ctx, int(*subscriber.ListmonkSubscriberID))
	if err != nil {
		log.Printf("me: fetching listmonk subscriber %d: %v", *subscriber.ListmonkSubscriberID, err)
		return nil
	}
	return &current
}

// importListmonk applies fetched Listmonk memberships as the worker does
// before a push: opt-outs there win, except one already imported that the
// member has since undone here (see worker.ImportMemberships).
func importListmonk(ctx context.Context, queries *db.Queries, subscriber db.Subscriber, current *listmonk.Subscriber) error {
	if current == nil {
		return nil
	}
	_, err := worker.ImportMemberships(ctx, queries, subscriber.ID, *current, nil)
	return err
}
