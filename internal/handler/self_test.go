package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kubik/newsletter-system/internal/dbtest"
	"github.com/kubik/newsletter-system/internal/keycloak"
	"github.com/kubik/newsletter-system/internal/listmonktest"
	"github.com/kubik/newsletter-system/internal/members"
)

// serveAs calls h as the token subject sub, the way RequireAuth would.
func serveAs(t *testing.T, h http.HandlerFunc, sub, method, listID string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, "/", nil)
	request.SetPathValue("id", listID)
	claims := &keycloak.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: sub}}
	h(recorder, request.WithContext(withClaims(request.Context(), claims, "fake-token")))
	return recorder
}

func TestSelfService(t *testing.T) {
	pool := dbtest.Pool(t)
	service := members.Service{PushEnabled: true}
	public := insertList(t, pool, "A public", 1, false)
	membersOnly := insertList(t, pool, "B members", 2, false)
	private := insertList(t, pool, "C private", 3, false)
	privateOn := insertList(t, pool, "D private, on it", 4, false)
	deleted := insertList(t, pool, "E deleted", 5, true)
	mustExec(t, pool, `UPDATE newsletter_lists SET visibility = 'public' WHERE id = ANY($1::uuid[])`, []string{public, deleted})
	mustExec(t, pool, `UPDATE newsletter_lists SET visibility = 'members' WHERE id = $1`, membersOnly)
	serve(t, CreateMember(pool, service), http.MethodPost, strings.Replace(janBody, `null}`, `null,"keycloak_sub":"jan-sub"}`, 1), nil)
	// The member opted out of B in Listmonk; an admin put them on D.
	mustExec(t, pool, `INSERT INTO subscriptions (subscriber_id, list_id, status, source) SELECT id, $1, 'unsubscribed', 'rule' FROM subscribers`, membersOnly)
	mustExec(t, pool, `INSERT INTO subscriptions (subscriber_id, list_id, status, source) SELECT id, $1, 'subscribed', 'manual' FROM subscribers`, privateOn)
	mustExec(t, pool, `DELETE FROM provider_jobs`)

	myLists := func() string {
		t.Helper()
		recorder := serveAs(t, ListMyLists(pool, nil), "jan-sub", http.MethodGet, "")
		var response myListsResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("GET /me/lists: %d %s", recorder.Code, recorder.Body)
		}
		var got []string
		for _, list := range response.Lists {
			status := "-"
			if list.Status != nil {
				status = *list.Status
			}
			got = append(got, list.Name+"="+status)
		}
		return strings.Join(got, ", ")
	}

	if got, want := myLists(), "A public=-, B members=unsubscribed, D private, on it=subscribed"; got != want {
		t.Errorf("before: lists = %q, want %q", got, want)
	}

	subscribe, unsubscribe := SubscribeMe(pool, nil, service), UnsubscribeMe(pool, nil, service)
	state := func(list string) string {
		var status, source string
		if err := pool.QueryRow(t.Context(), `SELECT status, source FROM subscriptions WHERE list_id = $1`, list).Scan(&status, &source); err != nil {
			return err.Error()
		}
		return source + "/" + status
	}
	steps := []struct {
		name      string
		h         http.HandlerFunc
		sub, list string
		wantCode  int
		wantState string
		wantPush  int
	}{
		{"join public", subscribe, "jan-sub", public, http.StatusNoContent, "self/subscribed", 1},
		{"join again", subscribe, "jan-sub", public, http.StatusNoContent, "self/subscribed", 0},
		{"leave", unsubscribe, "jan-sub", public, http.StatusNoContent, "self/unsubscribed", 1},
		{"leave again", unsubscribe, "jan-sub", public, http.StatusNoContent, "self/unsubscribed", 0},
		{"rejoin after own opt-out", subscribe, "jan-sub", membersOnly, http.StatusNoContent, "rule/subscribed", 1},
		{"join private", subscribe, "jan-sub", private, http.StatusNotFound, "no rows in result set", 0},
		{"leave private they are on", unsubscribe, "jan-sub", privateOn, http.StatusNoContent, "manual/unsubscribed", 1},
		{"join deleted", subscribe, "jan-sub", deleted, http.StatusNotFound, "no rows in result set", 0},
		{"leave deleted", unsubscribe, "jan-sub", deleted, http.StatusNotFound, "no rows in result set", 0},
		{"unknown list", subscribe, "jan-sub", "00000000-0000-0000-0000-000000000000", http.StatusNotFound, "", 0},
		{"bad list id", subscribe, "jan-sub", "x", http.StatusBadRequest, "", 0},
		{"no linked member", subscribe, "other-sub", membersOnly, http.StatusNotFound, "rule/subscribed", 0},
	}
	for _, step := range steps {
		if recorder := serveAs(t, step.h, step.sub, http.MethodPut, step.list); recorder.Code != step.wantCode {
			t.Errorf("%s: code = %d, want %d (%s)", step.name, recorder.Code, step.wantCode, recorder.Body)
		}
		if got := state(step.list); step.wantState != "" && got != step.wantState {
			t.Errorf("%s: state = %q, want %q", step.name, got, step.wantState)
		}
		if n := count(t, pool, `SELECT count(*) FROM provider_jobs WHERE kind = 'push_subscriber'`); n != step.wantPush {
			t.Errorf("%s: push jobs = %d, want %d", step.name, n, step.wantPush)
		}
		mustExec(t, pool, `DELETE FROM provider_jobs`)
	}

	// D drops out: private, and no longer subscribed.
	if got, want := myLists(), "A public=unsubscribed, B members=subscribed"; got != want {
		t.Errorf("after: lists = %q, want %q", got, want)
	}
	if recorder := serveAs(t, ListMyLists(pool, nil), "other-sub", http.MethodGet, ""); recorder.Code != http.StatusNotFound {
		t.Errorf("no linked member: code = %d, want 404", recorder.Code)
	}
}

// The /me routes import the member's Listmonk state first: an opt-out made
// there shows up right away, and re-joining afterwards works.
func TestSelfService_ImportsListmonkFirst(t *testing.T) {
	pool := dbtest.Pool(t)
	fake, client := listmonktest.New(t)
	service := members.Service{PushEnabled: true}
	list := insertList(t, pool, "News", 1, false)
	mustExec(t, pool, `UPDATE newsletter_lists SET visibility = 'members'`)
	serve(t, CreateMember(pool, service), http.MethodPost, strings.Replace(janBody, `null}`, `null,"keycloak_sub":"jan-sub"}`, 1), nil)
	mustExec(t, pool, `INSERT INTO subscriptions (subscriber_id, list_id, status, source, listmonk_status) SELECT id, $1, 'subscribed', 'self', 'confirmed' FROM subscribers`, list)
	// Opted out in Listmonk; we have not imported it yet.
	listmonkID := fake.AddSubscriber("jan@example.com", "Jan Novák", "enabled", map[int]string{1: "unsubscribed"})
	mustExec(t, pool, `UPDATE subscribers SET listmonk_subscriber_id = $1`, listmonkID)
	mustExec(t, pool, `DELETE FROM provider_jobs`)

	recorder := serveAs(t, ListMyLists(pool, client), "jan-sub", http.MethodGet, "")
	var response myListsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || len(response.Lists) != 1 ||
		response.Lists[0].Status == nil || *response.Lists[0].Status != "unsubscribed" {
		t.Fatalf("GET /me/lists: %d %s, want the Listmonk opt-out", recorder.Code, recorder.Body)
	}

	if recorder := serveAs(t, SubscribeMe(pool, client, service), "jan-sub", http.MethodPut, list); recorder.Code != http.StatusNoContent {
		t.Fatalf("PUT /me/lists: %d %s", recorder.Code, recorder.Body)
	}
	var status string
	if err := pool.QueryRow(t.Context(), `SELECT status FROM subscriptions`).Scan(&status); err != nil || status != "subscribed" {
		t.Errorf("after re-join: status = %q, %v", status, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM provider_jobs WHERE kind = 'push_subscriber'`); n != 1 {
		t.Errorf("push jobs = %d, want 1", n)
	}

	// Listmonk down: answered from our data.
	fake.Mu.Lock()
	fake.FailWith = http.StatusInternalServerError
	fake.Mu.Unlock()
	if recorder := serveAs(t, ListMyLists(pool, client), "jan-sub", http.MethodGet, ""); recorder.Code != http.StatusOK {
		t.Errorf("Listmonk down: code = %d, want 200", recorder.Code)
	}
}
