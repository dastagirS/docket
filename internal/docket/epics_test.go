package docket

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestEpicLifecycleAndTicketAssignment(t *testing.T) {
	fixture := newFixture(t)
	project := projectForTest(t, fixture, "EPIC")
	epics := fmt.Sprintf("/api/projects/%d/epics", project.ID)

	response := call(fixture.handler, "POST", epics, `{"name":" Checkout ","description":"Cart and payment"}`, 0)
	requireStatus(t, response, 201)
	var home Epic
	if err := json.Unmarshal(response.Body.Bytes(), &home); err != nil {
		t.Fatal(err)
	}
	if home.Name != "Checkout" || home.Version != 1 || home.Archived || home.ProjectID != project.ID {
		t.Fatalf("unexpected epic: %+v", home)
	}
	requireStatus(t, call(fixture.handler, "POST", epics, `{"name":"Checkout"}`, 0), 409)
	requireStatus(t, call(fixture.handler, "POST", epics, `{"name":"  "}`, 0), 400)
	requireStatus(t, call(fixture.handler, "POST", epics, `{"name":"`+strings.Repeat("a", EpicNameBytesMax+1)+`"}`, 0), 400)

	// A ticket can join an epic, move between epics, and leave.
	created := call(fixture.handler, "POST", fmt.Sprintf("/api/projects/%d/tickets", project.ID), fmt.Sprintf(`{"title":"Implement retries","epic_id":%d}`, home.ID), 0)
	requireStatus(t, created, 201)
	var ticket Ticket
	if err := json.Unmarshal(created.Body.Bytes(), &ticket); err != nil {
		t.Fatal(err)
	}
	if ticket.EpicID == nil || *ticket.EpicID != home.ID {
		t.Fatalf("ticket not attached to the epic: %+v", ticket)
	}
	second := call(fixture.handler, "POST", epics, `{"name":"Explore"}`, 0)
	requireStatus(t, second, 201)
	var explore Epic
	if err := json.Unmarshal(second.Body.Bytes(), &explore); err != nil {
		t.Fatal(err)
	}
	moved := call(fixture.handler, "PATCH", fmt.Sprintf("/api/projects/%d/tickets/%d", project.ID, ticket.ID), fmt.Sprintf(`{"epic_id":%d}`, explore.ID), ticket.Version)
	requireStatus(t, moved, 200)
	if err := json.Unmarshal(moved.Body.Bytes(), &ticket); err != nil {
		t.Fatal(err)
	}
	if ticket.EpicID == nil || *ticket.EpicID != explore.ID {
		t.Fatalf("ticket did not move: %+v", ticket)
	}
	// An explicit null detaches.
	cleared := call(fixture.handler, "PATCH", fmt.Sprintf("/api/projects/%d/tickets/%d", project.ID, ticket.ID), `{"epic_id":null}`, ticket.Version)
	requireStatus(t, cleared, 200)
	if err := json.Unmarshal(cleared.Body.Bytes(), &ticket); err != nil {
		t.Fatal(err)
	}
	if ticket.EpicID != nil {
		t.Fatalf("null must detach the epic: %+v", ticket)
	}
	// A missing field leaves the assignment alone.
	requireStatus(t, call(fixture.handler, "PATCH", fmt.Sprintf("/api/projects/%d/tickets/%d", project.ID, ticket.ID), fmt.Sprintf(`{"epic_id":%d}`, home.ID), ticket.Version), 200)
	requireStatus(t, call(fixture.handler, "PATCH", fmt.Sprintf("/api/projects/%d/tickets/%d", project.ID, ticket.ID), `{"status":"In Progress"}`, ticket.Version+1), 200)
	current := readTicketForTest(t, fixture, project.ID, ticket.ID)
	if current.EpicID == nil || *current.EpicID != home.ID {
		t.Fatalf("an unrelated update dropped the epic: %+v", current)
	}

	// Filtering by epic narrows the list; unknown ids are empty, not errors.
	requireStatus(t, call(fixture.handler, "POST", fmt.Sprintf("/api/projects/%d/tickets", project.ID), `{"title":"Unrelated"}`, 0), 201)
	filtered := call(fixture.handler, "GET", fmt.Sprintf("/api/projects/%d/tickets?epic=%d", project.ID, home.ID), "", 0)
	requireStatus(t, filtered, 200)
	var page struct {
		Items []Ticket `json:"items"`
	}
	if err := json.Unmarshal(filtered.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Title != "Implement retries" {
		t.Fatalf("epic filter: %+v", page.Items)
	}
	requireStatus(t, call(fixture.handler, "GET", fmt.Sprintf("/api/projects/%d/tickets?epic=999", project.ID), "", 0), 200)
	requireStatus(t, call(fixture.handler, "GET", fmt.Sprintf("/api/projects/%d/tickets?epic=abc", project.ID), "", 0), 400)

	// Cross-project epics and archived epics are refused.
	other := projectForTest(t, fixture, "OTHEREPIC")
	foreign := call(fixture.handler, "POST", fmt.Sprintf("/api/projects/%d/tickets", other.ID), fmt.Sprintf(`{"title":"Wrong board","epic_id":%d}`, home.ID), 0)
	requireStatus(t, foreign, 404)
	requireStatus(t, call(fixture.handler, "PATCH", epics+fmt.Sprintf("/%d", explore.ID), `{"archived":true}`, explore.Version), 200)
	archivedAssignment := call(fixture.handler, "PATCH", fmt.Sprintf("/api/projects/%d/tickets/%d", project.ID, ticket.ID), fmt.Sprintf(`{"epic_id":%d}`, explore.ID), current.Version)
	requireStatus(t, archivedAssignment, 400)
	if !strings.Contains(archivedAssignment.Body.String(), "Archived epics") {
		t.Fatalf("archived refusal must explain itself: %s", archivedAssignment.Body.String())
	}
	listed := call(fixture.handler, "GET", epics, "", 0)
	requireStatus(t, listed, 200)
	var epicsPage struct {
		Items []Epic `json:"items"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &epicsPage); err != nil {
		t.Fatal(err)
	}
	if len(epicsPage.Items) != 1 || epicsPage.Items[0].Name != "Checkout" {
		t.Fatalf("active epics: %+v", epicsPage.Items)
	}
	archivedPage := call(fixture.handler, "GET", epics+"?archived=true", "", 0)
	requireStatus(t, archivedPage, 200)
	if err := json.Unmarshal(archivedPage.Body.Bytes(), &epicsPage); err != nil {
		t.Fatal(err)
	}
	if len(epicsPage.Items) != 1 || epicsPage.Items[0].Name != "Explore" {
		t.Fatalf("archived epics: %+v", epicsPage.Items)
	}
}
