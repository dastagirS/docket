package docket

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func callAs(fixture *fixture, method, path, body, session string, version int64) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://docket.test"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if session != "" {
		request.Header.Set("X-Docket-Session", session)
	}
	if version > 0 {
		request.Header.Set("If-Match", fmt.Sprintf("%q", fmt.Sprint(version)))
	}
	response := httptest.NewRecorder()
	fixture.handler.ServeHTTP(response, request)
	return response
}

func TestTicketOwnershipScopesWrites(t *testing.T) {
	fixture := newFixture(t)
	project := projectForTest(t, fixture, "OWN")
	collection := fmt.Sprintf("/api/projects/%d/tickets", project.ID)
	path := func(id int64) string { return fmt.Sprintf("%s/%d", collection, id) }

	// A session label at creation scopes the ticket to that session.
	response := callAs(fixture, "POST", collection, `{"title":"Owned work"}`, "pi/alpha", 0)
	requireStatus(t, response, 201)
	var owned Ticket
	if err := json.Unmarshal(response.Body.Bytes(), &owned); err != nil {
		t.Fatal(err)
	}
	if owned.OwnerMode != "scoped" || owned.OwnerSession != "pi/alpha" {
		t.Fatalf("creator must own a scoped ticket: %+v", owned)
	}

	// Without a label the ticket stays open, which is what plain curl gets.
	response = callAs(fixture, "POST", collection, `{"title":"Open work"}`, "", 0)
	requireStatus(t, response, 201)
	var open Ticket
	if err := json.Unmarshal(response.Body.Bytes(), &open); err != nil {
		t.Fatal(err)
	}
	if open.OwnerMode != "open" || open.OwnerSession != "" {
		t.Fatalf("sessionless creation must stay open: %+v", open)
	}
	requireStatus(t, callAs(fixture, "PATCH", path(open.ID), `{"status":"Done"}`, "", open.Version), 200)

	// The owner may edit; anyone else is refused with the owner named.
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"status":"In Progress"}`, "pi/alpha", owned.Version), 200)
	refused := callAs(fixture, "PATCH", path(owned.ID), `{"status":"Blocked"}`, "pi/beta", owned.Version+1)
	requireStatus(t, refused, 409)
	if !strings.Contains(refused.Body.String(), "pi/alpha") {
		t.Fatalf("refusal must name the owner: %s", refused.Body.String())
	}
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"status":"Blocked"}`, "", owned.Version+1), 409)
	// Archiving is an update, so it is scoped too.
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"archived":true}`, "pi/beta", owned.Version+1), 409)

	// Additive records stay open so notes never dead-end.
	requireStatus(t, callAs(fixture, "POST", path(owned.ID)+"/comments", `{"body":"Decision recorded"}`, "pi/beta", owned.Version+1), 201)
	image := pngFixture(t, 2, 2)
	uploadRequest := httptest.NewRequest("POST", "http://docket.test"+path(owned.ID)+"/attachments", strings.NewReader(string(image)))
	uploadRequest.Header.Set("X-Docket-Session", "pi/beta")
	uploaded := httptest.NewRecorder()
	fixture.handler.ServeHTTP(uploaded, uploadRequest)
	requireStatus(t, uploaded, 201)

	// The human override switches ownership without being the owner.
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"open"}`, "ui/human", owned.Version+2), 200)
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"status":"In Review"}`, "pi/beta", owned.Version+3), 200)
	response = callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"scoped","session":"pi/beta"}`, "ui/human", owned.Version+4)
	requireStatus(t, response, 200)
	var rescoped Ticket
	if err := json.Unmarshal(response.Body.Bytes(), &rescoped); err != nil {
		t.Fatal(err)
	}
	if rescoped.OwnerMode != "scoped" || rescoped.OwnerSession != "pi/beta" {
		t.Fatalf("override must scope to the named session: %+v", rescoped)
	}
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"status":"Done"}`, "pi/beta", rescoped.Version), 200)
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID), `{"status":"To Do"}`, "pi/alpha", rescoped.Version+1), 409)

	// The override itself is versioned and validated.
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"open"}`, "ui/human", 1), 409)
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"shared"}`, "ui/human", rescoped.Version+1), 400)
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"scoped"}`, "ui/human", rescoped.Version+1), 400)
	requireStatus(t, callAs(fixture, "PATCH", path(owned.ID)+"/owner", `{"mode":"scoped","session":"`+strings.Repeat("a", SessionBytesMax+1)+`"}`, "ui/human", rescoped.Version+1), 400)
}

func TestTicketOwnershipRejectsInvalidSessionLabels(t *testing.T) {
	fixture := newFixture(t)
	project := projectForTest(t, fixture, "BADSESSION")
	collection := fmt.Sprintf("/api/projects/%d/tickets", project.ID)
	for _, label := range []string{strings.Repeat("a", SessionBytesMax+1), "bad\nsession", "bad\x00session", "   "} {
		response := callAs(fixture, "POST", collection, `{"title":"Rejected"}`, label, 0)
		if label == "   " {
			// Whitespace-only labels are treated as absent, so the ticket is open.
			requireStatus(t, response, 201)
			continue
		}
		requireStatus(t, response, 400)
	}
	// History records ownership changes without repeating them on every ticket write.
	response := callAs(fixture, "POST", collection, `{"title":"Tracked"}`, "pi/gamma", 0)
	requireStatus(t, response, 201)
	var ticket Ticket
	if err := json.Unmarshal(response.Body.Bytes(), &ticket); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, callAs(fixture, "PATCH", fmt.Sprintf("%s/%d/owner", collection, ticket.ID), `{"mode":"open"}`, "ui/human", ticket.Version), 200)
	history := call(fixture.handler, "GET", fmt.Sprintf("%s/%d/history", collection, ticket.ID), "", 0)
	requireStatus(t, history, 200)
	if !strings.Contains(history.Body.String(), "ticket.owner_changed") {
		t.Fatal("ownership change must be recorded in history")
	}
	if strings.Count(history.Body.String(), "ticket.owner_changed") > 1 {
		t.Fatal("ownership change must be recorded once")
	}
}
